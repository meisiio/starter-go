package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"example.com/softwarelab/starter/internal/config"
)

func TestNewAuthenticatorValidAndAuthenticate(t *testing.T) {
	cfg := config.Config{
		Operators:           "ali:" + HashToken("tok-ali") + ", sara:" + HashToken("tok-sara") + ", ",
		S2ApprovalsKeyHash:  HashToken("tok-s2"),
		S1ExceptionsKeyHash: HashToken("tok-s1"),
	}
	a, err := NewAuthenticator(cfg)
	if err != nil {
		t.Fatalf("NewAuthenticator failed: %v", err)
	}

	if p, ok := a.Authenticate("Bearer tok-ali"); !ok || p.Name != "ali" || p.Role != RoleOperator {
		t.Errorf("ali auth = %+v %v", p, ok)
	}
	if p, ok := a.Authenticate("bearer tok-sara"); !ok || p.Name != "sara" || p.Role != RoleOperator {
		t.Errorf("case-insensitive bearer auth = %+v %v", p, ok)
	}
	if p, ok := a.Authenticate("Bearer tok-s2"); !ok || p.Name != "S2-LDG" || p.Role != RoleApprovals {
		t.Errorf("s2 auth = %+v %v", p, ok)
	}
	if p, ok := a.Authenticate("Bearer tok-s1"); !ok || p.Name != "S1-ACC" || p.Role != RoleExceptionsRO {
		t.Errorf("s1 auth = %+v %v", p, ok)
	}

	for _, hdr := range []string{"", "tok-ali", "Basic tok-ali", "Bearer ", "Bearer wrong"} {
		if _, ok := a.Authenticate(hdr); ok {
			t.Errorf("Authenticate(%q) unexpectedly succeeded", hdr)
		}
	}
	var nilAuth *Authenticator
	if _, ok := nilAuth.Authenticate("Bearer tok-ali"); ok {
		t.Error("nil Authenticator must reject")
	}
}

func TestNewAuthenticatorRejectsInvalidConfig(t *testing.T) {
	same := HashToken("dup")
	cases := map[string]config.Config{
		"missing colon":       {Operators: "raw-token-no-colon"},
		"invalid name chars":  {Operators: "bad name:" + HashToken("x")},
		"duplicate name":      {Operators: "ali:" + HashToken("a") + ",ALI:" + HashToken("b")},
		"shared op token":     {Operators: "ali:" + same + ",sara:" + same},
		"op equals s2 key":    {Operators: "ali:" + same, S2ApprovalsKeyHash: same},
		"s2 equals s1 key":    {S2ApprovalsKeyHash: same, S1ExceptionsKeyHash: same},
		"non-hex hash":        {Operators: "ali:" + "z" + same[1:]},
		"short hash":          {Operators: "ali:abcd"},
		"hash of empty token": {Operators: "ali:" + HashToken("")},
	}
	for name, cfg := range cases {
		if _, err := NewAuthenticator(cfg); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestRequestInfoAndPrincipalHelpers(t *testing.T) {
	ctx, info := NewRequestInfoContext(context.Background())
	SetRequestActor(ctx, "ali")
	if info.Actor != "ali" {
		t.Errorf("Actor = %q, want ali", info.Actor)
	}
	// Calling SetRequestActor without RequestInfo in context is a safe no-op.
	SetRequestActor(context.Background(), "nobody")

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if got := OperatorName(req); got != "" {
		t.Errorf("empty OperatorName = %q, want empty", got)
	}
	reqOp := req.WithContext(WithPrincipal(req.Context(), Principal{Name: "sara", Role: RoleOperator}))
	if got := OperatorName(reqOp); got != "sara" {
		t.Errorf("operator OperatorName = %q, want sara", got)
	}
	reqSvc := req.WithContext(WithPrincipal(req.Context(), Principal{Name: "S2-LDG", Role: RoleApprovals}))
	if got := OperatorName(reqSvc); got != "" {
		t.Errorf("service OperatorName = %q, want empty", got)
	}
}
