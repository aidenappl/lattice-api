package retention

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"time"

	monitor "github.com/aidenappl/go-monitor"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/partitions"
)

const batchSize = 10000

// validIdentifier ensures table/column names are safe SQL identifiers.
var validIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Start launches a background goroutine that periodically purges old logs and metrics.
// Runs every hour.
func Start(db *sql.DB) {
	go func() {
		// Run initial cleanup after 1 minute (let the app fully start)
		time.Sleep(1 * time.Minute)
		safeRun(db)

		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			safeRun(db)
		}
	}()
}

// safeRun is one purge pass that cannot end the loop: a panic costs that pass,
// and the next hour tries again.
func safeRun(db *sql.DB) {
	defer logger.Recover("retention")
	run(monitor.WithJobID(context.Background(), monitor.NewJobID()), db)
}

func run(ctx context.Context, db *sql.DB) {
	logger.InfoCtx(ctx, "retention", "starting cleanup")

	// Container logs and metrics: keep 7 days. Partitioned by day (APL-120),
	// so expired days are dropped as whole files and disk is actually freed;
	// a table not partitioned yet falls back to the batched DELETE.
	for _, t := range partitions.Tables {
		dropOrPurge(ctx, db, t, time.Now())
	}

	// Lifecycle logs: keep 14 days
	purge(ctx, db, "lifecycle_logs", "recorded_at", "14 DAY")

	// Worker metrics: keep 30 days
	purge(ctx, db, "worker_metrics", "recorded_at", "30 DAY")

	// Server metrics (APL-925): 1m kept 30 days, 5m 180 days, 1h 2 years,
	// in each of the host, VM and volume tables.
	for _, table := range []string{"server_metrics", "server_vm_metrics", "server_volume_metrics"} {
		purgeWhere(ctx, db, table, "bucket", "30 DAY", "resolution = '1m'")
		purgeWhere(ctx, db, table, "bucket", "180 DAY", "resolution = '5m'")
		purgeWhere(ctx, db, table, "bucket", "730 DAY", "resolution = '1h'")
	}
	// Expired alert snoozes: keep 30 days for the record.
	purge(ctx, db, "server_alert_snoozes", "until", "30 DAY")

	// Deployment logs: keep 90 days
	purge(ctx, db, "deployment_logs", "recorded_at", "90 DAY")

	// Audit log: keep 180 days
	purge(ctx, db, "audit_log", "inserted_at", "180 DAY")

	// Database instance lifecycle events: keep 180 days. This table had no
	// retention at all and grows with every status change, health observation,
	// reconcile and credential reveal.
	purge(ctx, db, "database_instance_events", "recorded_at", "180 DAY")

	// Automation runs: keep 90 days, matching deployment logs. A "* * * * *"
	// schedule writes 1,440 rows a day, and every skipped firing is a row too.
	purge(ctx, db, "automation_runs", "inserted_at", "90 DAY")

	// Retired snapshot rows: keep 90 days, and only rows already soft-deleted.
	//
	// The active = 0 condition is load-bearing. A live snapshot row is the only
	// record of where its remote file lives, so purging by age alone would
	// silently orphan objects on S3/Drive/Samba with nothing left to find them
	// by — the same leak the remote-delete path exists to prevent.
	purgeWhere(ctx, db, "database_snapshots", "inserted_at", "90 DAY", "active = 0")

	logger.InfoCtx(ctx, "retention", "cleanup complete")
}

// dropOrPurge runs partition maintenance on a partitioned table, or the
// batched DELETE (with the same keep window) on one that isn't partitioned yet.
func dropOrPurge(ctx context.Context, db *sql.DB, t partitions.Table, now time.Time) {
	names, err := partitions.Partitions(db, t.Name)
	if err != nil {
		logger.ErrorCtx(ctx, "retention", "could not read partitions", logger.F{"table": t.Name, "error": err})
		return
	}
	if len(names) == 0 {
		purge(ctx, db, t.Name, t.Column, fmt.Sprintf("%d DAY", t.KeepDays))
		return
	}
	if err := partitions.Maintain(ctx, db, t, now); err != nil {
		logger.ErrorCtx(ctx, "retention", "partition maintenance failed", logger.F{"table": t.Name, "error": err})
	}
}

// purge deletes rows older than the retention interval in batches to avoid
// holding long table locks. Loops until fewer than batchSize rows are deleted.
// All arguments must be safe SQL identifiers or interval literals — they are
// validated before use but should only ever be hardcoded constants.
func purge(ctx context.Context, db *sql.DB, table, column, interval string) {
	purgeWhere(ctx, db, table, column, interval, "")
}

// purgeWhere is purge with an additional hardcoded predicate, for tables where
// age alone is not a safe criterion. Like the other arguments, `extra` must be a
// compile-time constant — it is interpolated, not parameterised.
func purgeWhere(ctx context.Context, db *sql.DB, table, column, interval, extra string) {
	if !validIdentifier.MatchString(table) || !validIdentifier.MatchString(column) {
		logger.ErrorCtx(ctx, "retention", "invalid table/column name", logger.F{"table": table, "column": column})
		return
	}
	condition := ""
	if extra != "" {
		condition = " AND " + extra
	}
	query := fmt.Sprintf("DELETE FROM %s WHERE %s < NOW() - INTERVAL %s%s LIMIT %d", table, column, interval, condition, batchSize)
	var totalDeleted int64

	for {
		result, err := db.Exec(query)
		if err != nil {
			logger.ErrorCtx(ctx, "retention", "cleanup error", logger.F{"table": table, "rows": totalDeleted, "error": err})
			return
		}
		affected, _ := result.RowsAffected()
		totalDeleted += affected
		if affected < batchSize {
			break
		}
		// Brief pause between batches to avoid lock contention
		time.Sleep(100 * time.Millisecond)
	}

	if totalDeleted > 0 {
		logger.InfoCtx(ctx, "retention", "deleted old rows", logger.F{"table": table, "rows": totalDeleted})
	}
}
