package routers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/tools"
)

func HandleCreateApiToken(w http.ResponseWriter, r *http.Request) {
	user, ok := middleware.GetUserFromContext(r.Context())
	if !ok || user == nil {
		responder.SendError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	var body struct {
		Name      string  `json:"name"`
		Scopes    *string `json:"scopes"`
		ExpiresIn string  `json:"expires_in"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.Name == "" {
		responder.MissingBodyFields(w, "name")
		return
	}
	if len(body.Name) > 255 {
		responder.SendError(w, http.StatusBadRequest, "name too long (max 255 characters)")
		return
	}

	// Validate/normalize scopes. Recognized: read, write, admin. Nil/empty is an
	// unrestricted token (backward-compatible default). Unknown scope values are
	// rejected so a caller can't mint a token whose scope is silently ignored.
	normalizedScopes, ok := middleware.NormalizeApiTokenScopes(body.Scopes)
	if !ok {
		responder.SendError(w, http.StatusBadRequest, "invalid scopes: allowed values are read, write, admin, servers:read, vms:read, vms:plan, vms:create, vms:destroy:own (comma-separated)")
		return
	}
	body.Scopes = normalizedScopes
	if status, msg := apiTokenMintAllowed(r, body.Scopes); status != 0 {
		responder.SendErrorWithCode(w, status, msg, 4031)
		return
	}

	var expiresAt *time.Time
	switch strings.ToLower(body.ExpiresIn) {
	case "never":
		// expiresAt stays nil — token never expires
	case "", "90d":
		t := time.Now().Add(90 * 24 * time.Hour)
		expiresAt = &t
	case "30d":
		t := time.Now().Add(30 * 24 * time.Hour)
		expiresAt = &t
	case "365d":
		t := time.Now().Add(365 * 24 * time.Hour)
		expiresAt = &t
	default:
		responder.SendError(w, http.StatusBadRequest, "invalid expires_in value, use: 30d, 90d, 365d, or never")
		return
	}

	plaintext, hash, err := tools.GenerateToken()
	if err != nil {
		responder.SendError(w, http.StatusInternalServerError, "failed to generate token", err)
		return
	}

	token, err := query.CreateApiToken(db.DB, query.CreateApiTokenRequest{
		UserID:    user.ID,
		Name:      body.Name,
		TokenHash: hash,
		Scopes:    body.Scopes,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		responder.QueryError(w, err, "failed to create api token")
		return
	}

	logAudit(r, "create", "api_token", intPtr(token.ID), strPtr(body.Name))
	responder.NewCreated(w, map[string]any{
		"token":        plaintext,
		"id":           token.ID,
		"user_id":      token.UserID,
		"name":         token.Name,
		"scopes":       token.Scopes,
		"expires_at":   token.ExpiresAt,
		"last_used_at": token.LastUsedAt,
		"active":       token.Active,
		"inserted_at":  token.InsertedAt,
		"updated_at":   token.UpdatedAt,
	}, "api token created")
}

// apiTokenMintAllowed stops self-escalation (APL-929): a token carrying any
// resource scope (servers:*, vms:*, and db:query since APL-1232) may only be
// minted by an admin signed in by browser session, never through an API
// token, so no agent can mint itself VM or database-query access. Plain read/write/admin tokens mint as before (editor+,
// any credential: lattice-mcp's lattice_create_api_token relies on it).
// Returns 0 when allowed, else the status and message (error_code 4031).
func apiTokenMintAllowed(r *http.Request, scopes *string) (int, string) {
	if scopes == nil || !strings.Contains(*scopes, ":") {
		return 0, ""
	}
	if !middleware.IsSessionAuth(r.Context()) {
		return http.StatusForbidden, "tokens with servers:*, vms:* or db:query scopes require a signed-in admin"
	}
	if u, ok := middleware.GetUserFromContext(r.Context()); !ok || u == nil || u.Role != "admin" {
		return http.StatusForbidden, "tokens with servers:*, vms:* or db:query scopes require a signed-in admin"
	}
	return 0, ""
}
