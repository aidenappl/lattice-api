package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// APL-1232: the routes that return a database instance's passwords need db:credentials on any
// API token with explicit scopes, write and admin included; nil-scope tokens and people keep
// access, and the route's role check still applies. Wired as in main.go.
func TestRequireDBCredentialsScope(t *testing.T) {
	sp := func(s string) *string { return &s }
	routes := []struct {
		name, method, path string
		wrap               func(http.HandlerFunc) http.HandlerFunc
		editorAllowed      bool
	}{
		{"credentials", http.MethodGet, "/admin/database-instances/7/credentials", RequireAdmin, false},
		{"reveal", http.MethodPost, "/admin/database-instances/7/reveal", RequireAdmin, false},
		{"console", http.MethodPost, "/admin/database-instances/7/console", RequireEditor, true},
	}
	for _, rt := range routes {
		reached := false
		route := rt.wrap(RequireTokenScope(ScopeDBCredentials, func(w http.ResponseWriter, r *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		}))
		nonAdmin := http.StatusForbidden
		if rt.editorAllowed {
			nonAdmin = http.StatusOK
		}
		cases := []struct {
			name        string
			ctx         context.Context
			want        int
			scopeMissed bool
		}{
			{"nil scopes (legacy, unrestricted)", tokenCtx(nil), http.StatusOK, false},
			{"write,read,admin without db:credentials", tokenCtx(sp("write,read,admin")), http.StatusForbidden, true},
			{"read", tokenCtx(sp("read")), http.StatusForbidden, true},
			{"admin", tokenCtx(sp("admin")), http.StatusForbidden, true},
			{"write,db:query (the other db scope)", tokenCtx(sp("write,db:query")), http.StatusForbidden, true},
			{"write,db:credentials", tokenCtx(sp("write,db:credentials")), http.StatusOK, false},
			{"session (SSO)", sessionCtx("admin", AuthMethodSSO), http.StatusOK, false},
			{"session (JWT cookie)", sessionCtx("admin", AuthMethodJWTCookie), http.StatusOK, false},
			{"editor token with db:credentials", userTokenCtx("editor", sp("write,db:credentials")), nonAdmin, false},
			{"viewer token with db:credentials", userTokenCtx("viewer", sp("write,db:credentials")), http.StatusForbidden, false},
			{"viewer session", sessionCtx("viewer", AuthMethodSSO), http.StatusForbidden, false},
		}
		for _, c := range cases {
			reached = false
			rr := httptest.NewRecorder()
			route.ServeHTTP(rr, httptest.NewRequest(rt.method, rt.path, nil).WithContext(c.ctx))
			if rr.Code != c.want || reached != (c.want == http.StatusOK) {
				t.Errorf("%s, %s: %d (handler reached %v), want %d", rt.name, c.name, rr.Code, reached, c.want)
				continue
			}
			var b struct {
				ErrorCode int            `json:"error_code"`
				Data      map[string]any `json:"data"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &b)
			if c.scopeMissed && (b.ErrorCode != 4101 || b.Data["code"] != "scope_missing" || b.Data["needed"] != ScopeDBCredentials) {
				t.Errorf("%s, %s: body %s, want 4101 scope_missing needed db:credentials", rt.name, c.name, rr.Body.String())
			}
			if !c.scopeMissed && c.want == http.StatusForbidden && b.ErrorCode == 4101 {
				t.Errorf("%s, %s: refused for the scope, want the role check's refusal: %s", rt.name, c.name, rr.Body.String())
			}
		}
	}
}

// Unlike db:query, db:credentials doesn't widen DualAuth's method gate: a read token stays
// refused on the two POSTs. The GET passes the gate and is decided by RequireTokenScope.
func TestAPITokenScopeGateDBCredentials(t *testing.T) {
	sp := func(s string) *string { return &s }
	tests := []struct {
		scopes       *string
		method, path string
		want         bool
	}{
		{sp("read,db:credentials"), http.MethodPost, "/admin/database-instances/7/reveal", false},
		{sp("read,db:credentials"), http.MethodPost, "/admin/database-instances/7/console", false},
		{sp("db:credentials"), http.MethodPost, "/admin/database-instances/7/reveal", false},
		{sp("read,db:credentials"), http.MethodGet, "/admin/database-instances/7/credentials", true},
		{sp("db:credentials"), http.MethodGet, "/admin/database-instances/7/credentials", false},
		{sp("write,db:credentials"), http.MethodPost, "/admin/database-instances/7/reveal", true},
		{sp("containers:exec"), http.MethodGet, "/admin/stacks", false},
		{sp("read,containers:exec"), http.MethodGet, "/ws/admin", true},
	}
	for _, tt := range tests {
		if got := apiTokenScopeAllows(tt.scopes, tt.method, tt.path); got != tt.want {
			t.Errorf("gate(%s, %s %s) = %v, want %v", *tt.scopes, tt.method, tt.path, got, tt.want)
		}
	}
}

func TestTokenScopeAllows(t *testing.T) {
	for _, c := range []struct {
		scopes, scope string
		want          bool
	}{
		{"", ScopeContainersExec, true},
		{"read", ScopeContainersExec, false},
		{"write,read,admin", ScopeContainersExec, false},
		{"write,containers:exec", ScopeContainersExec, true},
		{"admin", ScopeDBCredentials, false},
		{"read, DB:Credentials", ScopeDBCredentials, true},
	} {
		if got := TokenScopeAllows(c.scopes, c.scope); got != c.want {
			t.Errorf("TokenScopeAllows(%q, %s) = %v, want %v", c.scopes, c.scope, got, c.want)
		}
	}
}

func TestNormalizeScopesAcceptsCredentialsAndExec(t *testing.T) {
	in := "write, DB:Credentials,containers:exec,db:credentials"
	got, ok := NormalizeApiTokenScopes(&in)
	if !ok || got == nil || *got != "write,db:credentials,containers:exec" {
		t.Fatalf("normalize = %v %v", got, ok)
	}
	for _, bad := range []string{"containers:shell", "db:password"} {
		if _, ok := NormalizeApiTokenScopes(&bad); ok {
			t.Errorf("unknown scope %q accepted", bad)
		}
	}
}
