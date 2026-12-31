package middleware

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	monitor "github.com/aidenappl/go-monitor"
	oidcsession "github.com/aidenappl/go-oidc-session"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/jwt"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/sso"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/aidenappl/lattice-api/tools"
)

const (
	UserContextKey       contextKey = "user"
	AuthMethodContextKey contextKey = "auth_method"
	APITokenIDContextKey contextKey = "api_token_id"
	APITokenScopesKey    contextKey = "api_token_scopes"
	latticeTokenName                = "lattice-access-token"
)

// How DualAuthMiddleware authenticated a request. RequireSessionAdmin admits
// only the browser-session methods.
const (
	AuthMethodJWTHeader = "jwt_header"
	AuthMethodSSO       = "sso_session"
	AuthMethodJWTCookie = "jwt_cookie"
	AuthMethodAPIToken  = "api_token"
)

// GetAuthMethodFromContext returns how the request was authenticated, or "".
func GetAuthMethodFromContext(ctx context.Context) string {
	m, _ := ctx.Value(AuthMethodContextKey).(string)
	return m
}

func withAuthMethod(r *http.Request, method string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), AuthMethodContextKey, method))
}

// GetUserFromContext returns the authenticated user injected by DualAuthMiddleware.
func GetUserFromContext(ctx context.Context) (*structs.User, bool) {
	user, ok := ctx.Value(UserContextKey).(*structs.User)
	return user, ok
}

// withUser attaches an authenticated user to the request — to its context, to
// the request's Monitor event, and to every event emitted while serving it.
// Only ever called after a credential has been verified.
func withUser(w http.ResponseWriter, r *http.Request, user *structs.User) *http.Request {
	id := strconv.Itoa(user.ID)
	SetUser(w, id)
	ctx := context.WithValue(r.Context(), UserContextKey, user)
	return r.WithContext(monitor.WithUserID(ctx, id))
}

// DualAuthMiddleware checks authentication from either:
// 1. Lattice-issued JWT (local users) via Authorization: Bearer header
// 2. Lattice-issued JWT from lattice-access-token cookie
// SSO users receive Lattice JWTs via the SSO callback, so they authenticate
// the same way as local users after login.
func DualAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearerToken := extractBearerToken(r)

		// Try Lattice JWT from Authorization header
		if bearerToken != "" {
			if user := validateLatticeToken(r.Context(), bearerToken); user != nil {
				next.ServeHTTP(w, withUser(w, withAuthMethod(r, AuthMethodJWTHeader), user))
				return
			}
		}

		// SSO session cookie. Authenticate refreshes the provider tokens when
		// due; a provider outage is 503, never 401 — a 401 would send the
		// browser to re-authenticate against the provider that is down.
		if c, err := r.Cookie(sso.SessionCookie); err == nil && c.Value != "" {
			s, err := sso.Manager().Authenticate(w, r)
			if errors.Is(err, oidcsession.ErrProviderUnavailable) {
				responder.SendError(w, http.StatusServiceUnavailable, "identity provider unavailable, retry shortly")
				return
			}
			if err == nil {
				if user := sessionUser(s); user != nil {
					next.ServeHTTP(w, withUser(w, withAuthMethod(r.WithContext(oidcsession.WithSession(r.Context(), s)), AuthMethodSSO), user))
					return
				}
			} else if !errors.Is(err, oidcsession.ErrNoSession) && !errors.Is(err, oidcsession.ErrSessionEnded) {
				logger.ErrorCtx(r.Context(), "auth", "sso session lookup failed", logger.F{"error": err})
			}
		}

		// Try Lattice JWT from cookie
		if cookie, err := r.Cookie(latticeTokenName); err == nil && cookie.Value != "" {
			if user := validateLatticeToken(r.Context(), cookie.Value); user != nil {
				next.ServeHTTP(w, withUser(w, withAuthMethod(r, AuthMethodJWTCookie), user))
				return
			}
		}

		// Try API token (long-lived) from Authorization header
		if bearerToken != "" {
			if user, apiToken := validateApiToken(r.Context(), bearerToken); user != nil {
				if !apiTokenScopeAllows(apiToken.Scopes, r.Method, r.URL.Path) {
					responder.SendError(w, http.StatusForbidden, "api token scope does not permit this operation")
					return
				}
				ctx := context.WithValue(r.Context(), APITokenIDContextKey, apiToken.ID)
				r = r.WithContext(context.WithValue(ctx, APITokenScopesKey, derefScopes(apiToken.Scopes)))
				next.ServeHTTP(w, withUser(w, withAuthMethod(r, AuthMethodAPIToken), user))
				return
			}
		}

		responder.SendError(w, http.StatusUnauthorized, "authentication required")
	})
}

