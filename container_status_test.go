package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"testing"

	"github.com/aidenappl/lattice-api/logger"
)

// A name whose last part is six lowercase letters or digits looks like a legacy
// deploy suffix. The exact name must win, or "courier-worker" resolves as
// "courier" and every report about it misses (APL-1197, Monitor b023f768).
func TestLookupReportedTriesTheExactNameFirst(t *testing.T) {
	c, f := newFakeCache("courier-worker", "hillview-auth-api", "courier")

	tests := []struct {
		name     string
		reported string
		want     string // "" = sql.ErrNoRows
	}{
		{"real name that looks suffixed", "courier-worker", "courier-worker"},
		{"legacy deploy suffix", "hillview-auth-api-x7k2m9", "hillview-auth-api"},
		{"plain name", "hillview-auth-api", "hillview-auth-api"},
		{"unmanaged, suffix-shaped", "ghost-runner", ""},
		{"unmanaged, plain", "ghost", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.LookupReported(tt.reported)
			if tt.want == "" {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("LookupReported(%q) = %v, %v; want sql.ErrNoRows", tt.reported, got, err)
				}
				return
			}
			if err != nil || got.Name != tt.want {
				t.Fatalf("LookupReported(%q) = %v, %v; want %q", tt.reported, got, err, tt.want)
			}
		})
	}
	if n := f.calls["courier"]; n != 0 {
		t.Errorf("courier-worker fell through to the stripped name %d times", n)
	}
}

// A successful action on a container with no active row (deleted in the
// dashboard, or never managed by Lattice) is not an error: there is nothing
// to update. It used to log container.log.error "could not find container"
// for every such report.
func TestContainerStatusForMissingRowIsNotAnError(t *testing.T) {
	var got []slog.Record
	prev := slog.Default().Handler()
	logger.SetHandler(recordingHandler{&got})
	t.Cleanup(func() { logger.SetHandler(prev) })

	prevCache := containerNameCache
	cache, f := newFakeCache("some-other-app")
	containerNameCache = cache
	t.Cleanup(func() { containerNameCache = prevCache })

	for _, action := range []string{"remove", "stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			got = got[:0]
			enriched := handleContainerStatus(context.Background(), 7, map[string]any{
				"container_name": "ghost-worker",
				"action":         action,
				"status":         "success",
			})

			if _, ok := enriched["container_id"]; ok {
				t.Errorf("enriched carries a container_id for a missing row: %v", enriched)
			}
			if enriched["container_name"] != "ghost-worker" || enriched["action"] != action || enriched["status"] != "success" {
				t.Errorf("enriched = %v; want the raw report", enriched)
			}
			for _, r := range got {
				if r.Level >= slog.LevelWarn {
					t.Errorf("logged %s %q for a missing row", r.Level, r.Message)
				}
			}
			if len(got) != 1 || got[0].Level != slog.LevelDebug {
				t.Errorf("want one debug record, got %d: %v", len(got), got)
			}
		})
	}
	if f.calls["ghost-worker"] == 0 || f.calls["ghost"] == 0 {
		t.Errorf("lookups = %v; want the exact name, then the stripped one", f.calls)
	}
}
