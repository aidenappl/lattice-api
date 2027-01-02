//go:build integration

package query

import (
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/partitions"
)

// container_metrics as db.Init creates it (db/db.go), with its indexes.
const containerMetricsDDL = `CREATE TABLE container_metrics (
	id BIGINT AUTO_INCREMENT PRIMARY KEY,
	worker_id INT NOT NULL,
	container_id INT DEFAULT NULL,
	container_name VARCHAR(255) NOT NULL,
	cpu_percent DOUBLE DEFAULT NULL,
	mem_usage_mb DOUBLE DEFAULT NULL,
	mem_limit_mb DOUBLE DEFAULT NULL,
	mem_percent DOUBLE DEFAULT NULL,
	recorded_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	INDEX idx_cm_container_recorded (container_id, recorded_at),
	INDEX idx_cm_worker_recorded (worker_id, recorded_at),
	INDEX idx_cm_recorded (recorded_at)
)`

// metricsDB is a throwaway database with container_metrics.
func metricsDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("%s not set", testDSNEnv)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("lattice_cm_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + name) })
	conn, err := sql.Open("mysql", strings.TrimSuffix(dsn, "/")+"/"+name+"?parseTime=true")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(containerMetricsDDL); err != nil {
		t.Fatal(err)
	}
	return conn
}

