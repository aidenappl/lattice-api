package query

import (
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/structs"
)

var containerMetricsColumns = []string{
	"container_metrics.id",
	"container_metrics.worker_id",
	"container_metrics.container_id",
	"container_metrics.container_name",
	"container_metrics.cpu_percent",
	"container_metrics.mem_usage_mb",
	"container_metrics.mem_limit_mb",
	"container_metrics.mem_percent",
	"container_metrics.recorded_at",
}

func scanContainerMetrics(row scanner) (*structs.ContainerMetrics, error) {
	var m structs.ContainerMetrics
	err := row.Scan(
		&m.ID,
		&m.WorkerID,
		&m.ContainerID,
		&m.ContainerName,
		&m.CPUPercent,
		&m.MemUsageMB,
		&m.MemLimitMB,
		&m.MemPercent,
		&m.RecordedAt,
	)
	return &m, err
}

type CreateContainerMetricsRequest struct {
	WorkerID      int
	ContainerID   *int
	ContainerName string
	CPUPercent    *float64
	MemUsageMB    *float64
	MemLimitMB    *float64
	MemPercent    *float64
}

func CreateContainerMetrics(engine db.Queryable, req CreateContainerMetricsRequest) error {
	q := sq.Insert("container_metrics").
		Columns("worker_id", "container_id", "container_name",
			"cpu_percent", "mem_usage_mb", "mem_limit_mb", "mem_percent").
		Values(req.WorkerID, req.ContainerID, req.ContainerName,
			req.CPUPercent, req.MemUsageMB, req.MemLimitMB, req.MemPercent)

	qStr, args, err := q.ToSql()
	if err != nil {
		return fmt.Errorf("failed to build sql query: %w", err)
	}

	_, err = engine.Exec(qStr, args...)
	return err
}

// CreateContainerMetricsBatch inserts multiple container metrics rows in a single statement.
func CreateContainerMetricsBatch(engine db.Queryable, reqs []CreateContainerMetricsRequest) error {
	if len(reqs) == 0 {
		return nil
	}

	q := sq.Insert("container_metrics").
		Columns("worker_id", "container_id", "container_name",
			"cpu_percent", "mem_usage_mb", "mem_limit_mb", "mem_percent")

	for _, req := range reqs {
		q = q.Values(req.WorkerID, req.ContainerID, req.ContainerName,
			req.CPUPercent, req.MemUsageMB, req.MemLimitMB, req.MemPercent)
	}

	qStr, args, err := q.ToSql()
	if err != nil {
		return fmt.Errorf("failed to build sql query: %w", err)
	}

	_, err = engine.Exec(qStr, args...)
	return err
}

type ListContainerMetricsRequest struct {
	ContainerID int
	Limit       int
	Since       *time.Time
}

func ListContainerMetrics(engine db.Queryable, req ListContainerMetricsRequest) ([]structs.ContainerMetrics, error) {
	q := sq.Select(containerMetricsColumns...).
		From("container_metrics").
		Where(sq.Eq{"container_metrics.container_id": req.ContainerID}).
		OrderBy("container_metrics.recorded_at DESC")

	if req.Since != nil {
		q = q.Where(sq.GtOrEq{"container_metrics.recorded_at": *req.Since})
	}
	if req.Limit == 0 || req.Limit > db.MAX_LIMIT {
		req.Limit = db.DEFAULT_LIMIT
	}
	q = q.Limit(uint64(req.Limit))

	qStr, args, err := q.ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build sql query: %w", err)
	}

	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to execute sql query: %w", err)
	}
	defer rows.Close()

	var metrics []structs.ContainerMetrics
	for rows.Next() {
		m, err := scanContainerMetrics(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan container metrics: %w", err)
		}
		metrics = append(metrics, *m)
	}
	return metrics, rows.Err()
}

// ListContainerMetricsByName returns a time series addressed by worker and
// container name rather than containers.id.
//
// Managed databases have no row in `containers`, so `handleContainerMetrics`
// stores their samples with `container_id NULL` keyed on the name — the rows have
// been accumulating since the subsystem shipped, with no way to read them. Every
// other reader here requires an id, which is why a database's Overview tab could
// only ever show its *configured* limits and never its actual usage.
func ListContainerMetricsByName(engine db.Queryable, workerID int, containerName string, since *time.Time, limit int) ([]structs.ContainerMetrics, error) {
	q := sq.Select(containerMetricsColumns...).
		From("container_metrics").
		Where(sq.Eq{"container_metrics.worker_id": workerID}).
		Where(sq.Eq{"container_metrics.container_name": containerName}).
		OrderBy("container_metrics.recorded_at DESC")

	if since != nil {
		q = q.Where(sq.GtOrEq{"container_metrics.recorded_at": *since})
	}
	if limit == 0 || limit > db.MAX_LIMIT {
		limit = db.DEFAULT_LIMIT
	}
	q = q.Limit(uint64(limit))

	qStr, args, err := q.ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build sql query: %w", err)
	}

	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to execute sql query: %w", err)
	}
	defer rows.Close()

	var metrics []structs.ContainerMetrics
	for rows.Next() {
		m, err := scanContainerMetrics(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan container metrics: %w", err)
		}
		metrics = append(metrics, *m)
	}
	return metrics, rows.Err()
}

