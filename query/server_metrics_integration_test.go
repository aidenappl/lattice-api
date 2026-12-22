//go:build integration

package query

import (
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

func TestServerMetricsRollup(t *testing.T) {
	conn := serversDB(t)
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	// Ten minutes: CPU 10, 20, … 100 with 4 samples each, one minute with 1
	// sample (weighted average), and a volume shrinking 1 byte a minute.
	for i := 0; i < 10; i++ {
		samples := 4
		if i == 9 {
			samples = 1
		}
		b := base.Add(time.Duration(i) * time.Minute)
		h := structs.ServerMetricRow{Bucket: b, Samples: samples, CPURunPct: float64(10 * (i + 1)), MemTotalMB: 1000,
			DiskLatencyMaxMs: float64(i)}
		vms := []structs.ServerVMMetricRow{{HVID: "g1", Name: "w1", Samples: samples, CPUGuestPct: 50}}
		vols := []structs.ServerVolumeMetricRow{{Path: `C:\`, TotalBytes: 100, FreeBytes: int64(90 - i)}}
		if err := InsertMinute(conn, 1, h, vms, vols); err != nil {
			t.Fatal(err)
		}
	}
	// Re-inserting a minute replaces it.
	if err := InsertMinute(conn, 1, structs.ServerMetricRow{Bucket: base, Samples: 4, CPURunPct: 10, MemTotalMB: 1000}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ { // idempotent
		if err := Rollup(conn, structs.METRIC_RES_1M, structs.METRIC_RES_5M, base, base.Add(10*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := ListServerMetrics(conn, 1, structs.METRIC_RES_5M, base.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d 5m rows, want 2", len(rows))
	}
	// First bucket: minutes 0-4, CPU 10..50, 4 samples each → 30, max latency 4.
	if !rows[0].Bucket.Equal(base) || rows[0].Samples != 20 || rows[0].CPURunPct != 30 || rows[0].DiskLatencyMaxMs != 4 || rows[0].MemTotalMB != 1000 {
		t.Errorf("first 5m row = %+v", rows[0])
	}
	// Second: CPU 60..90 ×4 and 100 ×1 → (60+70+80+90)*4+100 = 1300 / 17.
	if want := 1300.0 / 17; rows[1].Samples != 17 || rows[1].CPURunPct < want-1e-9 || rows[1].CPURunPct > want+1e-9 {
		t.Errorf("second 5m row = %+v, want cpu %v", rows[1], want)
	}

	if err := Rollup(conn, structs.METRIC_RES_5M, structs.METRIC_RES_1H, base, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	hourly, err := ListServerMetrics(conn, 1, structs.METRIC_RES_1H, base.Add(-time.Hour))
	if err != nil || len(hourly) != 1 || hourly[0].Samples != 37 || !hourly[0].Bucket.Equal(base) {
		t.Fatalf("1h rows = %+v, %v", hourly, err)
	}
	vols, err := ListServerVolumeMetrics(conn, 1, structs.METRIC_RES_1H, base.Add(-time.Hour))
	if err != nil || len(vols) != 1 || vols[0].FreeBytes != 81 || vols[0].TotalBytes != 100 {
		t.Fatalf("1h volume rows = %+v, %v (want min free 81)", vols, err)
	}
	vms, err := ListServerVMMetrics(conn, 1, "g1", structs.METRIC_RES_5M, base.Add(-time.Hour))
	if err != nil || len(vms) != 2 || vms[0].Name != "w1" || vms[0].CPUGuestPct != 50 {
		t.Fatalf("5m vm rows = %+v, %v", vms, err)
	}
	// Re-inserting a host minute without VMs leaves that minute's VM row.
	if all, _ := ListServerVMMetrics(conn, 1, "", structs.METRIC_RES_1M, base.Add(-time.Hour)); len(all) != 10 {
		t.Errorf("1m vm rows for all VMs = %d, want 10", len(all))
	}
}

func TestServerSnoozesAndMaintenance(t *testing.T) {
	conn := serversDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	id, err := CreateServer(conn, CreateServerRequest{Name: "hv", Hostname: "hv"})
	if err != nil {
		t.Fatal(err)
	}
	w := 9
	for _, s := range []structs.ServerAlertSnooze{
		{ServerID: &id, Event: "server.disk.low", Until: now.Add(time.Hour)},
		{ServerID: &id, Event: "server.disk.low", Until: now.Add(2 * time.Hour)}, // replaces
		{ServerID: &id, Event: "server.time.drift", Until: now.Add(-time.Minute)},
		{WorkerID: &w, Event: "worker.reboot.overdue", Until: now.Add(time.Hour)},
	} {
		if err := UpsertAlertSnooze(conn, s); err != nil {
			t.Fatal(err)
		}
	}
	active, err := ListActiveAlertSnoozes(conn, id, now)
	if err != nil || len(active) != 1 || !active[0].Until.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("active snoozes = %+v, %v", active, err)
	}
	ws, err := ListWorkerAlertSnoozes(conn, now)
	if err != nil || !ws["9/worker.reboot.overdue"] {
		t.Fatalf("worker snoozes = %v, %v", ws, err)
	}
	if ok, err := DeleteAlertSnooze(conn, id+1, active[0].ID); err != nil || ok {
		t.Errorf("delete with the wrong server = %v, %v", ok, err)
	}
	if ok, err := DeleteAlertSnooze(conn, id, active[0].ID); err != nil || !ok {
		t.Errorf("delete = %v, %v", ok, err)
	}

	until := now.Add(time.Hour)
	if err := SetServerMaintenance(conn, id, &until); err != nil {
		t.Fatal(err)
	}
	s, _ := GetServerByID(conn, id)
	if s.MaintenanceUntil == nil || !s.MaintenanceUntil.Equal(until) {
		t.Errorf("maintenance_until = %v", s.MaintenanceUntil)
	}
	if err := SetServerMaintenance(conn, id, nil); err != nil {
		t.Fatal(err)
	}
	if s, _ = GetServerByID(conn, id); s.MaintenanceUntil != nil {
		t.Errorf("maintenance not cleared: %v", s.MaintenanceUntil)
	}
}

func TestUpdatesKeepFirstSeenAndFleet(t *testing.T) {
	conn := serversDB(t)
	if _, err := conn.Exec(`INSERT INTO workers (id, name) VALUES (5, 'worker-5'), (6, 'gone')`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE workers SET active = 0 WHERE id = 6`); err != nil {
		t.Fatal(err)
	}
	sid, err := CreateServer(conn, CreateServerRequest{Name: "hv", Hostname: "hv"})
	if err != nil {
		t.Fatal(err)
	}
	sec, crit := "security", "Critical Updates"
	old := time.Now().UTC().Add(-20 * 24 * time.Hour).Truncate(time.Second)

	// Worker: openssl first seen 20 days ago stays 20 days old across reports.
	if err := ReplaceWorkerUpdates(conn, 5, "apt", []structs.ServerUpdate{{UpdateID: "openssl", Classification: &sec}}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE server_updates SET first_seen_at = ? WHERE worker_id = 5`, old); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceWorkerUpdates(conn, 5, "apt", []structs.ServerUpdate{{UpdateID: "openssl", Classification: &sec}, {UpdateID: "curl", RebootRequired: true}}); err != nil {
		t.Fatal(err)
	}
	since := time.Now().UTC().Add(-48 * time.Hour)
	if err := UpsertWorkerUpdateStatus(conn, 5, structs.ServerUpdateStatus{CheckedAt: &since, CheckOK: true, RebootPending: true, RebootPendingSince: &since, LastUpgradeAt: &since}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertWorkerUpdateStatus(conn, 6, structs.ServerUpdateStatus{CheckOK: true}); err != nil {
		t.Fatal(err)
	}
	sums, err := ListWorkerUpdateSummaries(conn)
	if err != nil || len(sums) != 1 {
		t.Fatalf("summaries = %+v, %v (inactive worker excluded)", sums, err)
	}
	if s := sums[0]; s.WorkerName != "worker-5" || s.SecurityPending != 1 || s.OldestSecurityPending == nil || !s.OldestSecurityPending.Equal(old) || !s.RebootPending {
		t.Errorf("summary = %+v", s)
	}

	// Server: the same for Windows updates.
	if err := ReplaceServerUpdates(conn, sid, "windows_update", []structs.ServerUpdate{{UpdateID: "KB1", Classification: &crit}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE server_updates SET first_seen_at = ? WHERE server_id = ?`, old, sid); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceServerUpdates(conn, sid, "windows_update", []structs.ServerUpdate{{UpdateID: "KB1", Classification: &crit}}, nil); err != nil {
		t.Fatal(err)
	}
	ups, _ := ListServerUpdates(conn, sid)
	if len(ups) != 1 || !ups[0].FirstSeenAt.Equal(old) {
		t.Errorf("server update first_seen_at = %+v, want %v kept", ups, old)
	}
	if err := UpsertServerUpdateStatus(conn, sid, structs.ServerUpdateStatus{CheckedAt: &since, CheckOK: true}); err != nil {
		t.Fatal(err)
	}

	fleet, err := ListFleetUpdates(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(fleet) != 2 || fleet[0].Kind != "worker" && fleet[0].Kind != "server" {
		t.Fatalf("fleet = %+v", fleet)
	}
	byKind := map[string]FleetUpdateRow{}
	for _, r := range fleet {
		byKind[r.Kind] = r
	}
	if w := byKind["worker"]; w.Pending != 2 || w.SecurityPending != 1 || w.RebootRequired != 1 || w.LastUpgradeAt == nil {
		t.Errorf("worker row = %+v", w)
	}
	if s := byKind["server"]; s.Pending != 1 || s.CriticalPending != 1 || s.Name != "hv" {
		t.Errorf("server row = %+v", s)
	}
}
