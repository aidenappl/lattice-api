package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// APL-1232: secret env values (stack secret_env_keys and global is_secret) reach an API token
// with explicit scopes only if it holds secrets:read and its owner is an admin. Nil-scope tokens
// and people signed in by session go by role alone, as before.

type secretsCaller struct {
	name    string
	ctx     context.Context
	visible bool
	// scope: refused for the scope (4101, needed secrets:read) rather than the role.
	scope bool
}

func secretsTokenCtx(role string, scopes *string) context.Context {
	ctx := context.WithValue(context.Background(), middleware.UserContextKey, &structs.User{ID: 3, Role: role})
	ctx = context.WithValue(ctx, middleware.AuthMethodContextKey, middleware.AuthMethodAPIToken)
	if scopes != nil {
		ctx = context.WithValue(ctx, middleware.APITokenScopesKey, *scopes)
	}
	return ctx
}

func secretsSessionCtx(role, method string) context.Context {
	ctx := context.WithValue(context.Background(), middleware.UserContextKey, &structs.User{ID: 2, Role: role})
	return context.WithValue(ctx, middleware.AuthMethodContextKey, method)
}

func secretsCallers() []secretsCaller {
	return []secretsCaller{
		{"nil-scope admin token", secretsTokenCtx("admin", nil), true, false},
		{"read admin token", secretsTokenCtx("admin", strp("read")), false, true},
		{"write,read,admin admin token", secretsTokenCtx("admin", strp("write,read,admin")), false, true},
		{"admin admin token", secretsTokenCtx("admin", strp("admin")), false, true},
		{"read,db:credentials admin token (another scope)", secretsTokenCtx("admin", strp("read,db:credentials")), false, true},
		{"read,secrets:read admin token", secretsTokenCtx("admin", strp("read,secrets:read")), true, false},
		{"write,secrets:read admin token", secretsTokenCtx("admin", strp("write,secrets:read")), true, false},
		{"editor token with secrets:read", secretsTokenCtx("editor", strp("write,read,secrets:read")), false, false},
		{"nil-scope editor token", secretsTokenCtx("editor", nil), false, false},
		{"admin session (SSO)", secretsSessionCtx("admin", middleware.AuthMethodSSO), true, false},
		{"admin session (JWT cookie)", secretsSessionCtx("admin", middleware.AuthMethodJWTCookie), true, false},
		{"editor session", secretsSessionCtx("editor", middleware.AuthMethodSSO), false, false},
		{"viewer session", secretsSessionCtx("viewer", middleware.AuthMethodJWTCookie), false, false},
	}
}

func secretsReq(ctx context.Context, method, path string, body any, vars map[string]string) *http.Request {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(method, path, &buf).WithContext(ctx)
	if vars != nil {
		r = mux.SetURLVars(r, vars)
	}
	return r
}

type secretsBody struct {
	ErrorCode int             `json:"error_code"`
	Message   string          `json:"error_message"`
	Data      json.RawMessage `json:"data"`
}

func decodeSecretsBody(t *testing.T, rr *httptest.ResponseRecorder) secretsBody {
	t.Helper()
	var b secretsBody
	if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q: %v", rr.Body.String(), err)
	}
	return b
}

// stubEnvQueries swaps the env var handlers' queries and audit write for in-memory ones.
type envStore struct {
	stack       structs.Stack
	stackUpdate *query.UpdateStackRequest
	global      structs.GlobalEnvVar
	globalSaved *structs.GlobalEnvVar
}