// ContainerMemory is a container's peak memory use over a recent window.
type ContainerMemory struct {
	WorkerID      int
	ContainerID   *int
	ContainerName string
	MaxMemUsageMB float64
}

// RecentContainerMemoryMinutes is the window the patch planner estimates a
// stack's memory from (APL-1389).
const RecentContainerMemoryMinutes = 15

// ListRecentContainerMemory returns each container's peak mem_usage_mb over
// the last `minutes` minutes on the given workers, in one statement. The
// window is by the database clock (recorded_at defaults to
// CURRENT_TIMESTAMP), so it is an index range on idx_cm_worker_recorded
// (worker_id, recorded_at) per worker, and prunes to today's partitions when
// the table is partitioned by day. It never reads older history: the patch
// planner's per-worker GetLatestWorkerContainerMetrics, which groups a
// worker's whole retention, made Sterling's plan take 17-21 s (APL-1389).
func ListRecentContainerMemory(engine db.Queryable, workerIDs []int, minutes int) ([]ContainerMemory, error) {
	if len(workerIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(workerIDs)+1)
	for _, id := range workerIDs {
		args = append(args, id)
	}
	args = append(args, minutes)
	rows, err := engine.Query(`SELECT worker_id, container_id, container_name, MAX(mem_usage_mb)
		FROM container_metrics
		WHERE worker_id IN (?`+strings.Repeat(",?", len(workerIDs)-1)+`)
			AND recorded_at >= NOW() - INTERVAL ? MINUTE AND mem_usage_mb IS NOT NULL
		GROUP BY worker_id, container_id, container_name`, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query recent container memory: %w", err)
	}
	defer rows.Close()
	var out []ContainerMemory
	for rows.Next() {
		var m ContainerMemory
		if err := rows.Scan(&m.WorkerID, &m.ContainerID, &m.ContainerName, &m.MaxMemUsageMB); err != nil {
			return nil, fmt.Errorf("failed to scan recent container memory: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetLatestWorkerContainerMetrics returns the most recent metrics row for each
// container on a given worker, giving an instant snapshot of resource usage.
// It groups the worker's whole history: fine once for the worker page, too
// slow to repeat (the patch planner uses ListRecentContainerMemory).
func GetLatestWorkerContainerMetrics(engine db.Queryable, workerID int) ([]structs.ContainerMetrics, error) {
	// Use a self-join to pick the MAX(id) per container_name for this worker,
	// then fetch the full row. This avoids a correlated subquery per row.
	q := `SELECT cm.id, cm.worker_id, cm.container_id, cm.container_name,
	             cm.cpu_percent, cm.mem_usage_mb, cm.mem_limit_mb, cm.mem_percent,
	             cm.recorded_at
	      FROM container_metrics cm
	      INNER JOIN (
	          SELECT container_name, MAX(id) AS max_id
	          FROM container_metrics
	          WHERE worker_id = ?
	          GROUP BY container_name
	      ) latest ON cm.id = latest.max_id
	      ORDER BY cm.container_name`

	rows, err := engine.Query(q, workerID)
	if err != nil {
		return nil, fmt.Errorf("failed to query latest worker container metrics: %w", err)
	}
	defer rows.Close()

	var metrics []structs.ContainerMetrics
	for rows.Next() {
		m, err := scanContainerMetrics(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan container metrics: %w", err)
		}
		metrics = append(metrics, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return currentContainerSamples(metrics, containerStatsMaxLag), nil
}

// containerStatsMaxLag is how far behind the newest sample a container's last
// sample may be and still count as running. Samples arrive every heartbeat
// (~15 s), so a container missing for 5 minutes is gone.
const containerStatsMaxLag = 5 * time.Minute

// currentContainerSamples drops containers whose last sample is much older
// than the newest one. The latest-per-name query also returns containers that
// no longer exist — a rolling deploy's "<name>-lattice-updating" container
// stayed on the worker page as if running for hours after it was removed.
// Measured against the newest sample rather than the clock, so a worker that
// has stopped reporting still shows its last known state.
func currentContainerSamples(rows []structs.ContainerMetrics, maxLag time.Duration) []structs.ContainerMetrics {
	if len(rows) == 0 {
		return rows
	}
	newest := rows[0].RecordedAt
	for _, r := range rows[1:] {
		if r.RecordedAt.After(newest) {
			newest = r.RecordedAt
		}
	}
	kept := rows[:0]
	for _, r := range rows {
		if newest.Sub(r.RecordedAt) <= maxLag {
			kept = append(kept, r)
		}
	}
	return kept
}

// GetLatestContainerMetrics returns the most recent metrics for a container.
func GetLatestContainerMetrics(engine db.Queryable, containerID int) (*structs.ContainerMetrics, error) {
	q := sq.Select(containerMetricsColumns...).
		From("container_metrics").
		Where(sq.Eq{"container_metrics.container_id": containerID}).
		OrderBy("container_metrics.recorded_at DESC").
		Limit(1)

	qStr, args, err := q.ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build sql query: %w", err)
	}

	row := engine.QueryRow(qStr, args...)
	return scanContainerMetrics(row)
}