// GetAPITokenIDFromContext returns the id of the API token that authenticated
// the request, when one did (APL-930 records it as a VM's creator).
func GetAPITokenIDFromContext(ctx context.Context) (int, bool) {
	id, ok := ctx.Value(APITokenIDContextKey).(int)
	return id, ok
}

// RejectPending blocks users with role "pending" from accessing protected routes.
// Pending users can still access /auth/self to check their status.
func RejectPending(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := GetUserFromContext(r.Context())
		if ok && user != nil && user.Role == "pending" {
			responder.SendErrorWithCode(w, http.StatusForbidden, "your account is pending admin approval", 4004)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAdmin wraps a handler to require the authenticated user has admin role.
func RequireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := GetUserFromContext(r.Context())
		if !ok || user == nil {
			responder.SendError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if user.Role != "admin" {
			responder.SendError(w, http.StatusForbidden, "admin access required")
			return
		}
		next(w, r)
	}
}

// RequireSessionAdmin requires an admin authenticated by a person's own
// credentials: a local JWT (header or cookie) or an SSO session, never a
// long-lived API token (APL-923: server enrolment and server settings are
// for humans). An API token, even an admin's, gets 403 error_code 4031.
func RequireSessionAdmin(next http.HandlerFunc) http.HandlerFunc {
	return RequireAdmin(func(w http.ResponseWriter, r *http.Request) {
		switch GetAuthMethodFromContext(r.Context()) {
		case AuthMethodJWTHeader, AuthMethodJWTCookie, AuthMethodSSO:
			next(w, r)
		default:
			responder.SendErrorWithCode(w, http.StatusForbidden, "requires a signed-in admin", 4031)
		}
	})
}

// IsSessionAuth reports whether a person's own sign-in (local JWT or SSO
// session) authenticated the request, not an API token.
func IsSessionAuth(ctx context.Context) bool {
	switch GetAuthMethodFromContext(ctx) {
	case AuthMethodJWTHeader, AuthMethodJWTCookie, AuthMethodSSO:
		return true
	}
	return false
}

// RequireSessionEditor is RequireSessionAdmin for editor-level actions:
// editor or admin, signed in by browser session, never an API token
// (403 error_code 4031). APL-929: silencing a host's alerts is for people.
func RequireSessionEditor(next http.HandlerFunc) http.HandlerFunc {
	return RequireEditor(func(w http.ResponseWriter, r *http.Request) {
		switch GetAuthMethodFromContext(r.Context()) {
		case AuthMethodJWTHeader, AuthMethodJWTCookie, AuthMethodSSO:
			next(w, r)
		default:
			responder.SendErrorWithCode(w, http.StatusForbidden, "requires a signed-in editor", 4031)
		}
	})
}

// RequireEditor wraps a handler to require the authenticated user has admin or editor role.
func RequireEditor(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := GetUserFromContext(r.Context())
		if !ok || user == nil {
			responder.SendError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if user.Role != "admin" && user.Role != "editor" {
			responder.SendError(w, http.StatusForbidden, "editor access required")
			return
		}
		next(w, r)
	}
}

// WorkerTokenAuth validates a worker API token from the X-Worker-Token header.
// Query parameter auth is only allowed for WebSocket upgrade requests because
// WebSocket clients cannot set custom headers during the HTTP upgrade handshake.
// Returns the worker_id on success.
func WorkerTokenAuth(r *http.Request) (int, bool) {
	workerID, _, ok := WorkerTokenAuthWithID(r)
	return workerID, ok
}

// WorkerTokenAuthWithID is WorkerTokenAuth that also returns the token's
// worker_tokens id, so a seed-token rotation can tell which token a
// reconnect used (APL-930).
func WorkerTokenAuthWithID(r *http.Request) (int, int, bool) {
	token := r.Header.Get("X-Worker-Token")
	// Allow query param only for WebSocket upgrades (clients can't set headers)
	if token == "" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		token = r.URL.Query().Get("token")
	}
	if token == "" {
		return 0, 0, false
	}

	hash := tools.HashToken(token)
	wt, err := query.GetWorkerTokenByHash(db.DB, hash)
	if err != nil || wt == nil || !wt.Active {
		return 0, 0, false
	}

	// Update last_used_at. Not worth refusing the worker over, but a token
	// whose use stops being recorded is invisible to anyone auditing it.
	if err := query.TouchWorkerToken(db.DB, wt.ID); err != nil {
		logger.WarnCtx(r.Context(), "auth", "could not record worker token use", logger.F{"worker_token_id": wt.ID, "worker_id": wt.WorkerID, "error": err})
	}

	return wt.WorkerID, wt.ID, true
}

