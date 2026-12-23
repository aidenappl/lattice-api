package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/rs/cors"
)

// Every method a route registers in main.go must be in corsAllowedMethods, or
// browsers block it at the preflight and lattice-web reports a bare network
// error (PATCH /admin/servers/{id}, APL-930).
func TestCORSAllowsEveryRouteMethod(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`http\.Method([A-Z][a-z]+)`).FindAllStringSubmatch(string(src), -1) {
		seen[strings.ToUpper(m[1])] = true
	}
	if !seen["PATCH"] {
		t.Fatal("expected main.go to register a PATCH route (the scan is broken)")
	}
	for m := range seen {
		if !slices.Contains(corsAllowedMethods, m) {
			t.Errorf("a route uses %s but corsAllowedMethods lacks it", m)
		}
	}
}

func TestCORSPreflightAllowsPatch(t *testing.T) {
	c := cors.New(cors.Options{AllowedOrigins: []string{"https://lattice.appleby.cloud"}, AllowCredentials: true,
		AllowedHeaders: []string{"Content-Type"}, AllowedMethods: corsAllowedMethods})
	h := c.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	r := httptest.NewRequest(http.MethodOptions, "/admin/servers/1", nil)
	r.Header.Set("Origin", "https://lattice.appleby.cloud")
	r.Header.Set("Access-Control-Request-Method", "PATCH")
	r.Header.Set("Access-Control-Request-Headers", "content-type")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://lattice.appleby.cloud" {
		t.Fatalf("PATCH preflight Access-Control-Allow-Origin = %q", got)
	}
}
