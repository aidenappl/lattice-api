package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

func TestRequireSessionAdmin(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	tests := []struct {
		name     string
		role     string // "" = no user
		method   string
		wantCode int
		want4031 bool
	}{
		{"no user", "", AuthMethodJWTCookie, http.StatusUnauthorized, false},
		{"editor with session", "editor", AuthMethodSSO, http.StatusForbidden, false},
		{"admin jwt header", "admin", AuthMethodJWTHeader, http.StatusOK, false},
		{"admin jwt cookie", "admin", AuthMethodJWTCookie, http.StatusOK, false},
		{"admin sso session", "admin", AuthMethodSSO, http.StatusOK, false},
		{"admin api token", "admin", AuthMethodAPIToken, http.StatusForbidden, true},
		{"admin unknown method", "admin", "", http.StatusForbidden, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.role != "" {
				ctx = context.WithValue(ctx, UserContextKey, &structs.User{ID: 1, Role: tt.role})
			}
			if tt.method != "" {
				ctx = context.WithValue(ctx, AuthMethodContextKey, tt.method)
			}
			rr := httptest.NewRecorder()
			RequireSessionAdmin(inner).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/servers/join-tokens", nil).WithContext(ctx))
			if rr.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d (%s)", rr.Code, tt.wantCode, rr.Body.String())
			}
			if tt.want4031 {
				var body struct {
					ErrorCode    int    `json:"error_code"`
					ErrorMessage string `json:"error_message"`
				}
				_ = json.Unmarshal(rr.Body.Bytes(), &body)
				if body.ErrorCode != 4031 {
					t.Errorf("error_code = %d, want 4031 (%s)", body.ErrorCode, rr.Body.String())
				}
			}
		})
	}
}

func TestHostTokenAuthRejectsWithoutToken(t *testing.T) {
	tests := []struct {
		name string
		req  func() *http.Request
	}{
		{"no token", func() *http.Request { return httptest.NewRequest(http.MethodGet, "/ws/host", nil) }},
		// ?token= only counts on a WebSocket upgrade, so a plain GET with it
		// is rejected before any lookup.
		{"query token without upgrade", func() *http.Request { return httptest.NewRequest(http.MethodGet, "/ws/host?token=abc", nil) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if id, ok := HostTokenAuth(tt.req()); ok || id != 0 {
				t.Errorf("HostTokenAuth = (%d, %v), want (0, false)", id, ok)
			}
		})
	}
}