// API token scope model. A token's Scopes column is a comma-separated list of
// scope names. Recognized values:
//
//	read  — safe (GET/HEAD/OPTIONS) requests only
//	write — read + mutating requests (still subject to the user's RBAC role)
//	admin — same request surface as write (admin-only routes are still gated by
//	        RequireAdmin against the owning user's role)
//
// A nil/empty scope means the token is UNRESTRICTED — this is the backward-
// compatible default for tokens minted before scope enforcement existed (the
// dashboard and MCP never sent a scopes field, so every existing token is nil).
//
// Resource scopes (APL-929) grant only their own surface, and VM writes need
// them even on tokens whose other scopes are unrestricted:
//
//	servers:read    — GET /admin/servers… and /admin/updates
//	vms:read        — GET /admin/vms…
//	vms:plan        — vms:read + POST /admin/vms/plan
//	vms:create      — vms:plan + create, and start/stop/resize/retry/destroy
//	                  of VMs this token created
//	vms:destroy:own — destroy VMs this token created (without vms:create)
//
// The nil-scope exception does NOT extend to VMs: a nil, read, write or
// admin token may read VMs but never plan, create, change or destroy one.
//
//	db:query        — POST /admin/database-instances/{id}/query (APL-1232).
//	                  Every token with explicit scopes needs it there, write
//	                  and admin included (RequireDBQueryScope); a nil-scope
//	                  token keeps access. With read (or alone) it grants that
//	                  one POST. RequireAdmin still applies to the owner.
//	db:credentials  — the routes that return a database instance's passwords:
//	                  GET …/credentials, POST …/reveal and POST …/console
//	                  (its argv carries the password). Every token with
//	                  explicit scopes needs it there (RequireTokenScope). It
//	                  does NOT widen the method gate: a read token stays
//	                  refused on the two POSTs.
//	containers:exec — container shells over /ws/admin (exec_start/input/
//	                  resize/close). Every token with explicit scopes needs
//	                  it; the session's role check (editor+) still applies.
//	secrets:read    — secret env values: stack env vars named in
//	                  secret_env_keys and global env vars with is_secret.
//	                  A token with explicit scopes but without it gets them
//	                  as "***", as a non-admin does, and may not make a
//	                  secret readable (unmark it, or set is_secret false,
//	                  while keeping its value). The owner must still be an
//	                  admin. It grants no request of its own: pair it with
//	                  read or write (routers.canReadSecrets).
//
// These four (APL-1232) close surfaces a scoped token used to reach through
// write/admin, or through read on the /ws/admin GET upgrade; a nil-scope
// token and a person signed in by session keep access.
const (
	ScopeRead           = "read"
	ScopeWrite          = "write"
	ScopeAdmin          = "admin"
	ScopeServersRead    = "servers:read"
	ScopeVMsRead        = "vms:read"
	ScopeVMsPlan        = "vms:plan"
	ScopeVMsCreate      = "vms:create"
	ScopeVMsDestroyOwn  = "vms:destroy:own"
	ScopeDBQuery        = "db:query"
	ScopeDBCredentials  = "db:credentials"
	ScopeContainersExec = "containers:exec"
	ScopeSecretsRead    = "secrets:read"
)

