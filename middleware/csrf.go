package middleware

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/aidenappl/lattice-api/env"
	"github.com/aidenappl/lattice-api/sso"
)

const csrfCookieName = "lattice-csrf"
const csrfHeaderName = "X-CSRF-Token"

// CSRFMiddleware implements the double-submit cookie pattern for CSRF protection.
// It sets a lattice-csrf cookie on first visit (not rotated per-request) and validates
// that mutating requests include a matching X-CSRF-Token header.
func CSRFMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ensure CSRF cookie exists (set on first visit, not rotated per-request)
		if _, err := r.Cookie(csrfCookieName); err != nil {
			setCSRFCookie(w)
		}

		// Skip validation for safe methods
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}

		// Skip for Bearer token auth — but ONLY when the request is not also
		// carrying a session cookie. A cross-site attacker cannot set an
		// Authorization header, so a pure-Bearer request is not a CSRF vector; but
		// if a session cookie is present the request may actually be authenticated
		// by that cookie, so CSRF must still be enforced (don't let an attached
		// Bearer header waive it for a cookie-authed browser request).
		// A bearer-token request is not CSRF-able — unless the browser also
		// carries a session cookie, in which case a forged request could add a
		// junk Authorization header and ride the cookie. Exempt only when
		// neither session cookie is present.
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			_, jwtErr := r.Cookie(latticeTokenName)
			_, ssoErr := r.Cookie(sso.SessionCookie)
			if jwtErr != nil && ssoErr != nil {
				next.ServeHTTP(w, r)
				return
			}
		}

		// Skip exempt paths
		path := r.URL.Path
		//
		// ⚠️ /auth/sso/backchannel-logout IS NOT OPTIONAL. It is a server-to-server
		// POST from the identity provider (OIDC Back-Channel Logout 1.0 §2.5) with
		// no cookie, no Bearer token and no custom header, so without this it hits
		// the double-submit check it can never satisfy and is refused 403. The
		// provider then retries six times, marks the delivery exhausted, and
		// revocation silently stays at poll speed while the endpoint looks like a
		// broken receiver. monitor-core shipped exactly that on 2026-08-08 with a
		// PASSING routing test, because the router was never what rejected it.
		//
		// Exempting is correct: CSRF defends ambient cookie authority and this
		// endpoint has none — its only authentication is the signature on the logout
		// token, verified against the provider's JWKS, which is strictly stronger.
		//
		// /api/automations/{token} is exempt for the same reason as /api/deploy/:
		// it is called by CI with no cookie, and its only authentication is the
		// token in the path. Without this every automation webhook would 403.
		if path == "/auth/login" || path == "/auth/refresh" || path == "/ws/worker" || path == "/ws/host" || path == "/api/hosts/join" || strings.HasPrefix(path, "/api/deploy/") || strings.HasPrefix(path, "/api/automations/") || path == "/auth/sso/callback" || path == "/auth/sso/backchannel-logout" {
			next.ServeHTTP(w, r)
			return
		}

		// Validate
		cookie, err := r.Cookie(csrfCookieName)
		if err != nil || cookie.Value == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"success":false,"error":"csrf_error","error_message":"missing CSRF cookie","error_code":4030}`))
			return
		}
		headerToken := r.Header.Get(csrfHeaderName)
		if headerToken == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(headerToken)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"success":false,"error":"csrf_error","error_message":"CSRF token mismatch","error_code":4031}`))
			return
		}

		next.ServeHTTP(w, r)
	})
}

// setCSRFCookie generates a new CSRF token and sets it as a cookie on the response.
func setCSRFCookie(w http.ResponseWriter) {
	token := generateCSRFToken()
	secure := env.Environment == "production"

	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    token,
		Path:     "/",
		Domain:   env.CookieDomain,
		HttpOnly: false, // JavaScript needs to read this
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// generateCSRFToken returns a cryptographically random 32-byte hex-encoded token.
func generateCSRFToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}
