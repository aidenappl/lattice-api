package query

import (
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/structs"
)

// Server metrics, snoozes and worker update reports (APL-925). Tables from
// db/migrations/031_server_metrics.sql.

// metricAgg is one value column and how a rollup combines it.
type metricAgg struct{ col, agg string }

const (
	aggAvg = "avg" // weighted by samples
	aggMax = "max"
	aggMin = "min"
)

var hostMetricCols = []metricAgg{
	{"cpu_run_pct", aggAvg}, {"cpu_hypervisor_pct", aggAvg}, {"cpu_parent_pct", aggAvg}, {"cpu_wait_ns", aggAvg},
	{"mem_total_mb", aggMax}, {"mem_available_mb", aggAvg}, {"mem_committed_mb", aggAvg},
	{"disk_read_iops", aggAvg}, {"disk_write_iops", aggAvg}, {"disk_read_bps", aggAvg}, {"disk_write_bps", aggAvg},
	{"disk_latency_ms", aggAvg}, {"disk_latency_max_ms", aggMax},
	{"net_rx_bps", aggAvg}, {"net_tx_bps", aggAvg}, {"agent_cpu_pct", aggAvg}, {"agent_rss_mb", aggAvg},
}

var vmMetricCols = []metricAgg{
	{"name", aggMax}, {"cpu_guest_pct", aggAvg}, {"mem_assigned_mb", aggAvg}, {"mem_demand_mb", aggAvg},
	{"mem_pressure", aggAvg}, {"disk_read_bps", aggAvg}, {"disk_write_bps", aggAvg}, {"net_rx_bps", aggAvg}, {"net_tx_bps", aggAvg},
}

var volumeMetricCols = []metricAgg{{"total_bytes", aggMax}, {"free_bytes", aggMin}}

// metricTable is one metrics table: its key columns besides resolution and
// bucket, and its value columns.
type metricTable struct {
	name string
	keys []string
	cols []metricAgg
}

var (
	hostMetricTable   = metricTable{"server_metrics", []string{"server_id"}, hostMetricCols}
	vmMetricTable     = metricTable{"server_vm_metrics", []string{"server_id", "hv_id"}, vmMetricCols}
	volumeMetricTable = metricTable{"server_volume_metrics", []string{"server_id", "path"}, volumeMetricCols}

	// MetricTables is every metrics table, for rollup and retention.
	MetricTables = []metricTable{hostMetricTable, vmMetricTable, volumeMetricTable}
)

// TableName is the table's name (retention).
func (t metricTable) TableName() string { return t.name }

func colNames(cols []metricAgg) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.col
	}
	return out
}

func upsertSuffix(cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = c + " = VALUES(" + c + ")"
	}
	return "ON DUPLICATE KEY UPDATE " + strings.Join(parts, ", ")
}

// InsertMinute writes one server's completed minute (host, VMs, volumes).
func InsertMinute(engine db.Queryable, serverID int, h structs.ServerMetricRow, vms []structs.ServerVMMetricRow, vols []structs.ServerVolumeMetricRow) error {
	res, bucket := structs.METRIC_RES_1M, h.Bucket.UTC()
	hostCols := append([]string{"server_id", "resolution", "bucket", "samples"}, colNames(hostMetricCols)...)
	if _, err := serverExec(engine, sq.Insert("server_metrics").Columns(hostCols...).
		Values(serverID, res, bucket, h.Samples, h.CPURunPct, h.CPUHypervisorPct, h.CPUParentPct, h.CPUWaitNs,
			h.MemTotalMB, h.MemAvailableMB, h.MemCommittedMB, h.DiskReadIOPS, h.DiskWriteIOPS, h.DiskReadBps, h.DiskWriteBps,
			h.DiskLatencyMs, h.DiskLatencyMaxMs, h.NetRxBps, h.NetTxBps, h.AgentCPUPct, h.AgentRSSMB).
		Suffix(upsertSuffix(append([]string{"samples"}, colNames(hostMetricCols)...)))); err != nil {
		return fmt.Errorf("insert server_metrics: %w", err)
	}
	if len(vms) > 0 {
		vmCols := append([]string{"server_id", "hv_id", "resolution", "bucket", "samples"}, colNames(vmMetricCols)...)
		q := sq.Insert("server_vm_metrics").Columns(vmCols...)
		for _, v := range vms {
			q = q.Values(serverID, v.HVID, res, bucket, v.Samples, v.Name, v.CPUGuestPct, v.MemAssignedMB, v.MemDemandMB,
				v.MemPressure, v.DiskReadBps, v.DiskWriteBps, v.NetRxBps, v.NetTxBps)
		}
		if _, err := serverExec(engine, q.Suffix(upsertSuffix(append([]string{"samples"}, colNames(vmMetricCols)...)))); err != nil {
			return fmt.Errorf("insert server_vm_metrics: %w", err)
		}
	}
	if len(vols) > 0 {
		q := sq.Insert("server_volume_metrics").Columns("server_id", "path", "resolution", "bucket", "samples", "total_bytes", "free_bytes")
		for _, v := range vols {
			q = q.Values(serverID, v.Path, res, bucket, 1, v.TotalBytes, v.FreeBytes)
		}
		if _, err := serverExec(engine, q.Suffix(upsertSuffix([]string{"samples", "total_bytes", "free_bytes"}))); err != nil {
			return fmt.Errorf("insert server_volume_metrics: %w", err)
		}
	}
	return nil
}