// VM operations a token scope is checked against.
const (
	VMOpRead    = "read"
	VMOpPlan    = "plan"
	VMOpCreate  = "create"
	VMOpManage  = "manage" // start, stop, resize, retry
	VMOpDestroy = "destroy"
)

func derefScopes(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func scopeSet(scopes string) map[string]bool {
	out := map[string]bool{}
	for _, p := range strings.Split(scopes, ",") {
		if v := strings.TrimSpace(strings.ToLower(p)); v != "" {
			out[v] = true
		}
	}
	return out
}

// VMScopeNeeded is the scope an API token needs for a VM operation.
func VMScopeNeeded(op string) string {
	switch op {
	case VMOpRead:
		return ScopeVMsRead
	case VMOpPlan:
		return ScopeVMsPlan
	case VMOpDestroy:
		return ScopeVMsDestroyOwn
	}
	return ScopeVMsCreate
}

// VMScopeAllows reports whether an API token's scopes permit a VM
// operation. Reads are allowed for every token that could read before
// (nil, read, write, admin) and for any vms:* scope; everything else needs
// its explicit vms:* scope.
func VMScopeAllows(scopes, op string) bool {
	has := scopeSet(scopes)
	switch op {
	case VMOpRead:
		return len(has) == 0 || has[ScopeRead] || has[ScopeWrite] || has[ScopeAdmin] ||
			has[ScopeVMsRead] || has[ScopeVMsPlan] || has[ScopeVMsCreate] || has[ScopeVMsDestroyOwn]
	case VMOpPlan:
		return has[ScopeVMsPlan] || has[ScopeVMsCreate]
	case VMOpCreate, VMOpManage:
		return has[ScopeVMsCreate]
	case VMOpDestroy:
		return has[ScopeVMsCreate] || has[ScopeVMsDestroyOwn]
	}
	return false
}

// GetAPITokenScopesFromContext returns the authenticating token's scopes
// ("" for unrestricted) and whether a token authenticated the request.
func GetAPITokenScopesFromContext(ctx context.Context) (string, bool) {
	if GetAuthMethodFromContext(ctx) != AuthMethodAPIToken {
		return "", false
	}
	v, _ := ctx.Value(APITokenScopesKey).(string)
	return v, true
}

// RequireVMScope checks an API token against a VM operation's scope (people
// pass through; their role checks apply). Every /admin/vms route is wrapped
// in it: DualAuth defers those paths here. Refusal: 403, error_code 4101,
// data {code: scope_missing, needed}.
func RequireVMScope(op string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if scopes, isToken := GetAPITokenScopesFromContext(r.Context()); isToken && !VMScopeAllows(scopes, op) {
			needed := VMScopeNeeded(op)
			logger.EventCtx(r.Context(), logger.LevelWarn, "vm.denied", "vm", "vm operation denied", logger.F{"code": "scope_missing", "op": op, "needed": needed})
			responder.SendErrorWithData(w, http.StatusForbidden, "api token lacks the "+needed+" scope", 4101,
				map[string]any{"code": "scope_missing", "needed": needed})
			return
		}
		next(w, r)
	}
}

