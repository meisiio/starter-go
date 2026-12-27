package main

// Session 12: identity and access control.
//
// S6 takes no customer token. There are exactly two kinds of caller:
//   - a human operator, with a personal random token (RCN_OPERATORS = "name:sha256hex,...")
//   - a neighbour service, with one key per caller: S2 (approvals) and S1 (account exceptions)
// Only SHA-256 hashes are kept in memory and they are compared in constant time. With nothing
// configured every protected request is rejected (fail closed).

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

type role string

const (
	roleOperator     role = "operator"
	roleApprovals    role = "service:approvals.consume"       // S2
	roleExceptionsRO role = "service:account-exceptions.read" // S1
)

const (
	maxBodyBytes         = 1 << 20
	maxIdempotencyKeyLen = 200
)

var operatorNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

type principal struct {
	Name string
	Role role
}

type credential struct {
	hash [sha256.Size]byte
	who  principal
}

// Authenticator is immutable after construction.
type Authenticator struct{ credentials []credential }

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *Authenticator) add(hexHash string, who principal) error {
	raw, err := hex.DecodeString(strings.TrimSpace(hexHash))
	if err != nil || len(raw) != sha256.Size {
		return fmt.Errorf("credential of %s: want a SHA-256 hash as 64 hex characters", who.Name)
	}
	var c credential
	copy(c.hash[:], raw)
	c.who = who
	if c.hash == sha256.Sum256(nil) {
		return fmt.Errorf("credential of %s: hash of an empty token", who.Name)
	}
	for _, other := range a.credentials {
		// One token for two identities would let one person pass the two-person rule.
		if other.hash == c.hash {
			return fmt.Errorf("%s and %s share the same token", other.who.Name, who.Name)
		}
	}
	a.credentials = append(a.credentials, c)
	return nil
}

// newAuthenticator builds the credential list from the configuration.
func newAuthenticator(cfg Config) (*Authenticator, error) {
	a := &Authenticator{}
	names := map[string]bool{}
	for _, item := range strings.Split(cfg.Operators, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, hash, ok := strings.Cut(item, ":")
		name = strings.TrimSpace(name)
		if !ok || !operatorNamePattern.MatchString(name) {
			// The item is not echoed: a raw token may have been pasted by mistake.
			return nil, fmt.Errorf("RCN_OPERATORS: every entry must be <name>:<sha256 of the token>")
		}
		if names[strings.ToLower(name)] {
			return nil, fmt.Errorf("RCN_OPERATORS: operator %s is listed twice", name)
		}
		names[strings.ToLower(name)] = true
		if err := a.add(hash, principal{Name: name, Role: roleOperator}); err != nil {
			return nil, err
		}
	}
	for _, svc := range []struct {
		hash string
		who  principal
	}{
		{cfg.S2ApprovalsKeyHash, principal{Name: "S2-LDG", Role: roleApprovals}},
		{cfg.S1ExceptionsKeyHash, principal{Name: "S1-ACC", Role: roleExceptionsRO}},
	} {
		if svc.hash == "" {
			continue
		}
		if err := a.add(svc.hash, svc.who); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// authenticate checks every credential (no early exit) in constant time.
func (a *Authenticator) authenticate(header string) (principal, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if a == nil || !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return principal{}, false
	}
	sum := sha256.Sum256([]byte(token))
	var found principal
	match := 0
	for _, c := range a.credentials {
		if subtle.ConstantTimeCompare(sum[:], c.hash[:]) == 1 {
			found, match = c.who, 1
		}
	}
	return found, match == 1
}

// authenticator returns s.auth, building it from the configuration on first use.
// An invalid configuration yields an empty list, so everything is rejected.
func (s *Server) authenticator() *Authenticator {
	s.authOnce.Do(func() {
		if s.auth != nil {
			return
		}
		a, err := newAuthenticator(s.cfg)
		if err != nil {
			logJSON("ERROR", s.cfg.ServiceName, "", "invalid credential configuration", map[string]any{"error": err.Error()})
			a = &Authenticator{}
		}
		s.auth = a
	})
	return s.auth
}

type principalKey struct{}

// requestInfo lets the outer logging middleware see who the inner layer authenticated.
type requestInfo struct{ actor string }

type requestInfoKey struct{}

// operatorName is the verified name of the calling operator, "" for everyone else.
func operatorName(r *http.Request) string {
	p, _ := r.Context().Value(principalKey{}).(principal)
	if p.Role != roleOperator {
		return ""
	}
	return p.Name
}

// authorize protects one route: 401 without a valid identity, 403 for a valid identity
// without the needed role. The reason of a 401 is only logged (GEN-11: never the token).
func (s *Server) authorize(next http.HandlerFunc, allowed ...role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, ok := s.authenticator().authenticate(r.Header.Get("Authorization"))
		if !ok {
			reason := "unknown token"
			if r.Header.Get("Authorization") == "" {
				reason = "no Authorization header"
			}
			logJSON("WARN", s.cfg.ServiceName, correlationID(r), "authentication failed",
				map[string]any{"reason": reason, "method": r.Method, "path": r.URL.Path})
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeProblem(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized", "Valid credentials are required")
			return
		}
		if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
			info.actor = who.Name
		}
		permitted := false
		for _, a := range allowed {
			permitted = permitted || who.Role == a
		}
		if !permitted {
			writeProblem(w, r, http.StatusForbidden, "FORBIDDEN", "Forbidden", "This caller may not use this endpoint")
			return
		}
		// Input limits are checked after authentication, before any handler runs.
		if r.ContentLength > maxBodyBytes {
			writeTooLarge(w, r)
			return
		}
		if len(r.Header.Get("Idempotency-Key")) > maxIdempotencyKeyLen {
			writeProblem(w, r, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid Idempotency-Key",
				fmt.Sprintf("Idempotency-Key is at most %d characters", maxIdempotencyKeyLen))
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, who)))
	}
}

func writeTooLarge(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Payload Too Large",
		"The request body is at most 1 MiB")
}