func stubEnvQueries(t *testing.T) *envStore {
	t.Helper()
	s := &envStore{
		stack:  structs.Stack{ID: 7, EnvVars: strp(`{"DB_PASSWORD":"hunter2","PORT":"8000"}`), SecretEnvKeys: strp(`["DB_PASSWORD"]`)},
		global: structs.GlobalEnvVar{ID: 4, Key: "API_KEY", EncryptedValue: "sk-global", IsSecret: true},
	}
	prev := []any{envGetStack, envUpdateStack, envGetGlobal, envCreateGlobal, envUpdateGlobal, envAudit, listGlobalEnvVars, decryptEnvValue}
	envGetStack = func(_ db.Queryable, id int) (*structs.Stack, error) {
		if id != s.stack.ID {
			return nil, errors.New("not found")
		}
		c := s.stack
		return &c, nil
	}
	envUpdateStack = func(_ db.Queryable, id int, req query.UpdateStackRequest) (*structs.Stack, error) {
		s.stackUpdate = &req
		c := s.stack
		if req.EnvVars != nil {
			c.EnvVars = req.EnvVars
		}
		if req.SecretEnvKeys != nil {
			c.SecretEnvKeys = req.SecretEnvKeys
		}
		return &c, nil
	}
	envGetGlobal = func(_ db.Queryable, id int) (*structs.GlobalEnvVar, error) {
		c := s.global
		return &c, nil
	}
	envCreateGlobal = func(_ db.Queryable, key, enc string, isSecret bool) (*structs.GlobalEnvVar, error) {
		return &structs.GlobalEnvVar{ID: 5, Key: key, EncryptedValue: enc, IsSecret: isSecret}, nil
	}
	envUpdateGlobal = func(_ db.Queryable, id int, enc string, isSecret bool) error {
		s.globalSaved = &structs.GlobalEnvVar{ID: id, EncryptedValue: enc, IsSecret: isSecret}
		return nil
	}
	envAudit = func(*http.Request, string, string, *int, *string) {}
	listGlobalEnvVars = func(db.Queryable) (*[]structs.GlobalEnvVar, error) {
		return &[]structs.GlobalEnvVar{s.global, {ID: 6, Key: "REGION", EncryptedValue: "us-east", IsSecret: false}}, nil
	}
	decryptEnvValue = func(v string) (string, error) { return v, nil }
	t.Cleanup(func() {
		envGetStack = prev[0].(func(db.Queryable, int) (*structs.Stack, error))
		envUpdateStack = prev[1].(func(db.Queryable, int, query.UpdateStackRequest) (*structs.Stack, error))
		envGetGlobal = prev[2].(func(db.Queryable, int) (*structs.GlobalEnvVar, error))
		envCreateGlobal = prev[3].(func(db.Queryable, string, string, bool) (*structs.GlobalEnvVar, error))
		envUpdateGlobal = prev[4].(func(db.Queryable, int, string, bool) error)
		envAudit = prev[5].(func(*http.Request, string, string, *int, *string))
		listGlobalEnvVars = prev[6].(func(db.Queryable) (*[]structs.GlobalEnvVar, error))
		decryptEnvValue = prev[7].(func(string) (string, error))
	})
	return s
}

// Stack get, list, create, update, compose import, export and export import all answer through
// stackForUser / stacksForUser.
func TestSecretsReadStackValues(t *testing.T) {
	stack := structs.Stack{ID: 7, EnvVars: strp(`{"DB_PASSWORD":"hunter2","PORT":"8000"}`), SecretEnvKeys: strp(`["DB_PASSWORD"]`)}
	for _, c := range secretsCallers() {
		r := httptest.NewRequest(http.MethodGet, "/admin/stacks/7", nil).WithContext(c.ctx)
		want := "hunter2"
		if !c.visible {
			want = secretMask
		}
		got := decodeObj(t, stackForUser(r, &stack).EnvVars)
		if got["DB_PASSWORD"] != want || got["PORT"] != "8000" {
			t.Errorf("%s: stack env %v, want DB_PASSWORD %q", c.name, got, want)
		}
		list := stacksForUser(r, &[]structs.Stack{stack})
		if got := decodeObj(t, (*list)[0].EnvVars); got["DB_PASSWORD"] != want {
			t.Errorf("%s: stack list env %v, want DB_PASSWORD %q", c.name, got, want)
		}
	}
	if decodeObj(t, stack.EnvVars)["DB_PASSWORD"] != "hunter2" {
		t.Fatal("masking changed the stored stack")
	}
}

func TestSecretsReadGlobalValues(t *testing.T) {
	stubEnvQueries(t)
	for _, c := range secretsCallers() {
		rr := httptest.NewRecorder()
		HandleListGlobalEnvVars(rr, secretsReq(c.ctx, http.MethodGet, "/admin/env-vars", nil, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.name, rr.Code, rr.Body.String())
		}
		var vars []map[string]any
		_ = json.Unmarshal(decodeSecretsBody(t, rr).Data, &vars)
		want := "sk-global"
		if !c.visible {
			want = secretMask
		}
		if len(vars) != 2 || vars[0]["value"] != want || vars[1]["value"] != "us-east" {
			t.Errorf("%s: %v, want API_KEY %q and REGION shown", c.name, vars, want)
		}
	}
}

