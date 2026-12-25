package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

// APL-1232: the managed-database query route needs db:query on any API token with explicit
// scopes, write and admin included; nil-scope tokens and people keep access, and RequireAdmin
// still applies to the token's owner. Wired as in main.go.
func TestRequireDBQueryScope(t *testing.T) {
	sp := func(s string) *string { return &s }
	reached := false
	route := RequireAdmin(RequireDBQueryScope(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))
	type body struct {
		Message   string         `json:"message"`
		Error     string         `json:"error"`
		ErrorCode int            `json:"error_code"`
		Data      map[string]any `json:"data"`
	}
	cases := []struct {
		name        string
		ctx         context.Context
		want        int
		scopeMissed bool
	}{
		{"nil scopes (legacy, unrestricted)", tokenCtx(nil), http.StatusOK, false},
		{"write,read,admin without db:query", tokenCtx(sp("write,read,admin")), http.StatusForbidden, true},
		{"read", tokenCtx(sp("read")), http.StatusForbidden, true},
		{"admin", tokenCtx(sp("admin")), http.StatusForbidden, true},
		{"write,db:query", tokenCtx(sp("write,db:query")), http.StatusOK, false},
		{"read,db:query", tokenCtx(sp("read,db:query")), http.StatusOK, false},
		{"session (SSO)", sessionCtx("admin", AuthMethodSSO), http.StatusOK, false},
		{"session (JWT cookie)", sessionCtx("admin", AuthMethodJWTCookie), http.StatusOK, false},
		{"non-admin token with db:query", userTokenCtx("editor", sp("write,db:query")), http.StatusForbidden, false},
		{"non-admin nil-scope token", userTokenCtx("viewer", nil), http.StatusForbidden, false},
		{"non-admin session", sessionCtx("editor", AuthMethodSSO), http.StatusForbidden, false},
	}
	for _, c := range cases {
		reached = false
		rr := httptest.NewRecorder()
		route.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/database-instances/7/query", nil).WithContext(c.ctx))
		if rr.Code != c.want || reached != (c.want == http.StatusOK) {
			t.Errorf("%s: %d (handler reached %v), want %d", c.name, rr.Code, reached, c.want)
			continue
		}
		var b body
		_ = json.Unmarshal(rr.Body.Bytes(), &b)
		if c.scopeMissed && (b.ErrorCode != 4101 || b.Data["code"] != "scope_missing" || b.Data["needed"] != ScopeDBQuery) {
			t.Errorf("%s: body %s, want 4101 scope_missing needed db:query", c.name, rr.Body.String())
		}
		if !c.scopeMissed && c.want == http.StatusForbidden && b.ErrorCode == 4101 {
			t.Errorf("%s: refused for the scope, want RequireAdmin's refusal: %s", c.name, rr.Body.String())
		}
	}
}

// The method gate in DualAuth lets db:query reach its one POST, and nothing else.
func TestAPITokenScopeGateDBQuery(t *testing.T) {
	sp := func(s string) *string { return &s }
	tests := []struct {
		scopes       *string
		method, path string
		want         bool
	}{
		{sp("read"), http.MethodPost, "/admin/database-instances/7/query", false},
		{sp("read,db:query"), http.MethodPost, "/admin/database-instances/7/query", true},
		{sp("db:query"), http.MethodPost, "/admin/database-instances/7/query", true},
		{sp("db:query"), http.MethodGet, "/admin/database-instances/7", false},
		{sp("db:query"), http.MethodPost, "/admin/database-instances/7/console", false},
		{sp("db:query"), http.MethodPost, "/admin/database-instances/7/x/query", false},
		{sp("db:query"), http.MethodPost, "/admin/database-instances//query", false},
		{sp("read,db:query"), http.MethodPost, "/admin/database-instances/7/restore", false},
		{sp("write,db:query"), http.MethodPost, "/admin/stacks", true},
	}
	for _, tt := range tests {
		if got := apiTokenScopeAllows(tt.scopes, tt.method, tt.path); got != tt.want {
			t.Errorf("gate(%s, %s %s) = %v, want %v", *tt.scopes, tt.method, tt.path, got, tt.want)
		}
	}
}

func TestNormalizeScopesAcceptsDBQuery(t *testing.T) {
	in := "write, DB:Query,db:query"
	got, ok := NormalizeApiTokenScopes(&in)
	if !ok || got == nil || *got != "write,db:query" {
		t.Fatalf("normalize = %v %v", got, ok)
	}
	bad := "db:write"
	if _, ok := NormalizeApiTokenScopes(&bad); ok {
		t.Error("unknown db scope accepted")
	}
}

func sessionCtx(role, method string) context.Context {
	ctx := context.WithValue(context.Background(), UserContextKey, &structs.User{ID: 2, Role: role})
	return context.WithValue(ctx, AuthMethodContextKey, method)
}

func userTokenCtx(role string, scopes *string) context.Context {
	ctx := context.WithValue(context.Background(), UserContextKey, &structs.User{ID: 3, Role: role})
	ctx = context.WithValue(ctx, AuthMethodContextKey, AuthMethodAPIToken)
	if scopes != nil {
		ctx = context.WithValue(ctx, APITokenScopesKey, *scopes)
	}
	return ctx
}
