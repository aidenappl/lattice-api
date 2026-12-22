package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

func TestVMScopeAllows(t *testing.T) {
	ops := []string{VMOpRead, VMOpPlan, VMOpCreate, VMOpManage, VMOpDestroy}
	tests := []struct {
		scopes string
		want   [5]bool // read, plan, create, manage, destroy
	}{
		// The nil-scope exception covers reads only: an unrestricted legacy
		// token, and write/admin, never plan, create, change or destroy VMs.
		{"", [5]bool{true, false, false, false, false}},
		{"read", [5]bool{true, false, false, false, false}},
		{"write", [5]bool{true, false, false, false, false}},
		{"admin", [5]bool{true, false, false, false, false}},
		{"read,write,admin", [5]bool{true, false, false, false, false}},
		{"servers:read", [5]bool{false, false, false, false, false}},
		{"vms:read", [5]bool{true, false, false, false, false}},
		{"vms:plan", [5]bool{true, true, false, false, false}},
		{"vms:create", [5]bool{true, true, true, true, true}},
		{"vms:destroy:own", [5]bool{true, false, false, false, true}},
		{"VMS:Create , read", [5]bool{true, true, true, true, true}},
	}
	for _, tt := range tests {
		for i, op := range ops {
			if got := VMScopeAllows(tt.scopes, op); got != tt.want[i] {
				t.Errorf("VMScopeAllows(%q, %s) = %v, want %v", tt.scopes, op, got, tt.want[i])
			}
		}
	}
}

func TestAPITokenScopeGate(t *testing.T) {
	sp := func(s string) *string { return &s }
	tests := []struct {
		scopes       *string
		method, path string
		want         bool
	}{
		{nil, http.MethodPost, "/admin/stacks", true},
		{nil, http.MethodPost, "/admin/vms", true}, // deferred to RequireVMScope
		{sp("read"), http.MethodPost, "/admin/stacks", false},
		{sp("read"), http.MethodGet, "/admin/stacks", true},
		{sp("read"), http.MethodPost, "/admin/vms/plan", true}, // deferred
		{sp("write"), http.MethodDelete, "/admin/stacks/1", true},
		{sp("servers:read"), http.MethodGet, "/admin/servers/3/metrics", true},
		{sp("servers:read"), http.MethodGet, "/admin/updates", true},
		{sp("servers:read"), http.MethodGet, "/admin/stacks", false},
		{sp("servers:read"), http.MethodPost, "/admin/servers/3/refresh", false},
		{sp("vms:create"), http.MethodGet, "/admin/stacks", false},
		{sp("vms:create"), http.MethodPost, "/admin/workers", false},
		{sp("vms:create"), http.MethodGet, "/admin/vmsx", false},
	}
	for _, tt := range tests {
		if got := apiTokenScopeAllows(tt.scopes, tt.method, tt.path); got != tt.want {
			s := "<nil>"
			if tt.scopes != nil {
				s = *tt.scopes
			}
			t.Errorf("gate(%s, %s %s) = %v, want %v", s, tt.method, tt.path, got, tt.want)
		}
	}
}

func TestNormalizeScopesAcceptsResourceScopes(t *testing.T) {
	in := "vms:create, vms:destroy:own,servers:read,read,vms:create"
	got, ok := NormalizeApiTokenScopes(&in)
	if !ok || got == nil || *got != "vms:create,vms:destroy:own,servers:read,read" {
		t.Fatalf("normalize = %v %v", got, ok)
	}
	bad := "vms:everything"
	if _, ok := NormalizeApiTokenScopes(&bad); ok {
		t.Error("unknown scope accepted")
	}
}

func tokenCtx(scopes *string) context.Context {
	ctx := context.WithValue(context.Background(), UserContextKey, &structs.User{ID: 1, Role: "admin"})
	ctx = context.WithValue(ctx, AuthMethodContextKey, AuthMethodAPIToken)
	if scopes != nil {
		ctx = context.WithValue(ctx, APITokenScopesKey, *scopes)
	}
	return ctx
}

func TestRequireVMScope(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	run := func(ctx context.Context, op string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		RequireVMScope(op, inner).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/vms", nil).WithContext(ctx))
		return rr
	}
	// A nil-scope (legacy, unrestricted) admin token cannot create.
	rr := run(tokenCtx(nil), VMOpCreate)
	var body struct {
		ErrorCode int            `json:"error_code"`
		Data      map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusForbidden || body.ErrorCode != 4101 || body.Data["code"] != "scope_missing" || body.Data["needed"] != "vms:create" {
		t.Errorf("nil scope create = %d %s", rr.Code, rr.Body.String())
	}
	admin := "admin,write"
	if rr := run(tokenCtx(&admin), VMOpDestroy); rr.Code != http.StatusForbidden {
		t.Errorf("admin scope destroy = %d", rr.Code)
	}
	if rr := run(tokenCtx(nil), VMOpRead); rr.Code != http.StatusOK {
		t.Errorf("nil scope read = %d", rr.Code)
	}
	create := "vms:create"
	if rr := run(tokenCtx(&create), VMOpCreate); rr.Code != http.StatusOK {
		t.Errorf("vms:create create = %d", rr.Code)
	}
	// People are not scope-checked.
	person := context.WithValue(context.Background(), AuthMethodContextKey, AuthMethodJWTCookie)
	if rr := run(person, VMOpCreate); rr.Code != http.StatusOK {
		t.Errorf("session create = %d", rr.Code)
	}
}

func TestRequireSessionEditor(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	tests := []struct {
		role, method string
		want         int
		want4031     bool
	}{
		{"editor", AuthMethodSSO, http.StatusOK, false},
		{"editor", AuthMethodJWTCookie, http.StatusOK, false},
		{"admin", AuthMethodJWTHeader, http.StatusOK, false},
		{"viewer", AuthMethodSSO, http.StatusForbidden, false},
		{"editor", AuthMethodAPIToken, http.StatusForbidden, true},
		{"admin", AuthMethodAPIToken, http.StatusForbidden, true},
	}
	for _, tt := range tests {
		ctx := context.WithValue(context.Background(), UserContextKey, &structs.User{ID: 1, Role: tt.role})
		ctx = context.WithValue(ctx, AuthMethodContextKey, tt.method)
		rr := httptest.NewRecorder()
		RequireSessionEditor(inner).ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/admin/servers/1/maintenance", nil).WithContext(ctx))
		if rr.Code != tt.want {
			t.Errorf("%s/%s = %d, want %d", tt.role, tt.method, rr.Code, tt.want)
		}
		var body struct {
			ErrorCode int `json:"error_code"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		if tt.want4031 && body.ErrorCode != 4031 {
			t.Errorf("%s/%s error_code = %d", tt.role, tt.method, body.ErrorCode)
		}
	}
}
