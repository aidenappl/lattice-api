package routers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"

	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/structs"
)

// secretMask is what a secret stack env value looks like to anyone who may not
// read it. It is also accepted back on update as "keep the stored value", so a
// client can save a stack's env vars without ever having seen its secrets.
const secretMask = "***"

// Stack env vars are stored as one JSON object (`env_vars`), and
// `secret_env_keys` is a JSON array naming the keys in it that are secret. The
// runner always receives real values: deploys read the stack row directly and
// never go through these helpers. Masking is for what the API hands to people.

// parseSecretKeys reads secret_env_keys. A malformed value is treated as "no
// secrets declared" rather than failing the request it is attached to.
func parseSecretKeys(raw *string) map[string]bool {
	keys := map[string]bool{}
	if raw == nil || *raw == "" {
		return keys
	}
	var list []string
	if err := json.Unmarshal([]byte(*raw), &list); err != nil {
		return keys
	}
	for _, k := range list {
		if k != "" {
			keys[k] = true
		}
	}
	return keys
}

// normalizeSecretKeys validates a client-supplied secret_env_keys value and
// returns it as a sorted, de-duplicated JSON array ("" for none).
func normalizeSecretKeys(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return "", fmt.Errorf("secret_env_keys must be a JSON array of key names")
	}
	seen := map[string]bool{}
	out := []string{}
	for _, k := range list {
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return "", nil
	}
	sort.Strings(out)
	b, _ := json.Marshal(out)
	return string(b), nil
}

// maskEnvVars replaces the value of every secret key with secretMask, or with
// replacement when given. Env vars that aren't a JSON object are returned
// unchanged when there are no secrets, and withheld entirely when there are:
// an unparseable blob can't be partially masked.
func maskEnvVars(envVars *string, secret map[string]bool, replacement string) *string {
	if envVars == nil || *envVars == "" || len(secret) == 0 {
		return envVars
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(*envVars), &obj); err != nil {
		empty := ""
		return &empty
	}
	for k := range obj {
		if secret[k] {
			obj[k] = replacement
		}
	}
	b, err := json.Marshal(obj)
	if err != nil {
		empty := ""
		return &empty
	}
	s := string(b)
	return &s
}

// mergeMaskedEnvVars resolves an incoming env_vars object against the stored
// one: any key that arrives as secretMask and exists in the stored object keeps
// its stored value. Everything else is taken as sent, so a key that was removed
// stays removed and a secret that was retyped is replaced.
func mergeMaskedEnvVars(stored *string, incoming string) (string, error) {
	if incoming == "" {
		return "", nil
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(incoming), &in); err != nil {
		return "", fmt.Errorf("env_vars must be a JSON object")
	}
	var old map[string]any
	if stored != nil && *stored != "" {
		_ = json.Unmarshal([]byte(*stored), &old)
	}
	for k, v := range in {
		if s, ok := v.(string); ok && s == secretMask {
			if prev, exists := old[k]; exists {
				in[k] = prev
			}
		}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// The env var handlers' queries and audit write. Swappable in tests.
var (
	envGetStack     = query.GetStackByID
	envUpdateStack  = query.UpdateStack
	envGetGlobal    = query.GetGlobalEnvVar
	envCreateGlobal = query.CreateGlobalEnvVar
	envUpdateGlobal = query.UpdateGlobalEnvVar
	envAudit        = logAudit
)

// secretsAccess is whether a request may see secret env values: stack env
// vars named in secret_env_keys and global env vars with is_secret.
type secretsAccess int

const (
	secretsVisible secretsAccess = iota
	// secretsRoleMasked: the user isn't an admin.
	secretsRoleMasked
	// secretsScopeMasked: an admin's API token with explicit scopes but
	// without secrets:read (APL-1232).
	secretsScopeMasked
)

// secretsAccessFor is the one rule for secret env values, global and stack
// alike: an admin sees them, except through an API token with explicit
// scopes that lacks secrets:read. A nil-scope (legacy, unrestricted) token
// and a person signed in by session go by role alone, as before.
func secretsAccessFor(r *http.Request) secretsAccess {
	user, ok := middleware.GetUserFromContext(r.Context())
	if !ok || user == nil || user.Role != "admin" {
		return secretsRoleMasked
	}
	if scopes, isToken := middleware.GetAPITokenScopesFromContext(r.Context()); isToken &&
		!middleware.TokenScopeAllows(scopes, middleware.ScopeSecretsRead) {
		return secretsScopeMasked
	}
	return secretsVisible
}

// canReadSecrets reports whether r may see secret env values (secretsAccessFor).
func canReadSecrets(r *http.Request) bool {
	return secretsAccessFor(r) == secretsVisible
}

// refuseDeclassify answers a caller who may not read secrets and tried to
// make one readable (what names the field, for the event). An admin's token
// without secrets:read gets 403, error_code 4101, data {code: scope_missing,
// needed: secrets:read} and a warn event secrets.denied, like
// RequireTokenScope; a non-admin gets the role refusal.
func refuseDeclassify(w http.ResponseWriter, r *http.Request, what string) {
	if secretsAccessFor(r) == secretsScopeMasked {
		needed := middleware.ScopeSecretsRead
		logger.EventCtx(r.Context(), logger.LevelWarn, "secrets.denied", "auth", "api token lacks the "+needed+" scope",
			logger.F{"code": "scope_missing", "needed": needed, "path": r.URL.Path, "what": what})
		responder.SendErrorWithData(w, http.StatusForbidden, "api token lacks the "+needed+" scope", 4101,
			map[string]any{"code": "scope_missing", "needed": needed})
		return
	}
	responder.SendError(w, http.StatusForbidden, "only admins can unmark a secret env var")
}

// unmarkReveals lists the keys a secret_env_keys change would make readable:
// those leaving the secret set whose value stays as stored in the resulting
// env vars (final). Unmarking a key whose value is removed or replaced in the
// same request reveals nothing. Env vars that aren't a JSON object can't be
// compared, so then every unmarked key counts (maskEnvVars withholds such a
// blob while any key is secret).
func unmarkReveals(stored, final *string, oldKeys, newKeys map[string]bool) []string {
	var old, next map[string]any
	opaque := false
	if stored != nil && *stored != "" && json.Unmarshal([]byte(*stored), &old) != nil {
		opaque = true
	}
	if final != nil && *final != "" && json.Unmarshal([]byte(*final), &next) != nil {
		opaque = true
	}
	var out []string
	for k := range oldKeys {
		if newKeys[k] {
			continue
		}
		prev, had := old[k]
		now, has := next[k]
		if opaque || (had && has && reflect.DeepEqual(prev, now)) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// stackForUser returns the stack as the requesting user may see it.
func stackForUser(r *http.Request, s *structs.Stack) *structs.Stack {
	if s == nil || canReadSecrets(r) {
		return s
	}
	masked := *s
	masked.EnvVars = maskEnvVars(s.EnvVars, parseSecretKeys(s.SecretEnvKeys), secretMask)
	return &masked
}

// stacksForUser is stackForUser over a list.
func stacksForUser(r *http.Request, stacks *[]structs.Stack) *[]structs.Stack {
	if stacks == nil || canReadSecrets(r) {
		return stacks
	}
	out := make([]structs.Stack, len(*stacks))
	for i := range *stacks {
		out[i] = *stackForUser(r, &(*stacks)[i])
	}
	return &out
}