// The create answer shows the stored value as the list would.
func TestSecretsReadGlobalCreateAnswer(t *testing.T) {
	stubEnvQueries(t)
	for _, c := range []struct {
		ctx  context.Context
		want string
	}{
		{secretsTokenCtx("admin", strp("write,admin")), secretMask},
		{secretsTokenCtx("admin", strp("write,secrets:read")), "sk-new"},
		{secretsSessionCtx("admin", middleware.AuthMethodSSO), "sk-new"},
	} {
		rr := httptest.NewRecorder()
		HandleCreateGlobalEnvVar(rr, secretsReq(c.ctx, http.MethodPost, "/admin/env-vars", map[string]any{"key": "NEW", "value": "sk-new", "is_secret": true}, nil))
		var gv map[string]any
		_ = json.Unmarshal(decodeSecretsBody(t, rr).Data, &gv)
		if rr.Code != http.StatusCreated || gv["value"] != c.want {
			t.Errorf("create: %d %v, want value %q", rr.Code, gv, c.want)
		}
	}
}

// A scoped write token without secrets:read saves a stack's env vars through the masked merge:
// "***" keeps the stored value, and the answer is masked.
func TestSecretsReadMaskedMergeSave(t *testing.T) {
	s := stubEnvQueries(t)
	rr := httptest.NewRecorder()
	HandleUpdateStack(rr, secretsReq(secretsTokenCtx("admin", strp("write,read,admin")), http.MethodPut, "/admin/stacks/7",
		map[string]any{"env_vars": `{"DB_PASSWORD":"***","PORT":"9000"}`}, map[string]string{"id": "7"}))
	if rr.Code != http.StatusOK || s.stackUpdate == nil {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if saved := decodeObj(t, s.stackUpdate.EnvVars); saved["DB_PASSWORD"] != "hunter2" || saved["PORT"] != "9000" {
		t.Fatalf("saved %v", saved)
	}
	var got structs.Stack
	_ = json.Unmarshal(decodeSecretsBody(t, rr).Data, &got)
	if env := decodeObj(t, got.EnvVars); env["DB_PASSWORD"] != secretMask || env["PORT"] != "9000" {
		t.Fatalf("answer %v", env)
	}
	if bytes.Contains(rr.Body.Bytes(), []byte("hunter2")) {
		t.Fatal("the answer carries the secret")
	}

	// The same for a global secret: "***" keeps the stored value.
	rr = httptest.NewRecorder()
	HandleUpdateGlobalEnvVar(rr, secretsReq(secretsTokenCtx("admin", strp("write")), http.MethodPut, "/admin/env-vars/4",
		map[string]any{"value": secretMask}, map[string]string{"id": "4"}))
	if rr.Code != http.StatusOK || s.globalSaved == nil || s.globalSaved.EncryptedValue != "sk-global" || !s.globalSaved.IsSecret {
		t.Fatalf("global: %d %+v", rr.Code, s.globalSaved)
	}
}

// Whoever may not read secrets may not make one readable. An admin's token without secrets:read
// gets 403 4101 scope_missing (needed secrets:read); a non-admin gets the role refusal.
func TestSecretsReadDeclassifyStack(t *testing.T) {
	scoped := secretsTokenCtx("admin", strp("write,read,admin"))
	tests := []struct {
		name  string
		ctx   context.Context
		body  map[string]any
		want  int
		scope bool
	}{
		{"unmark, value kept (no env_vars)", scoped, map[string]any{"secret_env_keys": `[]`}, http.StatusForbidden, true},
		{"unmark, value kept as ***", scoped, map[string]any{"secret_env_keys": `[]`, "env_vars": `{"DB_PASSWORD":"***","PORT":"8000"}`}, http.StatusForbidden, true},
		{"unmark, value retyped as stored", scoped, map[string]any{"secret_env_keys": `[]`, "env_vars": `{"DB_PASSWORD":"hunter2"}`}, http.StatusForbidden, true},
		{"unmark, key removed", scoped, map[string]any{"secret_env_keys": `[]`, "env_vars": `{"PORT":"8000"}`}, http.StatusOK, false},
		{"unmark, value replaced", scoped, map[string]any{"secret_env_keys": `[]`, "env_vars": `{"DB_PASSWORD":"new","PORT":"8000"}`}, http.StatusOK, false},
		{"add a secret key", scoped, map[string]any{"secret_env_keys": `["DB_PASSWORD","PORT"]`}, http.StatusOK, false},
		{"unmark with secrets:read", secretsTokenCtx("admin", strp("write,secrets:read")), map[string]any{"secret_env_keys": `[]`}, http.StatusOK, false},
		{"unmark, nil-scope admin token", secretsTokenCtx("admin", nil), map[string]any{"secret_env_keys": `[]`}, http.StatusOK, false},
		{"unmark, admin session", secretsSessionCtx("admin", middleware.AuthMethodSSO), map[string]any{"secret_env_keys": `[]`}, http.StatusOK, false},
		{"unmark, editor session", secretsSessionCtx("editor", middleware.AuthMethodSSO), map[string]any{"secret_env_keys": `[]`}, http.StatusForbidden, false},
		{"unmark, editor token with secrets:read", secretsTokenCtx("editor", strp("write,secrets:read")), map[string]any{"secret_env_keys": `[]`}, http.StatusForbidden, false},
		{"unmark, editor session, key removed", secretsSessionCtx("editor", middleware.AuthMethodSSO), map[string]any{"secret_env_keys": `[]`, "env_vars": `{"PORT":"8000"}`}, http.StatusOK, false},
	}
	for _, tt := range tests {
		s := stubEnvQueries(t)
		rr := httptest.NewRecorder()
		HandleUpdateStack(rr, secretsReq(tt.ctx, http.MethodPut, "/admin/stacks/7", tt.body, map[string]string{"id": "7"}))
		if rr.Code != tt.want || (s.stackUpdate != nil) != (tt.want == http.StatusOK) {
			t.Errorf("%s: %d (saved %v), want %d: %s", tt.name, rr.Code, s.stackUpdate != nil, tt.want, rr.Body.String())
			continue
		}
		checkSecretsRefusal(t, tt.name, rr, tt.want, tt.scope)
		if bytes.Contains(rr.Body.Bytes(), []byte("hunter2")) && tt.want == http.StatusOK && secretsCallerMasked(tt.ctx) {
			t.Errorf("%s: the answer carries the secret", tt.name)
		}
	}
}

func TestSecretsReadDeclassifyGlobal(t *testing.T) {
	scoped := secretsTokenCtx("admin", strp("write,admin"))
	f := false
	tests := []struct {
		name  string
		ctx   context.Context
		body  map[string]any
		want  int
		scope bool
	}{
		{"is_secret false, value kept", scoped, map[string]any{"is_secret": f}, http.StatusForbidden, true},
		{"is_secret false, value sent as ***", scoped, map[string]any{"is_secret": f, "value": secretMask}, http.StatusForbidden, true},
		{"is_secret false with a new value", scoped, map[string]any{"is_secret": f, "value": "replaced"}, http.StatusOK, false},
		{"is_secret false with secrets:read", secretsTokenCtx("admin", strp("write,secrets:read")), map[string]any{"is_secret": f}, http.StatusOK, false},
		{"is_secret false, nil-scope token", secretsTokenCtx("admin", nil), map[string]any{"is_secret": f}, http.StatusOK, false},
		{"is_secret false, admin session", secretsSessionCtx("admin", middleware.AuthMethodJWTCookie), map[string]any{"is_secret": f}, http.StatusOK, false},
	}
	for _, tt := range tests {
		s := stubEnvQueries(t)
		rr := httptest.NewRecorder()
		HandleUpdateGlobalEnvVar(rr, secretsReq(tt.ctx, http.MethodPut, "/admin/env-vars/4", tt.body, map[string]string{"id": "4"}))
		if rr.Code != tt.want || (s.globalSaved != nil) != (tt.want == http.StatusOK) {
			t.Errorf("%s: %d (saved %v), want %d: %s", tt.name, rr.Code, s.globalSaved != nil, tt.want, rr.Body.String())
			continue
		}
		checkSecretsRefusal(t, tt.name, rr, tt.want, tt.scope)
	}
}

func checkSecretsRefusal(t *testing.T, name string, rr *httptest.ResponseRecorder, want int, scope bool) {
	t.Helper()
	if want != http.StatusForbidden {
		return
	}
	b := decodeSecretsBody(t, rr)
	var data map[string]any
	_ = json.Unmarshal(b.Data, &data)
	if scope && (b.ErrorCode != 4101 || data["code"] != "scope_missing" || data["needed"] != middleware.ScopeSecretsRead) {
		t.Errorf("%s: body %s, want 4101 scope_missing needed secrets:read", name, rr.Body.String())
	}
	if !scope && b.ErrorCode == 4101 {
		t.Errorf("%s: refused for the scope, want the role refusal: %s", name, rr.Body.String())
	}
}

func secretsCallerMasked(ctx context.Context) bool {
	return !canReadSecrets(httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
}

func TestUnmarkRevealsOpaqueEnv(t *testing.T) {
	keys := map[string]bool{"A": true}
	if got := unmarkReveals(strp(`not json`), strp(`not json`), keys, map[string]bool{}); len(got) != 1 {
		t.Fatalf("an unparseable env must count every unmarked key, got %v", got)
	}
	if got := unmarkReveals(strp(`{"A":"x"}`), strp(`{"A":"x"}`), keys, keys); len(got) != 0 {
		t.Fatalf("a key still secret reveals nothing, got %v", got)
	}
}