func partitionMetrics(t *testing.T, conn *sql.DB) {
	t.Helper()
	for _, tb := range partitions.Tables {
		if tb.Name == "container_metrics" {
			if _, err := conn.Exec(tb.PartitionDDL(time.Now().UTC())); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("container_metrics is not in partitions.Tables")
}

func recentMemoryKeys(rows []ContainerMemory) []string {
	var out []string
	for _, m := range rows {
		id := "null"
		if m.ContainerID != nil {
			id = fmt.Sprint(*m.ContainerID)
		}
		out = append(out, fmt.Sprintf("%d/%s/%s=%g", m.WorkerID, id, m.ContainerName, m.MaxMemUsageMB))
	}
	sort.Strings(out)
	return out
}

// APL-1389: the planner's container memory is each container's peak over
// the last window, for the asked workers only, whether or not the table is
// partitioned by day.
func TestListRecentContainerMemory(t *testing.T) {
	for _, partitioned := range []bool{false, true} {
		t.Run(fmt.Sprintf("partitioned=%v", partitioned), func(t *testing.T) {
			conn := metricsDB(t)
			if partitioned {
				partitionMetrics(t, conn)
			}
			if _, err := conn.Exec(`INSERT INTO container_metrics (worker_id, container_id, container_name, mem_usage_mb, recorded_at) VALUES
				(1, 11, 'a', 300, NOW() - INTERVAL 1 MINUTE),
				(1, 11, 'a', 500, NOW() - INTERVAL 10 MINUTE),
				(1, 11, 'a', 900, NOW() - INTERVAL 20 MINUTE),
				(1, 12, 'b', NULL, NOW() - INTERVAL 1 MINUTE),
				(1, 12, 'b', 200, NOW() - INTERVAL 2 MINUTE),
				(1, NULL, 'stray', 50, NOW() - INTERVAL 3 MINUTE),
				(2, 21, 'c', 700, NOW() - INTERVAL 5 MINUTE),
				(3, 31, 'old', 100, NOW() - INTERVAL 2 DAY),
				(4, 41, 'other', 999, NOW() - INTERVAL 1 MINUTE)`); err != nil {
				t.Fatal(err)
			}
			got, err := ListRecentContainerMemory(conn, []int{1, 2, 3}, RecentContainerMemoryMinutes)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"1/11/a=500", "1/12/b=200", "1/null/stray=50", "2/21/c=700"}
			if k := recentMemoryKeys(got); strings.Join(k, " ") != strings.Join(want, " ") {
				t.Errorf("got %v, want %v (20 min ago and 2 days ago are out of the window; worker 4 was not asked)", k, want)
			}
			if got, err := ListRecentContainerMemory(conn, nil, 15); err != nil || got != nil {
				t.Errorf("no workers: %v %v", got, err)
			}
		})
	}
}

// TestRecentContainerMemoryAtScale measures the patch planner's container
// memory read against a realistic container_metrics: 7 days (the retention)
// of a sample every 15 s for 10 containers on each of 20 workers, about 8 M
// rows. It compares v1.22.0's read (GetLatestWorkerContainerMetrics once per
// affected worker, 9 on Sterling) with ListRecentContainerMemory, on the
// plain and the day-partitioned table. Slow (it seeds the rows): it runs only
// with LATTICE_PERF=1.
func TestRecentContainerMemoryAtScale(t *testing.T) {
	if os.Getenv("LATTICE_PERF") != "1" {
		t.Skip("set LATTICE_PERF=1 to seed ~8 M rows and measure")
	}
	conn := metricsDB(t)
	// 40320 samples = 7 days every 15 s (seq_0_to_40319), 10 containers
	// (seq_1_to_10): MariaDB's sequence engine.
	const workers, containers = 20, 10
	start := time.Now()
	for w := 1; w <= workers; w++ {
		prefix := "w" + strconv.Itoa(w) + "-app-" // a bound parameter
		if _, err := conn.Exec(`INSERT INTO container_metrics (worker_id, container_id, container_name, cpu_percent,
			mem_usage_mb, mem_limit_mb, mem_percent, recorded_at)
			SELECT ?, ? + c.seq, CONCAT(?, c.seq), 1.5, 100 + c.seq * 20 + (s.seq % 50), 2048, 10,
				NOW() - INTERVAL (40319 - s.seq) * 15 SECOND
			FROM seq_0_to_40319 s CROSS JOIN seq_1_to_10 c ORDER BY s.seq, c.seq`,
			w, w*100, prefix); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec("ANALYZE TABLE container_metrics"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRow("SELECT COUNT(*) FROM container_metrics").Scan(&n); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d rows in %s", n, time.Since(start).Round(time.Second))
	affected := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}

	measure := func(layout string) {
		best := func(f func()) time.Duration {
			var min time.Duration
			for i := 0; i < 3; i++ {
				s := time.Now()
				f()
				if d := time.Since(s); i == 0 || d < min {
					min = d
				}
			}
			return min
		}
		old := best(func() {
			for _, w := range affected {
				if _, err := GetLatestWorkerContainerMetrics(conn, w); err != nil {
					t.Fatal(err)
				}
			}
		})
		var rows []ContainerMemory
		recent := best(func() {
			var err error
			if rows, err = ListRecentContainerMemory(conn, affected, RecentContainerMemoryMinutes); err != nil {
				t.Fatal(err)
			}
		})
		if len(rows) != len(affected)*containers {
			t.Errorf("%s: %d containers, want %d", layout, len(rows), len(affected)*containers)
		}
		t.Logf("%s: v1.22.0 read (9 x GetLatestWorkerContainerMetrics) %s; ListRecentContainerMemory %s (best of 3)",
			layout, old.Round(time.Millisecond), recent.Round(time.Millisecond))
		explain, err := conn.Query(`EXPLAIN SELECT worker_id, container_id, container_name, MAX(mem_usage_mb)
			FROM container_metrics WHERE worker_id IN (1,2,3,4,5,6,7,8,9)
			AND recorded_at >= NOW() - INTERVAL 15 MINUTE AND mem_usage_mb IS NOT NULL
			GROUP BY worker_id, container_id, container_name`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := explain.Columns()
		for explain.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := explain.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			var parts []string
			for i, c := range cols {
				if vals[i].Valid {
					parts = append(parts, c+"="+vals[i].String)
				}
			}
			t.Logf("%s EXPLAIN: %s", layout, strings.Join(parts, " "))
		}
		_ = explain.Close()
		if recent > time.Second {
			t.Errorf("%s: the planner's read took %s, want well under 1 s", layout, recent)
		}
	}
	measure("plain")
	partitionMetrics(t, conn)
	if _, err := conn.Exec("ANALYZE TABLE container_metrics"); err != nil {
		t.Fatal(err)
	}
	measure("partitioned by day")
}
