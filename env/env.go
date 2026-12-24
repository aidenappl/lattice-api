package env

import (
	"context"
	"fmt"
	"os"

	"github.com/aidenappl/lattice-api/logger"
)

var (
	Port        = getEnv("PORT", "8000")
	Environment = getEnv("ENVIRONMENT", "production")
	LogLevel    = getEnv("LOG_LEVEL", "info")
	LogFormat   = getEnv("LOG_FORMAT", "text") // "text" or "json"
	CoreDBDSN   = getEnvOrPanic("DATABASE_DSN")

	// JWT signing key for local auth tokens
	JWTSigningKey = getEnvOrPanic("JWT_SIGNING_KEY")

	// Bootstrap admin credentials (creates initial local admin if no users exist)
	LatticeAdminEmail    = getEnv("LATTICE_ADMIN_EMAIL", "")
	LatticeAdminPassword = getEnv("LATTICE_ADMIN_PASSWORD", "")

	// SSO OAuth2 configuration (optional — enables "Sign in with SSO" on the login page)
	SSOClientID       = getEnv("SSO_CLIENT_ID", "")
	SSOClientSecret   = getEnv("SSO_CLIENT_SECRET", "")
	SSOAuthorizeURL   = getEnv("SSO_AUTHORIZE_URL", "")
	SSOTokenURL       = getEnv("SSO_TOKEN_URL", "")
	SSOUserInfoURL    = getEnv("SSO_USERINFO_URL", "")
	SSORedirectURL    = getEnv("SSO_REDIRECT_URL", "")
	SSOLogoutURL      = getEnv("SSO_LOGOUT_URL", "")
	SSOScopes         = getEnv("SSO_SCOPES", "openid email profile")
	SSOUserIdentifier = getEnv("SSO_USER_IDENTIFIER", "email") // field in userinfo to match user
	SSOButtonLabel    = getEnv("SSO_BUTTON_LABEL", "Sign in with SSO")
	SSOAutoProvision  = getEnv("SSO_AUTO_PROVISION", "true") == "true" // auto-create users on first SSO login
	SSOPostLoginURL   = getEnv("SSO_POST_LOGIN_URL", "/")              // URL to redirect to after SSO login (frontend URL)

	// Activity sink (optional): audited actions by SSO users are mirrored here,
	// authenticated with the SSO client credentials. Empty reports nothing.
	ActivityReportURL = getEnv("ACTIVITY_REPORT_URL", "")

	// TLS (optional — for local HTTPS development)
	TLSCert = getEnv("TLS_CERT", "")
	TLSKey  = getEnv("TLS_KEY", "")

	// CORS
	AllowedOrigins = getEnv("ALLOWED_ORIGINS", "")

	// TrustedProxies is a comma-separated list of proxy IPs or CIDRs whose
	// X-Forwarded-For / X-Real-IP headers are trusted for deriving the real
	// client IP (used by rate limiting). Empty (default) means the client IP is
	// always taken from the TCP peer (RemoteAddr) and forwarding headers are
	// ignored — this prevents header spoofing from bypassing rate limits.
	TrustedProxies = getEnv("TRUSTED_PROXIES", "")

	// Cookie domain (e.g. ".appleby.cloud") — required when frontend and API
	// are on different subdomains so that cookies are readable cross-subdomain.
	CookieDomain = getEnv("COOKIE_DOMAIN", "")

	// Encryption key for secrets (optional — 64 hex chars / 32 bytes AES-256-GCM)
	EncryptionKey = getEnv("ENCRYPTION_KEY", "")

	// Docker update configuration (for self-update capability).
	DockerComposeDir      = getEnv("DOCKER_COMPOSE_DIR", "")
	APIServiceName        = getEnv("API_SERVICE_NAME", "lattice-api")
	WebServiceName        = getEnv("WEB_SERVICE_NAME", "lattice-web")
	DockerHelperContainer = getEnv("DOCKER_HELPER_CONTAINER", "lattice-docker-helper")
	// ControlPlaneDBContainer is the MariaDB container hostdisk runs `df` in
	// for the data dir's free space (APL-121); empty asks MariaDB (@@hostname
	// is its container ID).
	ControlPlaneDBContainer = getEnv("CONTROL_PLANE_DB_CONTAINER", "")
	// Compose variables holding each service's image tag. The compose file
	// interpolates these (image: .../lattice-api:${LATTICE_API_TAG:-latest}) so
	// a targeted update can pin a version by writing the env file instead of
	// editing docker-compose.yml by hand.
	APITagEnvVar     = getEnv("API_TAG_ENV_VAR", "LATTICE_API_TAG")
	WebTagEnvVar     = getEnv("WEB_TAG_ENV_VAR", "LATTICE_WEB_TAG")
	RegistryURL      = getEnv("REGISTRY_URL", "")
	RegistryUsername = getEnv("REGISTRY_USERNAME", "")
	RegistryPassword = getEnv("REGISTRY_PASSWORD", "")

	// VM provisioning (APL-930). VMOrchestratorURL is the runner WebSocket URL
	// written into a new VM's seed; VMSSHAuthorizedKeys (newline- or
	// comma-separated OpenSSH public keys) go to its "lattice" admin user.
	VMOrchestratorURL   = getEnvNonEmpty("VM_ORCHESTRATOR_URL", "wss://lattice-api.appleby.cloud/ws/worker")
	VMSSHAuthorizedKeys = getEnv("VM_SSH_AUTHORIZED_KEYS", "")
	// UniFi fixed-IP reservations for new VMs, all optional: without
	// UNIFI_URL and UNIFI_API_KEY a VM gets plain DHCP and its IP comes from
	// the runner's registration. UNIFI_IP_RANGE is "first-last", e.g.
	// "10.0.5.100-10.0.5.199".
	UnifiURL     = getEnv("UNIFI_URL", "")
	UnifiAPIKey  = getEnv("UNIFI_API_KEY", "")
	UnifiSite    = getEnvNonEmpty("UNIFI_SITE", "default")
	UnifiIPRange = getEnv("UNIFI_IP_RANGE", "")
	// The controller's certificate: UNIFI_CA_FILE (PEM path, mounted
	// read-only) and/or UNIFI_TLS_FINGERPRINT (leaf SHA-256 pin). Neither =
	// system roots. Verification is never skipped.
	UnifiCAFile         = getEnv("UNIFI_CA_FILE", "")
	UnifiTLSFingerprint = getEnv("UNIFI_TLS_FINGERPRINT", "")
	// Alert email provider (APL-895): "smtp" (default, the settings-table
	// SMTP server), "courier" (Courier's API with LATTICE_COURIER_KEY), or
	// "both" (SMTP delivers; Courier gets a copy too, captured while the
	// Courier app is in shadow mode). Unknown values fall back to smtp.
	MailProvider = getEnv("MAIL_PROVIDER", "smtp")
	// LatticeCourierKey is the Courier app key (Keyring LATTICE_COURIER_KEY,
	// put in the host's .env like the other secrets). Required for courier
	// and both.
	LatticeCourierKey = getEnv("LATTICE_COURIER_KEY", "")
	CourierURL        = getEnv("COURIER_URL", "https://courier.appleby.cloud")
	// CourierFrom is the From address Courier mail uses: it must be on a
	// domain granted to the Courier app (appleby.cloud).
	CourierFrom = getEnv("COURIER_FROM", "lattice@appleby.cloud")
	// WebURL is the Lattice console that alert email links to (https).
	WebURL = getEnv("LATTICE_WEB_URL", "https://lattice.appleby.cloud")

	// Monitor telemetry — all optional. Without MONITOR_INGEST_URL no event
	// leaves the process and nothing else changes. Monitor runs as a Lattice
	// stack, so it can never be a boot requirement here: with MONITOR_SPOOL_DIR
	// set, events wait on disk until it answers.
	MonitorIngestURL = getEnv("MONITOR_INGEST_URL", "")
	MonitorAPIKey    = getEnv("MONITOR_API_KEY", "")
	MonitorZone      = getEnv("MONITOR_ZONE", "appleby")
	MonitorEnv       = getEnv("MONITOR_ENV", "production")
	MonitorSpoolDir  = getEnv("MONITOR_SPOOL_DIR", "")
	MonitorDebug     = getEnv("MONITOR_DEBUG", "false") == "true"
	// MonitorStdout also prints every event to stdout. Off by default: the
	// logger already writes each line once, and the orchestrator's disk has
	// filled from an unrotated container log before.
	MonitorStdout = getEnv("MONITOR_STDOUT", "false") == "true"
)