// RollupBucketExpr is the SQL that maps a row's bucket onto the destination
// resolution's bucket.
func RollupBucketExpr(dst string) (string, error) {
	switch dst {
	case structs.METRIC_RES_5M:
		return "DATE_SUB(bucket, INTERVAL MINUTE(bucket) % 5 MINUTE)", nil
	case structs.METRIC_RES_1H:
		return "CAST(DATE_FORMAT(bucket, '%Y-%m-%d %H:00:00') AS DATETIME)", nil
	}
	return "", fmt.Errorf("no rollup into %q", dst)
}

func aggExpr(c metricAgg) string {
	switch c.agg {
	case aggMax:
		return "MAX(" + c.col + ")"
	case aggMin:
		return "MIN(" + c.col + ")"
	}
	return "SUM(" + c.col + " * samples) / NULLIF(SUM(samples), 0)"
}

// RollupSQL builds the INSERT … SELECT that folds src rows in [from, to) into
// dst rows. Re-running it over the same window rewrites the same rows.
func RollupSQL(t metricTable, src, dst string) (string, error) {
	bucket, err := RollupBucketExpr(dst)
	if err != nil {
		return "", err
	}
	vals := colNames(t.cols)
	selects := make([]string, len(t.cols))
	for i, c := range t.cols {
		selects[i] = aggExpr(c)
	}
	keys := strings.Join(t.keys, ", ")
	return fmt.Sprintf("INSERT INTO %s (%s, resolution, bucket, samples, %s) "+
		"SELECT %s, '%s', %s, SUM(samples), %s FROM %s "+
		"WHERE resolution = '%s' AND bucket >= ? AND bucket < ? "+
		"GROUP BY %s, %s %s",
		t.name, keys, strings.Join(vals, ", "),
		keys, dst, bucket, strings.Join(selects, ", "), t.name,
		src, keys, bucket, upsertSuffix(append([]string{"samples"}, vals...))), nil
}

// Rollup folds src into dst for every metrics table over [from, to).
func Rollup(engine db.Queryable, src, dst string, from, to time.Time) error {
	for _, t := range MetricTables {
		q, err := RollupSQL(t, src, dst)
		if err != nil {
			return err
		}
		if _, err := engine.Exec(q, from.UTC(), to.UTC()); err != nil {
			return fmt.Errorf("rollup %s %s→%s: %w", t.name, src, dst, err)
		}
	}
	return nil
}

