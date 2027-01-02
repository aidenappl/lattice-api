package middleware

import (
	"net/http"
	"testing"
)

// APL-1232: secrets:read is decided in the env var handlers (routers.canReadSecrets). It
// grants no request of its own: it doesn't widen DualAuth's method gate, and alone it
// reaches nothing.
func TestAPITokenScopeGateSecretsRead(t *testing.T) {
	sp := func(s string) *string { return &s }
	tests := []struct {
		scopes       *string
		method, path string
		want         bool
	}{
		{sp("read,secrets:read"), http.MethodGet, "/admin/env-vars", true},
		{sp("read,secrets:read"), http.MethodGet, "/admin/stacks/7", true},
		{sp("read,secrets:read"), http.MethodPut, "/admin/stacks/7", false},
		{sp("read,secrets:read"), http.MethodPut, "/admin/env-vars/4", false},
		{sp("read,secrets:read"), http.MethodPost, "/admin/env-vars", false},
		{sp("secrets:read"), http.MethodGet, "/admin/env-vars", false},
		{sp("secrets:read"), http.MethodGet, "/admin/stacks", false},
		{sp("write,secrets:read"), http.MethodPut, "/admin/stacks/7", true},
	}
	for _, tt := range tests {
		if got := apiTokenScopeAllows(tt.scopes, tt.method, tt.path); got != tt.want {
			t.Errorf("%s %s %s: %v, want %v", *tt.scopes, tt.method, tt.path, got, tt.want)
		}
	}
	for _, c := range []struct {
		scopes string
		want   bool
	}{{"", true}, {"read", false}, {"write,read,admin", false}, {"read,secrets:read", true}} {
		if got := TokenScopeAllows(c.scopes, ScopeSecretsRead); got != c.want {
			t.Errorf("TokenScopeAllows(%q, secrets:read) = %v, want %v", c.scopes, got, c.want)
		}
	}
}

func TestNormalizeSecretsReadScope(t *testing.T) {
	in := "Read, SECRETS:READ,secrets:read"
	got, ok := NormalizeApiTokenScopes(&in)
	if !ok || got == nil || *got != "read,secrets:read" {
		t.Fatalf("got %v, %v", got, ok)
	}
	for _, bad := range []string{"secrets", "secrets:write", "secret:read"} {
		if _, ok := NormalizeApiTokenScopes(&bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}