// weakJWTKeys is a blocklist of known-insecure default signing keys that must
// not be used in production.
var weakJWTKeys = map[string]bool{
	"change-me-to-a-random-secret":             true,
	"dev-jwt-signing-key-change-in-production": true,
	"changeme": true,
	"secret":   true,
}

// ValidateSecurityDefaults checks that critical security configuration is not
// left at insecure defaults. Panics in production, warns in development.
func ValidateSecurityDefaults() {
	isProd := Environment == "production"

	// JWT signing key strength
	if len(JWTSigningKey) < 32 {
		msg := fmt.Sprintf("JWT_SIGNING_KEY is too short (%d chars, minimum 32). Generate one with: openssl rand -hex 32", len(JWTSigningKey))
		if isProd {
			panic(msg)
		}
		logger.WarnCtx(context.Background(), "config", "insecure configuration", logger.F{"detail": msg})
	}
	if weakJWTKeys[JWTSigningKey] {
		msg := "JWT_SIGNING_KEY is a known default value. Generate a secure key with: openssl rand -hex 32"
		if isProd {
			panic(msg)
		}
		logger.WarnCtx(context.Background(), "config", "insecure configuration", logger.F{"detail": msg})
	}

	// Bootstrap admin password
	if LatticeAdminPassword != "" && len(LatticeAdminPassword) < 8 {
		msg := "LATTICE_ADMIN_PASSWORD is too short (minimum 8 characters)"
		if isProd {
			panic(msg)
		}
		logger.WarnCtx(context.Background(), "config", "insecure configuration", logger.F{"detail": msg})
	}
	if LatticeAdminPassword == "changeme" || LatticeAdminPassword == "password" {
		msg := "LATTICE_ADMIN_PASSWORD is a known weak default. Set a strong password."
		if isProd {
			panic(msg)
		}
		logger.WarnCtx(context.Background(), "config", "insecure configuration", logger.F{"detail": msg})
	}

	// Encryption key format (if provided)
	if EncryptionKey != "" && len(EncryptionKey) != 64 {
		logger.WarnCtx(context.Background(), "config", "ENCRYPTION_KEY should be exactly 64 hex characters (32 bytes)", logger.F{"length": len(EncryptionKey)})
	}
}

func getEnv(key string, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func getEnvOrPanic(key string) string {
	value, ok := os.LookupEnv(key)
	if !ok {
		panic(fmt.Sprintf("missing required environment variable: '%v'", key))
	}
	return value
}

// getEnvNonEmpty is getEnv where an empty value also means unset: compose
// passes "${X:-}" through as "".
func getEnvNonEmpty(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