// ListServerMetrics returns one resolution's host rows since `since`, oldest
// first.
func ListServerMetrics(engine db.Queryable, serverID int, res string, since time.Time) ([]structs.ServerMetricRow, error) {
	cols := append([]string{"bucket", "samples"}, colNames(hostMetricCols)...)
	qStr, args, err := sq.Select(cols...).From("server_metrics").
		Where(sq.Eq{"server_id": serverID, "resolution": res}).Where(sq.GtOrEq{"bucket": since.UTC()}).
		OrderBy("bucket ASC").Limit(5000).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list server metrics: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerMetricRow{}
	for rows.Next() {
		var r structs.ServerMetricRow
		// Value columns are nullable: scan into pointers, NULL reads as 0.
		var memTotal *int64
		nulls := make([]*float64, len(hostMetricCols))
		dest := []any{&r.Bucket, &r.Samples}
		for i := range hostMetricCols {
			if hostMetricCols[i].col == "mem_total_mb" {
				dest = append(dest, &memTotal)
			} else {
				dest = append(dest, &nulls[i])
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		get := func(i int) float64 {
			if nulls[i] == nil {
				return 0
			}
			return *nulls[i]
		}
		r.CPURunPct, r.CPUHypervisorPct, r.CPUParentPct, r.CPUWaitNs = get(0), get(1), get(2), get(3)
		if memTotal != nil {
			r.MemTotalMB = *memTotal
		}
		r.MemAvailableMB, r.MemCommittedMB = get(5), get(6)
		r.DiskReadIOPS, r.DiskWriteIOPS, r.DiskReadBps, r.DiskWriteBps = get(7), get(8), get(9), get(10)
		r.DiskLatencyMs, r.DiskLatencyMaxMs = get(11), get(12)
		r.NetRxBps, r.NetTxBps, r.AgentCPUPct, r.AgentRSSMB = get(13), get(14), get(15), get(16)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListServerVMMetrics returns one VM's rows (all VMs when hvID is "").
func ListServerVMMetrics(engine db.Queryable, serverID int, hvID, res string, since time.Time) ([]structs.ServerVMMetricRow, error) {
	q := sq.Select("hv_id", "bucket", "samples", "name", "cpu_guest_pct", "mem_assigned_mb", "mem_demand_mb", "mem_pressure",
		"disk_read_bps", "disk_write_bps", "net_rx_bps", "net_tx_bps").From("server_vm_metrics").
		Where(sq.Eq{"server_id": serverID, "resolution": res}).Where(sq.GtOrEq{"bucket": since.UTC()})
	if hvID != "" {
		q = q.Where(sq.Eq{"hv_id": hvID})
	}
	qStr, args, err := q.OrderBy("bucket ASC", "hv_id").Limit(20000).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list vm metrics: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerVMMetricRow{}
	for rows.Next() {
		var r structs.ServerVMMetricRow
		var name *string
		n := make([]*float64, 8)
		if err := rows.Scan(&r.HVID, &r.Bucket, &r.Samples, &name, &n[0], &n[1], &n[2], &n[3], &n[4], &n[5], &n[6], &n[7]); err != nil {
			return nil, err
		}
		f := func(i int) float64 {
			if n[i] == nil {
				return 0
			}
			return *n[i]
		}
		if name != nil {
			r.Name = *name
		}
		r.CPUGuestPct, r.MemAssignedMB, r.MemDemandMB, r.MemPressure = f(0), f(1), f(2), f(3)
		r.DiskReadBps, r.DiskWriteBps, r.NetRxBps, r.NetTxBps = f(4), f(5), f(6), f(7)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListServerVolumeMetrics returns every volume's rows at one resolution.
func ListServerVolumeMetrics(engine db.Queryable, serverID int, res string, since time.Time) ([]structs.ServerVolumeMetricRow, error) {
	qStr, args, err := sq.Select("path", "bucket", "total_bytes", "free_bytes").From("server_volume_metrics").
		Where(sq.Eq{"server_id": serverID, "resolution": res}).Where(sq.GtOrEq{"bucket": since.UTC()}).
		OrderBy("path", "bucket ASC").Limit(50000).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list volume metrics: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerVolumeMetricRow{}
	for rows.Next() {
		var r structs.ServerVolumeMetricRow
		if err := rows.Scan(&r.Path, &r.Bucket, &r.TotalBytes, &r.FreeBytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- Snoozes ----

func UpsertAlertSnooze(engine db.Queryable, s structs.ServerAlertSnooze) error {
	_, err := serverExec(engine, sq.Insert("server_alert_snoozes").
		Columns("server_id", "worker_id", "event", "until", "reason", "created_by").
		Values(s.ServerID, s.WorkerID, s.Event, s.Until.UTC(), s.Reason, s.CreatedBy).
		Suffix("ON DUPLICATE KEY UPDATE until = VALUES(until), reason = VALUES(reason), created_by = VALUES(created_by)"))
	return err
}

// ListActiveAlertSnoozes returns snoozes still in force, optionally for one
// server (serverID 0 = all).
func ListActiveAlertSnoozes(engine db.Queryable, serverID int, now time.Time) ([]structs.ServerAlertSnooze, error) {
	q := sq.Select("id", "server_id", "worker_id", "event", "until", "reason", "created_by", "created_at").
		From("server_alert_snoozes").Where(sq.Gt{"until": now.UTC()})
	if serverID > 0 {
		q = q.Where(sq.Eq{"server_id": serverID})
	}
	qStr, args, err := q.OrderBy("until").ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list snoozes: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerAlertSnooze{}
	for rows.Next() {
		var s structs.ServerAlertSnooze
		if err := rows.Scan(&s.ID, &s.ServerID, &s.WorkerID, &s.Event, &s.Until, &s.Reason, &s.CreatedBy, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// DeleteAlertSnooze removes a server's snooze by id; false when none matched.
func DeleteAlertSnooze(engine db.Queryable, serverID, id int) (bool, error) {
	n, err := serverExec(engine, sq.Delete("server_alert_snoozes").Where(sq.Eq{"id": id, "server_id": serverID}))
	return n > 0, err
}

// SetServerMaintenance sets (or clears, with nil) maintenance_until.
func SetServerMaintenance(engine db.Queryable, serverID int, until *time.Time) error {
	var v any
	if until != nil {
		v = until.UTC()
	}
	_, err := serverExec(engine, sq.Update("servers").Where(sq.Eq{"id": serverID, "active": true}).Set("maintenance_until", v))
	return err
}

// ---- Worker updates (lattice-runner worker_updates) ----

// ReplaceWorkerUpdates stores one apt report: the pending set replaces the
// worker's previous pending rows. first_seen_at is kept for a package that
// stays pending, so "overdue" counts from when it first appeared.
func ReplaceWorkerUpdates(engine db.Queryable, workerID int, source string, pending []structs.ServerUpdate) error {
	firstSeen, err := pendingFirstSeen(engine, "worker_id", workerID)
	if err != nil {
		return err
	}
	if _, err := serverExec(engine, sq.Delete("server_updates").
		Where(sq.Eq{"worker_id": workerID, "state": structs.UPDATE_STATE_PENDING})); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	now := time.Now().UTC()
	q := sq.Insert("server_updates").Columns("worker_id", "source", "update_id", "title", "classification",
		"severity", "reboot_required", "state", "first_seen_at")
	for _, u := range pending {
		fs, ok := firstSeen[u.UpdateID]
		if !ok {
			fs = now
		}
		q = q.Values(workerID, source, u.UpdateID, u.Title, u.Classification, u.Severity, u.RebootRequired, structs.UPDATE_STATE_PENDING, fs)
	}
	_, err = serverExec(engine, q)
	return err
}

func UpsertWorkerUpdateStatus(engine db.Queryable, workerID int, st structs.ServerUpdateStatus) error {
	_, err := serverExec(engine, sq.Insert("server_update_status").Columns("worker_id", "checked_at", "check_ok",
		"check_error", "reboot_pending", "reboot_pending_since", "last_upgrade_at").
		Values(workerID, st.CheckedAt, st.CheckOK, st.CheckError, st.RebootPending, st.RebootPendingSince, st.LastUpgradeAt).
		Suffix("ON DUPLICATE KEY UPDATE checked_at = VALUES(checked_at), check_ok = VALUES(check_ok), "+
			"check_error = VALUES(check_error), reboot_pending = VALUES(reboot_pending), "+
			"reboot_pending_since = VALUES(reboot_pending_since), last_upgrade_at = VALUES(last_upgrade_at)"))
	return err
}

// WorkerUpdateSummary is what the worker alerts need about one worker.
type WorkerUpdateSummary struct {
	WorkerID              int
	WorkerName            string
	RebootPending         bool
	RebootPendingSince    *time.Time
	OldestSecurityPending *time.Time
	SecurityPending       int
}

// ListWorkerUpdateSummaries returns every active worker that has reported
// updates.
func ListWorkerUpdateSummaries(engine db.Queryable) ([]WorkerUpdateSummary, error) {
	rows, err := engine.Query(`SELECT s.worker_id, w.name, s.reboot_pending, s.reboot_pending_since,
		(SELECT MIN(u.first_seen_at) FROM server_updates u WHERE u.worker_id = s.worker_id AND u.state = 'pending' AND u.classification = 'security'),
		(SELECT COUNT(*) FROM server_updates u WHERE u.worker_id = s.worker_id AND u.state = 'pending' AND u.classification = 'security')
		FROM server_update_status s JOIN workers w ON w.id = s.worker_id
		WHERE s.worker_id IS NOT NULL AND w.active = 1`)
	if err != nil {
		return nil, fmt.Errorf("failed to list worker update summaries: %w", err)
	}
	defer rows.Close()
	out := []WorkerUpdateSummary{}
	for rows.Next() {
		var s WorkerUpdateSummary
		if err := rows.Scan(&s.WorkerID, &s.WorkerName, &s.RebootPending, &s.RebootPendingSince, &s.OldestSecurityPending, &s.SecurityPending); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListWorkerAlertSnoozes returns active worker snoozes keyed "<worker_id>/<event>".
func ListWorkerAlertSnoozes(engine db.Queryable, now time.Time) (map[string]bool, error) {
	qStr, args, err := sq.Select("worker_id", "event").From("server_alert_snoozes").
		Where(sq.NotEq{"worker_id": nil}).Where(sq.Gt{"until": now.UTC()}).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list worker snoozes: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id int
		var ev string
		if err := rows.Scan(&id, &ev); err != nil {
			return nil, err
		}
		out[fmt.Sprintf("%d/%s", id, ev)] = true
	}
	return out, rows.Err()
}

// pendingFirstSeen maps each pending update of one server or worker (owner
// is "server_id" or "worker_id") to when it was first seen, so a report that
// replaces the pending set keeps the age of updates still outstanding.
func pendingFirstSeen(engine db.Queryable, owner string, id int) (map[string]time.Time, error) {
	qStr, args, err := sq.Select("update_id", "first_seen_at").From("server_updates").
		Where(sq.Eq{owner: id, "state": structs.UPDATE_STATE_PENDING}).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read pending updates: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var u string
		var t time.Time
		if err := rows.Scan(&u, &t); err != nil {
			return nil, err
		}
		out[u] = t
	}
	return out, rows.Err()
}

// FleetUpdateRow is one server or worker on the fleet Updates page.
type FleetUpdateRow struct {
	Kind               string     `json:"kind"` // server | worker
	ID                 int        `json:"id"`
	Name               string     `json:"name"`
	CheckedAt          *time.Time `json:"checked_at"`
	CheckOK            bool       `json:"check_ok"`
	CheckError         *string    `json:"check_error"`
	RebootPending      bool       `json:"reboot_pending"`
	RebootPendingSince *time.Time `json:"reboot_pending_since"`
	LastUpgradeAt      *time.Time `json:"last_upgrade_at"`
	Pending            int        `json:"pending"`
	SecurityPending    int        `json:"security_pending"`
	CriticalPending    int        `json:"critical_pending"`
	RebootRequired     int        `json:"reboot_required"`
}

// ListFleetUpdates returns every active server and worker that has reported
// an update check, servers first. Names are converted to one collation:
// workers predates servers and its collation may differ, which UNION refuses.
func ListFleetUpdates(engine db.Queryable) ([]FleetUpdateRow, error) {
	const counts = `COUNT(u.id),
		COALESCE(SUM(LOWER(u.classification) LIKE '%security%'), 0),
		COALESCE(SUM(LOWER(u.classification) LIKE '%critical%' OR LOWER(u.severity) = 'critical'), 0),
		COALESCE(SUM(u.reboot_required), 0)`
	q := fmt.Sprintf(`SELECT 'server', s.id, CONVERT(s.name USING utf8mb4) COLLATE utf8mb4_unicode_ci, st.checked_at, st.check_ok, st.check_error, st.reboot_pending,
			st.reboot_pending_since, st.last_upgrade_at, %[1]s
		FROM server_update_status st JOIN servers s ON s.id = st.server_id AND s.active = 1
		LEFT JOIN server_updates u ON u.server_id = s.id AND u.state = 'pending'
		GROUP BY s.id, s.name, st.id
		UNION ALL
		SELECT 'worker', w.id, CONVERT(w.name USING utf8mb4) COLLATE utf8mb4_unicode_ci, st.checked_at, st.check_ok, st.check_error, st.reboot_pending,
			st.reboot_pending_since, st.last_upgrade_at, %[1]s
		FROM server_update_status st JOIN workers w ON w.id = st.worker_id AND w.active = 1
		LEFT JOIN server_updates u ON u.worker_id = w.id AND u.state = 'pending'
		GROUP BY w.id, w.name, st.id
		ORDER BY 1 DESC, 3`, counts)
	rows, err := engine.Query(q)
	if err != nil {
		return nil, fmt.Errorf("failed to list fleet updates: %w", err)
	}
	defer rows.Close()
	out := []FleetUpdateRow{}
	for rows.Next() {
		var r FleetUpdateRow
		if err := rows.Scan(&r.Kind, &r.ID, &r.Name, &r.CheckedAt, &r.CheckOK, &r.CheckError, &r.RebootPending,
			&r.RebootPendingSince, &r.LastUpgradeAt, &r.Pending, &r.SecurityPending, &r.CriticalPending, &r.RebootRequired); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
