package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/structs"
)

func mintReq(role, method string, scopes *string) *http.Request {
	ctx := context.WithValue(context.Background(), middleware.UserContextKey, &structs.User{ID: 1, Role: role})
	ctx = context.WithValue(ctx, middleware.AuthMethodContextKey, method)
	if method == middleware.AuthMethodAPIToken && scopes != nil {
		ctx = context.WithValue(ctx, middleware.APITokenScopesKey, *scopes)
	}
	return httptest.NewRequest(http.MethodPost, "/admin/api-tokens", nil).WithContext(ctx)
}

func TestAPITokenMintSelfEscalation(t *testing.T) {
	sp := func(s string) *string { return &s }
	vms := sp("vms:create,vms:destroy:own")
	cases := []struct {
		name          string
		role, method  string
		callerScopes  *string
		minted        *string
		wantForbidden bool
	}{
		{"nil-scope token mints vms:*", "admin", middleware.AuthMethodAPIToken, nil, vms, true},
		{"admin-scope token mints vms:*", "admin", middleware.AuthMethodAPIToken, sp("admin"), vms, true},
		{"vms:create token mints vms:*", "admin", middleware.AuthMethodAPIToken, sp("vms:create"), sp("vms:create"), true},
		{"token mints servers:read", "admin", middleware.AuthMethodAPIToken, nil, sp("servers:read"), true},
		{"session editor mints vms:*", "editor", middleware.AuthMethodSSO, nil, vms, true},
		{"session admin mints vms:*", "admin", middleware.AuthMethodJWTCookie, nil, vms, false},
		{"sso admin mints servers:read", "admin", middleware.AuthMethodSSO, nil, sp("servers:read"), false},
		{"token mints plain read", "editor", middleware.AuthMethodAPIToken, nil, sp("read"), false},
		{"token mints write,admin", "admin", middleware.AuthMethodAPIToken, sp("write"), sp("write,admin"), false},
		{"token mints unrestricted", "editor", middleware.AuthMethodAPIToken, nil, nil, false},
		// APL-1232: db:query is minted like the other resource scopes.
		{"nil-scope token mints db:query", "admin", middleware.AuthMethodAPIToken, nil, sp("write,db:query"), true},
		{"db:query token mints db:query", "admin", middleware.AuthMethodAPIToken, sp("db:query"), sp("db:query"), true},
		{"session admin mints db:query", "admin", middleware.AuthMethodSSO, nil, sp("read,db:query"), false},
		{"session editor mints db:query", "editor", middleware.AuthMethodJWTCookie, nil, sp("db:query"), true},
		{"token mints db:credentials", "admin", middleware.AuthMethodAPIToken, sp("write,db:credentials"), sp("write,db:credentials"), true},
		{"session admin mints db:credentials", "admin", middleware.AuthMethodSSO, nil, sp("read,db:credentials"), false},
		{"token mints containers:exec", "admin", middleware.AuthMethodAPIToken, nil, sp("write,containers:exec"), true},
		{"session admin mints containers:exec", "admin", middleware.AuthMethodJWTCookie, nil, sp("write,containers:exec"), false},
		{"token mints secrets:read", "admin", middleware.AuthMethodAPIToken, nil, sp("read,secrets:read"), true},
		{"secrets:read token mints secrets:read", "admin", middleware.AuthMethodAPIToken, sp("write,secrets:read"), sp("read,secrets:read"), true},
		{"session admin mints secrets:read", "admin", middleware.AuthMethodSSO, nil, sp("read,secrets:read"), false},
		{"session editor mints secrets:read", "editor", middleware.AuthMethodJWTCookie, nil, sp("read,secrets:read"), true},
	}
	for _, c := range cases {
		status, _ := apiTokenMintAllowed(mintReq(c.role, c.method, c.callerScopes), c.minted)
		if (status == http.StatusForbidden) != c.wantForbidden {
			t.Errorf("%s: status %d, want forbidden=%v", c.name, status, c.wantForbidden)
		}
	}
}

// The handler refuses before touching the database, with error_code 4031.
func TestCreateApiTokenRefusesVMScopeFromToken(t *testing.T) {
	body, _ := json.Marshal(map[string]any{"name": "agent", "scopes": "read,vms:create"})
	r := mintReq("admin", middleware.AuthMethodAPIToken, nil)
	r = httptest.NewRequest(http.MethodPost, "/admin/api-tokens", bytes.NewReader(body)).WithContext(r.Context())
	rr := httptest.NewRecorder()
	HandleCreateApiToken(rr, r)
	var resp struct {
		ErrorCode int `json:"error_code"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if rr.Code != http.StatusForbidden || resp.ErrorCode != 4031 {
		t.Errorf("got %d %s", rr.Code, rr.Body.String())
	}
}
