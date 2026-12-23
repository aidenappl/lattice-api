package routers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/logger"
)

// Latest lattice-host release (APL-1024). GitHub redirects
// /releases/latest to /releases/tag/<tag>; a HEAD that does not follow the
// redirect reads the tag from Location. No GitHub API call (its 60/h
// unauthenticated limit is shared by the whole NAT), like install/host.ps1.

// LatticeHostLatestURL is the release page that redirects to the newest tag.
const LatticeHostLatestURL = "https://github.com/aidenappl/lattice-host/releases/latest"

// Cache lifetimes: a resolved tag for an hour, a failure for five minutes
// (so an outage is neither hammered nor remembered for long).
const (
	ReleaseCacheTTL    = time.Hour
	ReleaseFailureTTL  = 5 * time.Minute
	releaseHeadTimeout = 10 * time.Second
)

// AgentOutdatedAfter: an agent behind the latest release this long emits
// server.agent.outdated (P3).
const AgentOutdatedAfter = 7 * 24 * time.Hour

var reReleaseTag = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// ValidReleaseVersion reports whether v is a release tag (vX.Y.Z), the only
// form host_update accepts.
func ValidReleaseVersion(v string) bool { return reReleaseTag.MatchString(v) }

// ReleaseResolver resolves and caches the latest lattice-host release tag.
type ReleaseResolver struct {
	// Client must not follow redirects; nil uses one that does not.
	Client *http.Client
	URL    string // default LatticeHostLatestURL
	Now    func() time.Time

	mu         sync.Mutex
	tag        string
	err        error
	checkedAt  time.Time
	refreshing bool
}

func (r *ReleaseResolver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ReleaseResolver) fresh(now time.Time) bool {
	if r.checkedAt.IsZero() {
		return false
	}
	ttl := ReleaseCacheTTL
	if r.err != nil {
		ttl = ReleaseFailureTTL
	}
	return now.Sub(r.checkedAt) < ttl
}

// Latest returns the latest release tag, from the cache when it is fresh.
// A failed lookup is cached too (ReleaseFailureTTL) and returns its error.
func (r *ReleaseResolver) Latest(ctx context.Context) (string, error) {
	if r == nil {
		return "", errors.New("release lookup is not configured")
	}
	r.mu.Lock()
	if r.fresh(r.now()) {
		tag, err := r.tag, r.err
		r.mu.Unlock()
		return tag, err
	}
	r.mu.Unlock()
	tag, err := r.lookup(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checkedAt = r.now()
	if err != nil {
		r.err = err
		// keep the last good tag for Peek
		return "", err
	}
	r.tag, r.err = tag, nil
	return tag, nil
}

// Peek returns the cached latest tag ("" when unknown) without waiting; a
// stale or empty cache is refreshed in the background. Used by the server
// list and detail, which must not wait on GitHub.
func (r *ReleaseResolver) Peek() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.fresh(r.now()) && !r.refreshing {
		r.refreshing = true
		go func() {
			defer logger.Recover("agent-release")
			ctx, cancel := context.WithTimeout(context.Background(), releaseHeadTimeout)
			defer cancel()
			if _, err := r.Latest(ctx); err != nil {
				logger.Warn("server", "could not resolve the latest lattice-host release", logger.F{"error": err})
			}
			r.mu.Lock()
			r.refreshing = false
			r.mu.Unlock()
		}()
	}
	return r.tag
}

func (r *ReleaseResolver) lookup(ctx context.Context) (string, error) {
	u := r.URL
	if u == "" {
		u = LatticeHostLatestURL
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: releaseHeadTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "lattice-api")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return "", fmt.Errorf("%s: want a redirect to the release tag, got %s", u, resp.Status)
	}
	return TagFromLocation(resp.Header.Get("Location"))
}

// TagFromLocation reads the release tag from a /releases/tag/<tag> redirect.
func TagFromLocation(loc string) (string, error) {
	if loc == "" {
		return "", errors.New("release redirect has no Location")
	}
	pu, err := url.Parse(loc)
	if err != nil {
		return "", err
	}
	dir, tag := path.Split(strings.TrimSuffix(pu.Path, "/"))
	if !strings.HasSuffix(dir, "/releases/tag/") {
		return "", fmt.Errorf("release redirect %q is not a /releases/tag/ URL", loc)
	}
	if !ValidReleaseVersion(tag) {
		return "", fmt.Errorf("latest release tag %q is not vX.Y.Z", tag)
	}
	return tag, nil
}

// parseVersion reads X.Y.Z from "vX.Y.Z" or "X.Y.Z" (ok false otherwise,
// e.g. "dev").
func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// CompareVersions orders two versions: -1, 0 or 1, and ok false when either
// is not X.Y.Z.
func CompareVersions(a, b string) (int, bool) {
	va, ok1 := parseVersion(a)
	vb, ok2 := parseVersion(b)
	if !ok1 || !ok2 {
		return 0, false
	}
	for i := range va {
		if va[i] != vb[i] {
			if va[i] < vb[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// AgentOutdated reports whether agent is behind latest. Unknown versions
// (a dev build, nothing reported, no release resolved) are not outdated.
func AgentOutdated(agent *string, latest string) bool {
	if agent == nil || latest == "" {
		return false
	}
	c, ok := CompareVersions(*agent, latest)
	return ok && c < 0
}

// NextOutdatedSince is servers.agent_outdated_since after an evaluation:
// set when the agent first falls behind, kept while it stays behind,
// cleared once it is current. latest "" (unresolved) keeps it as it is.
// changed says whether it must be written.
func NextOutdatedSince(agent *string, latest string, since *time.Time, now time.Time) (*time.Time, bool) {
	if latest == "" {
		return since, false
	}
	if !AgentOutdated(agent, latest) {
		return nil, since != nil
	}
	if since != nil {
		return since, false
	}
	t := now.UTC().Truncate(time.Second)
	return &t, true
}
