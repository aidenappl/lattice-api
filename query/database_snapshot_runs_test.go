package query

import (
	"strings"
	"testing"
	"time"
)

// The sweeper must judge a run by when the scheduler acted on it, never by its
// nominal slot: a freshly-claimed run for an hours-old slot is not stuck.
func TestStuckSnapshotRunsQueryNeverUsesScheduledAt(t *testing.T) {
	cutoff := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	sql, args, err := stuckSnapshotRunsQuery(cutoff).ToSql()
	if err != nil {
		t.Fatal(err)
	}
	where := sql[strings.Index(sql, "WHERE"):]

	if strings.Contains(where, "scheduled_at") {
		t.Fatalf("WHERE judges by scheduled_at: %s", where)
	}
	for _, want := range []string{
		"COALESCE(database_snapshot_runs.dispatched_at, database_snapshot_runs.inserted_at) < ?",
		"database_snapshot_runs.inserted_at < ?",
	} {
		if !strings.Contains(where, want) {
			t.Fatalf("WHERE missing %q: %s", want, where)
		}
	}

	// running is paired with the dispatch time, claimed with the claim time.
	running := strings.Index(where, "status = ?")
	coalesce := strings.Index(where, "COALESCE")
	if running < 0 || coalesce < running {
		t.Fatalf("running/dispatched_at pairing broken: %s", where)
	}
	if len(args) != 4 || args[0] != "running" || args[1] != cutoff || args[2] != "claimed" || args[3] != cutoff {
		t.Fatalf("args = %v", args)
	}
}