// TokenScopeAllows reports whether an API token's scopes permit a surface
// gated by scope (APL-1232): a nil/empty set (legacy, unrestricted) does, and
// otherwise only one that names scope, whatever else it holds.
func TokenScopeAllows(scopes, scope string) bool {
	has := scopeSet(scopes)
	return len(has) == 0 || has[scope]
}

// RequireTokenScope gates a route on scope for API tokens with explicit
// scopes (TokenScopeAllows); people signed in by session pass through, and
// the route's role check wraps it either way. It never widens DualAuth's
// method gate. Refusal: 403, error_code 4101, data {code: scope_missing,
// needed}, and a warn event named after the scope (db:credentials →
// db.credentials.denied).
func RequireTokenScope(scope string, next http.HandlerFunc) http.HandlerFunc {
	event := strings.ReplaceAll(scope, ":", ".") + ".denied"
	return func(w http.ResponseWriter, r *http.Request) {
		if scopes, isToken := GetAPITokenScopesFromContext(r.Context()); isToken && !TokenScopeAllows(scopes, scope) {
			logger.EventCtx(r.Context(), logger.LevelWarn, event, "auth", "api token lacks the "+scope+" scope",
				logger.F{"code": "scope_missing", "needed": scope, "path": r.URL.Path})
			responder.SendErrorWithData(w, http.StatusForbidden, "api token lacks the "+scope+" scope", 4101,
				map[string]any{"code": "scope_missing", "needed": scope})
			return
		}
		next(w, r)
	}
}

// RequireDBQueryScope gates the managed-database query route (APL-1232): an
// API token with explicit scopes needs db:query, whatever else it holds
// (write and admin included), because the route reads every managed
// database, credential columns included. Nil-scope (legacy, unrestricted)
// tokens and people pass through; RequireAdmin wraps it either way.
// Refusal: 403, error_code 4101, data {code: scope_missing, needed: db:query}.
func RequireDBQueryScope(next http.HandlerFunc) http.HandlerFunc {
	return RequireTokenScope(ScopeDBQuery, next)
}

// isDBQueryPath reports whether path is /admin/database-instances/{id}/query.
func isDBQueryPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/admin/database-instances/")
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(rest, "/query")
	return ok && id != "" && !strings.Contains(id, "/")
}

func isSafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// apiTokenScopeAllows reports whether an API token carrying the given scopes
// string may perform a request with the given HTTP method. A nil/empty scope is
// unrestricted; a scope granting write/admin allows all methods; anything else
// (read-only or unknown-but-non-write) is limited to safe methods.
//
// /admin/vms paths are deferred to RequireVMScope on each route, which
// answers with a structured scope_missing. Tokens holding only resource
// scopes (servers:*, vms:*, db:query) reach only their own surface.
func apiTokenScopeAllows(scopes *string, method, path string) bool {
	if path == "/admin/vms" || strings.HasPrefix(path, "/admin/vms/") {
		return true
	}
	has := scopeSet(derefScopes(scopes))
	if len(has) == 0 || has[ScopeWrite] || has[ScopeAdmin] {
		return true // unrestricted (legacy token), or write/admin
	}
	if !isSafeMethod(method) {
		// db:query grants its one POST to a read (or db:query-only) token;
		// RequireDBQueryScope and RequireAdmin still decide on the route.
		return has[ScopeDBQuery] && method == http.MethodPost && isDBQueryPath(path)
	}
	if has[ScopeRead] {
		return true
	}
	if has[ScopeServersRead] && (path == "/admin/servers" || strings.HasPrefix(path, "/admin/servers/") || path == "/admin/updates") {
		return true
	}
	return false
}

