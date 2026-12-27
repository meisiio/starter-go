package auth

// Identity and access control for S6-RCN.
//
// S6 accepts no customer tokens. There are exactly two kinds of caller:
//   - a human operator, with a personal random token (RCN_OPERATORS = "name:sha256hex,...")
//   - a neighbor service, with one key per caller: S2 (approvals) and S1 (account exceptions)
// Only SHA-256 hashes are kept in memory and compared in constant time. With nothing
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

	"example.com/softwarelab/starter/internal/config"
)

// Role identifies the capability granted to an authenticated caller.
type Role string

const (
	RoleOperator     Role = "operator"
	RoleApprovals    Role = "service:approvals.consume"       // S2
	RoleExceptionsRO Role = "service:account-exceptions.read" // S1
)

const (
	MaxBodyBytes         = 1 << 20
	MaxIdempotencyKeyLen = 200
)

var operatorNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Principal represents an authenticated caller identity.
type Principal struct {
	Name string
	Role Role
}

type credential struct {
	hash [sha256.Size]byte
	who  Principal
}

// Authenticator is immutable after construction.
type Authenticator struct {
	credentials []credential
}

// HashToken returns the lowercase hex-encoded SHA-256 digest of token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *Authenticator) add(hexHash string, who Principal) error {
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
		// One token for two identities would let one person bypass the two-person rule.
		if other.hash == c.hash {
			return fmt.Errorf("%s and %s share the same token", other.who.Name, who.Name)
		}
	}
	a.credentials = append(a.credentials, c)
	return nil
}

// NewAuthenticator builds the credential list from configuration.
func NewAuthenticator(cfg config.Config) (*Authenticator, error) {
	a := &Authenticator{}
	names := map[string]bool{}
	for _, item := range strings.Split(cfg.Operators, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, hash, ok := strings.Cut(item, ":")
		name = strings.TrimSpace(name)
		if !ok || !operatorNamePattern.MatchString(name) {
			// Do not echo item: a raw token may have been pasted by mistake.
			return nil, fmt.Errorf("RCN_OPERATORS: every entry must be <name>:<sha256 of the token>")
		}
		if names[strings.ToLower(name)] {
			return nil, fmt.Errorf("RCN_OPERATORS: operator %s is listed twice", name)
		}
		names[strings.ToLower(name)] = true
		if err := a.add(hash, Principal{Name: name, Role: RoleOperator}); err != nil {
			return nil, err
		}
	}
	for _, svc := range []struct {
		hash string
		who  Principal
	}{
		{cfg.S2ApprovalsKeyHash, Principal{Name: "S2-LDG", Role: RoleApprovals}},
		{cfg.S1ExceptionsKeyHash, Principal{Name: "S1-ACC", Role: RoleExceptionsRO}},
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

// Authenticate checks every credential (no early exit) in constant time.
func (a *Authenticator) Authenticate(header string) (Principal, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if a == nil || !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return Principal{}, false
	}
	sum := sha256.Sum256([]byte(token))
	var found Principal
	match := 0
	for _, c := range a.credentials {
		if subtle.ConstantTimeCompare(sum[:], c.hash[:]) == 1 {
			found, match = c.who, 1
		}
	}
	return found, match == 1
}

type principalKey struct{}
type requestInfoKey struct{}

// RequestInfo lets outer logging middleware observe the authenticated actor.
type RequestInfo struct {
	Actor string
}

// NewRequestInfoContext attaches a mutable RequestInfo struct to ctx.
func NewRequestInfoContext(ctx context.Context) (context.Context, *RequestInfo) {
	info := &RequestInfo{}
	return context.WithValue(ctx, requestInfoKey{}, info), info
}

// SetRequestActor records actor in the RequestInfo attached to ctx, if any.
func SetRequestActor(ctx context.Context, actor string) {
	if info, ok := ctx.Value(requestInfoKey{}).(*RequestInfo); ok {
		info.Actor = actor
	}
}

// WithPrincipal attaches who to ctx.
func WithPrincipal(ctx context.Context, who Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, who)
}

// OperatorName returns the verified name of the calling operator, or "" otherwise.
func OperatorName(r *http.Request) string {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	if p.Role != RoleOperator {
		return ""
	}
	return p.Name
}
