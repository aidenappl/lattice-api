package routers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeGitHub answers /releases/latest with a redirect to tag (or status
// code) and counts requests.
type fakeGitHub struct {
	mu     sync.Mutex
	tag    string
	status int
	fail   error
	calls  int
	method string
}

func (g *fakeGitHub) client() *http.Client {
	return &http.Client{
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.calls++
			g.method = r.Method
			if g.fail != nil {
				return nil, g.fail
			}
			st := g.status
			if st == 0 {
				st = http.StatusFound
			}
			h := http.Header{}
			if st/100 == 3 {
				h.Set("Location", "https://github.com/aidenappl/lattice-host/releases/tag/"+g.tag)
			}
			return &http.Response{StatusCode: st, Status: http.StatusText(st), Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}),
		// as the default client: do not follow the redirect
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (g *fakeGitHub) set(tag string, fail error) {
	g.mu.Lock()
	g.tag, g.fail = tag, fail
	g.mu.Unlock()
}

func (g *fakeGitHub) n() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func TestReleaseResolverCachesTheRedirectTag(t *testing.T) {
	gh := &fakeGitHub{tag: "v1.4.2"}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	r := &ReleaseResolver{Client: gh.client(), Now: func() time.Time { return now }}
	ctx := context.Background()

	tag, err := r.Latest(ctx)
	if err != nil || tag != "v1.4.2" || gh.n() != 1 || gh.method != http.MethodHead {
		t.Fatalf("first lookup: %q %v, %d calls, %s", tag, err, gh.n(), gh.method)
	}
	gh.set("v1.5.0", nil)
	now = now.Add(59 * time.Minute)
	if tag, _ := r.Latest(ctx); tag != "v1.4.2" || gh.n() != 1 {
		t.Fatalf("within the hour the cache answers: %q, %d calls", tag, gh.n())
	}
	now = now.Add(2 * time.Minute)
	if tag, _ := r.Latest(ctx); tag != "v1.5.0" || gh.n() != 2 {
		t.Fatalf("after an hour it asks again: %q, %d calls", tag, gh.n())
	}

	// A failure is cached for ReleaseFailureTTL, and Peek keeps the last
	// good tag meanwhile.
	gh.set("", errors.New("network down"))
	now = now.Add(ReleaseCacheTTL)
	if _, err := r.Latest(ctx); err == nil {
		t.Fatal("a failed lookup returns its error")
	}
	if _, err := r.Latest(ctx); err == nil || gh.n() != 3 {
		t.Fatalf("the failure is cached: %v, %d calls", err, gh.n())
	}
	r.mu.Lock()
	peek := r.tag
	r.mu.Unlock()
	if peek != "v1.5.0" {
		t.Fatalf("last good tag kept: %q", peek)
	}
	gh.set("v1.5.1", nil)
	now = now.Add(ReleaseFailureTTL)
	if tag, err := r.Latest(ctx); err != nil || tag != "v1.5.1" {
		t.Fatalf("retried after the failure TTL: %q %v", tag, err)
	}
}

func TestReleaseResolverRejectsBadAnswers(t *testing.T) {
	for _, gh := range []*fakeGitHub{
		{status: http.StatusOK},             // followed, or no release
		{status: http.StatusNotFound},       // no release yet
		{tag: "nightly"},                    // not vX.Y.Z
		{tag: "v1.2.3-rc1"},                 // pre-release
		{fail: errors.New("dial tcp: i/o")}, // network
	} {
		r := &ReleaseResolver{Client: gh.client()}
		if tag, err := r.Latest(context.Background()); err == nil {
			t.Errorf("%+v: want an error, got %q", gh, tag)
		}
	}
	if _, err := TagFromLocation("https://github.com/aidenappl/lattice-host/releases"); err == nil {
		t.Error("a Location that is not /releases/tag/ is refused")
	}
	if tag, err := TagFromLocation("/aidenappl/lattice-host/releases/tag/v2.0.10/"); err != nil || tag != "v2.0.10" {
		t.Errorf("relative Location: %q %v", tag, err)
	}
	var nilR *ReleaseResolver
	if _, err := nilR.Latest(context.Background()); err == nil || nilR.Peek() != "" {
		t.Error("a nil resolver knows nothing")
	}
}

func TestReleaseResolverPeekRefreshesInTheBackground(t *testing.T) {
	gh := &fakeGitHub{tag: "v3.1.0"}
	r := &ReleaseResolver{Client: gh.client()}
	if got := r.Peek(); got != "" {
		t.Fatalf("an empty cache peeks empty without waiting: %q", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for r.Peek() != "v3.1.0" {
		if time.Now().After(deadline) {
			t.Fatal("the background refresh never landed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if gh.n() != 1 {
		t.Fatalf("one lookup, got %d", gh.n())
	}
}

func TestCompareVersionsAndOutdated(t *testing.T) {
	cases := []struct {
		a, b string
		c    int
		ok   bool
	}{
		{"v1.2.3", "v1.2.3", 0, true},
		{"1.2.3", "v1.2.4", -1, true},
		{"v1.10.0", "v1.9.9", 1, true},
		{"v2.0.0", "v10.0.0", -1, true},
		{"dev", "v1.0.0", 0, false},
		{"v1.2", "v1.2.0", 0, false},
	}
	for _, c := range cases {
		if got, ok := CompareVersions(c.a, c.b); got != c.c || ok != c.ok {
			t.Errorf("CompareVersions(%q, %q) = %d %v, want %d %v", c.a, c.b, got, ok, c.c, c.ok)
		}
	}
	old, dev, cur := "v1.3.0", "dev", "v1.4.0"
	if !AgentOutdated(&old, "v1.4.0") || AgentOutdated(&cur, "v1.4.0") || AgentOutdated(&dev, "v1.4.0") ||
		AgentOutdated(nil, "v1.4.0") || AgentOutdated(&old, "") {
		t.Error("AgentOutdated")
	}
}

func TestNextOutdatedSince(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	earlier := now.Add(-48 * time.Hour)
	old, cur := "v1.3.0", "v1.4.0"
	if s, ch := NextOutdatedSince(&old, "v1.4.0", nil, now); !ch || s == nil || !s.Equal(now) {
		t.Errorf("first seen behind: %v %v", s, ch)
	}
	if s, ch := NextOutdatedSince(&old, "v1.4.0", &earlier, now); ch || s != &earlier {
		t.Errorf("still behind keeps the first time: %v %v", s, ch)
	}
	if s, ch := NextOutdatedSince(&cur, "v1.4.0", &earlier, now); !ch || s != nil {
		t.Errorf("current clears: %v %v", s, ch)
	}
	if s, ch := NextOutdatedSince(&old, "", &earlier, now); ch || s != &earlier {
		t.Errorf("an unresolved release changes nothing: %v %v", s, ch)
	}
	if s, ch := NextOutdatedSince(&cur, "v1.4.0", nil, now); ch || s != nil {
		t.Errorf("current and unset: %v %v", s, ch)
	}
}

func TestOutdatedAgentCondition(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	old := "v1.3.0"
	since := now.Add(-AgentOutdatedAfter - time.Hour)
	srv := structs.Server{ID: 7, Name: "sterling", AgentVersion: &old, AgentOutdatedSince: &since}
	base := func(m map[string]any) map[string]any { m["server_id"] = srv.ID; return m }

	got := OutdatedAgent(srv, "v1.4.0", now, base)
	if len(got) != 1 || got[0].Event != EvAgentOutdated || got[0].Priority != P3 || got[0].Fields["latest_version"] != "v1.4.0" ||
		got[0].Fields["outdated_days"] != 7 {
		t.Fatalf("behind 7 days and an hour: %+v", got)
	}
	recent := now.Add(-AgentOutdatedAfter + time.Hour)
	srv.AgentOutdatedSince = &recent
	if got := OutdatedAgent(srv, "v1.4.0", now, base); len(got) != 0 {
		t.Errorf("not yet 7 days: %+v", got)
	}
	srv.AgentOutdatedSince = &since
	if got := OutdatedAgent(srv, "", now, base); len(got) != 0 {
		t.Errorf("unresolved release: %+v", got)
	}
	if got := OutdatedAgent(srv, "v1.3.0", now, base); len(got) != 0 {
		t.Errorf("caught up (since not yet cleared): %+v", got)
	}

	// Once a day per server, alongside image.stale.
	conds := []Condition{got0(srv, now, base), cond(EvImageStale, P3, "", map[string]any{"server_id": 7, "image": "ubuntu-2404"})}
	out, keys := DueDaily(conds, map[string]time.Time{}, now)
	if len(out) != 2 || len(keys) != 2 || keys[0] != "7/agent:outdated" {
		t.Fatalf("first: %v %v", out, keys)
	}
	out, _ = DueDaily(conds, map[string]time.Time{"7/agent:outdated": now.Add(-time.Hour)}, now)
	if len(out) != 1 || out[0].Event != EvImageStale {
		t.Fatalf("within a day only the image goes: %+v", out)
	}
}

func got0(srv structs.Server, now time.Time, base func(map[string]any) map[string]any) Condition {
	return OutdatedAgent(srv, "v1.4.0", now, base)[0]
}