// NormalizeApiTokenScopes validates and canonicalizes a user-supplied scopes
// string. It returns the normalized value (lowercased, trimmed, de-duplicated,
// comma-joined) and false if any token is not a recognized scope. A nil input
// (no scopes field) is accepted as-is (unrestricted).
func NormalizeApiTokenScopes(scopes *string) (*string, bool) {
	if scopes == nil {
		return nil, true
	}
	raw := strings.TrimSpace(*scopes)
	if raw == "" {
		return nil, true
	}
	seen := make(map[string]struct{})
	var out []string
	for _, p := range strings.Split(raw, ",") {
		v := strings.TrimSpace(strings.ToLower(p))
		if v == "" {
			continue
		}
		switch v {
		case ScopeRead, ScopeWrite, ScopeAdmin, ScopeServersRead, ScopeVMsRead, ScopeVMsPlan, ScopeVMsCreate, ScopeVMsDestroyOwn, ScopeDBQuery, ScopeDBCredentials, ScopeContainersExec, ScopeSecretsRead:
		default:
			return nil, false
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, true
	}
	joined := strings.Join(out, ",")
	return &joined, true
}

func validateApiToken(ctx context.Context, tokenStr string) (*structs.User, *structs.ApiToken) {
	hash := tools.HashToken(tokenStr)
	apiToken, err := query.GetApiTokenByHash(db.DB, hash)
	if err != nil || apiToken == nil || !apiToken.Active {
		return nil, nil
	}

	user, err := query.GetUserByID(db.DB, apiToken.UserID)
	if err != nil || user == nil || !user.Active {
		return nil, nil
	}

	if err := query.TouchApiToken(db.DB, apiToken.ID); err != nil {
		// As for worker tokens: the request proceeds, the lapse is recorded.
		logger.WarnCtx(ctx, "auth", "could not record api token use", logger.F{"api_token_id": apiToken.ID, "user_id": user.ID, "error": err})
	}

	return user, apiToken
}

func validateLatticeToken(ctx context.Context, tokenStr string) *structs.User {
	claims, err := jwt.ValidateToken(tokenStr)
	if err != nil || claims.Type != "access" {
		return nil
	}

	user, err := query.GetUserByID(db.DB, claims.UserID)
	if err != nil || user == nil || !user.Active {
		return nil
	}

	// Reject tokens issued at or before the revocation timestamp. Using !After
	// (rather than Before) so a token minted in the same second as the revocation
	// is also rejected; a nil iat is treated as revoked (ValidateToken already
	// rejects nil iat, this is belt-and-suspenders).
	if user.TokensRevokedAt != nil {
		if claims.IssuedAt == nil || !claims.IssuedAt.Time.After(*user.TokensRevokedAt) {
			return nil
		}
	}

	// SSO users authenticate with the lattice_session cookie (sso.Manager),
	// whose lifetime is the identity provider's. A Lattice JWT for one is from
	// before that change; refusing it sends the browser through a silent
	// re-authentication that replaces it with a real session.
	if user.AuthType == "sso" {
		return nil
	}

	return user
}

// sessionUser loads the active user an SSO session belongs to.
func sessionUser(s *oidcsession.Session) *structs.User {
	user, err := query.GetUserByID(db.DB, int(s.UserID))
	if err != nil || user == nil || !user.Active {
		return nil
	}
	return user
}

func extractBearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return ""
	}
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return ""
	}
	return parts[1]
}

// HostTokenAuth validates a lattice-host token from X-Host-Token (or ?token=
// on a WebSocket upgrade only) and returns its server id (APL-923).
func HostTokenAuth(r *http.Request) (int, bool) {
	token := r.Header.Get("X-Host-Token")
	if token == "" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		token = r.URL.Query().Get("token")
	}
	if token == "" {
		return 0, false
	}
	ht, err := query.GetActiveHostTokenByHash(db.DB, tools.HashToken(token))
	if err != nil || ht == nil {
		return 0, false
	}
	if err := query.TouchHostToken(db.DB, ht.ID); err != nil {
		logger.WarnCtx(r.Context(), "auth", "could not record host token use", logger.F{"host_token_id": ht.ID, "server_id": ht.ServerID, "error": err})
	}
	return ht.ServerID, true
}
