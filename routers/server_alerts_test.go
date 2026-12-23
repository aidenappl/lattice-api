package routers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

var t0 = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

func sample(ts time.Time, run float64, avail int64) socket.HostMetrics {
	return socket.HostMetrics{
		TS:     ts,
		CPU:    socket.HostMetricsCPU{TotalRunPct: run, WaitPerDispatchNs: 1000},
		Memory: socket.HostMetricsMemory{TotalMB: 65536, AvailableMB: avail},
		Disks: []socket.HostMetricsDisk{
			{Name: "0", ReadIOPS: 10, ReadLatencyMs: 2, WriteLatencyMs: 8},
			{Name: "1", ReadIOPS: 5, ReadLatencyMs: 4},
		},
		NICs:    []socket.HostMetricsNIC{{Name: "eth", RxBps: 100, LinkUp: true}},
		Volumes: []socket.HostVolumeSpace{{Path: `C:\`, TotalBytes: 100, FreeBytes: int64(avail)}},
		VMs:     []socket.HostMetricsVM{{HVID: "g1", Name: "w1", CPUGuestPct: run / 2, MemAssignedMB: 4096}},
	}
}

func TestMetricsAggregator(t *testing.T) {
	a := NewMetricsAggregator()
	now := t0.Add(2 * time.Minute)
	for i, run := range []float64{10, 20, 30, 40} {
		if b := a.Add(1, sample(t0.Add(time.Duration(i)*15*time.Second), run, 1000), now); b != nil {
			t.Fatalf("sample %d completed a minute early", i)
		}
	}
	// A late sample for an earlier minute is dropped, not folded in.
	if b := a.Add(1, sample(t0.Add(-30*time.Second), 99, 1), now); b != nil {
		t.Fatal("late sample completed a minute")
	}
	b := a.Add(1, sample(t0.Add(time.Minute), 50, 2000), now)
	if b == nil {
		t.Fatal("next-minute sample did not complete the minute")
	}
	h := b.Host
	if !h.Bucket.Equal(t0) || h.Samples != 4 || h.CPURunPct != 25 || h.MemAvailableMB != 1000 || h.MemTotalMB != 65536 {
		t.Errorf("host row = %+v", h)
	}
	if h.DiskReadIOPS != 15 || h.DiskLatencyMs != 8 || h.DiskLatencyMaxMs != 8 || h.NetRxBps != 100 {
		t.Errorf("disk/net = iops %v latency %v max %v rx %v", h.DiskReadIOPS, h.DiskLatencyMs, h.DiskLatencyMaxMs, h.NetRxBps)
	}
	if len(b.VMs) != 1 || b.VMs[0].CPUGuestPct != 12.5 || b.VMs[0].Samples != 4 {
		t.Errorf("vm rows = %+v", b.VMs)
	}
	if len(b.Volumes) != 1 || b.Volumes[0].FreeBytes != 1000 || !b.Volumes[0].Bucket.Equal(t0) {
		t.Errorf("volume rows = %+v", b.Volumes)
	}

	// The open minute is flushed only once it has ended.
	if got := a.FlushBefore(t0.Add(time.Minute + 30*time.Second)); len(got) != 0 {
		t.Errorf("flushed an unfinished minute: %+v", got)
	}
	if got := a.FlushBefore(t0.Add(2 * time.Minute)); len(got) != 1 || got[0].Host.CPURunPct != 50 {
		t.Errorf("flush = %+v", got)
	}
}

func TestSampleTimeClampsSkew(t *testing.T) {
	now := t0
	for name, ts := range map[string]time.Time{"zero": {}, "past": now.Add(-time.Hour), "future": now.Add(time.Hour)} {
		if got := sampleTime(socket.HostMetrics{TS: ts}, now); !got.Equal(now) {
			t.Errorf("%s: sampleTime = %v, want now", name, got)
		}
	}
	ok := now.Add(-20 * time.Second)
	if got := sampleTime(socket.HostMetrics{TS: ok}, now); !got.Equal(ok) {
		t.Errorf("in-range timestamp replaced: %v", got)
	}
}

func volRows(path string, total int64, frees ...int64) []structs.ServerVolumeMetricRow {
	out := make([]structs.ServerVolumeMetricRow, len(frees))
	for i, f := range frees {
		out[i] = structs.ServerVolumeMetricRow{Path: path, Bucket: t0.Add(time.Duration(i) * 24 * time.Hour), TotalBytes: total, FreeBytes: f}
	}
	return out
}

func TestForecastVolumes(t *testing.T) {
	rows := append(volRows(`C:\`, 1000, 500, 400, 300), volRows(`D:\`, 1000, 500, 600)...)
	rows = append(rows, structs.ServerVolumeMetricRow{Path: `E:\`, Bucket: t0, TotalBytes: 1000, FreeBytes: 50})
	got := ForecastVolumes(rows)
	if len(got) != 3 {
		t.Fatalf("got %d forecasts", len(got))
	}
	c := got[0]
	if c.Path != `C:\` || c.BytesPerDay != 100 || c.DaysToFull == nil || *c.DaysToFull != 3 || c.FreePct != 30 {
		t.Errorf("C: = %+v (days %v)", c, c.DaysToFull)
	}
	if d := got[1]; d.DaysToFull != nil || d.BytesPerDay >= 0 {
		t.Errorf("shrinking D: should have no fill date: %+v", d)
	}
	if e := got[2]; e.DaysToFull != nil || e.FreePct != 5 {
		t.Errorf("one-point E: should have no forecast: %+v", e)
	}
}

func TestRoomForWorkers(t *testing.T) {
	sum := ServerCapacitySummary{VCPUFree: 10, MemoryAllocatableMB: 20480}
	vols := []VolumeForecast{{Path: `D:\`, FreeBytes: 100 << 30}, {Path: `D:\VMs`, FreeBytes: 50 << 30}}
	tests := []struct {
		name, storage string
		want          map[string]WorkerRoom
	}{
		{"no storage path", "", map[string]WorkerRoom{"S": {Count: 5, LimitedBy: "cpu"}, "M": {Count: 2, LimitedBy: "cpu"}, "L": {Count: 1, LimitedBy: "cpu"}}},
		{"longest volume wins", `d:\vms\lattice`, map[string]WorkerRoom{"S": {Count: 1, LimitedBy: "disk"}, "M": {Count: 0, LimitedBy: "disk"}, "L": {Count: 0, LimitedBy: "disk"}}},
		{"unknown volume ignored", `F:\x`, map[string]WorkerRoom{"S": {Count: 5, LimitedBy: "cpu"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, r := range RoomForWorkers(sum, tt.storage, vols) {
				if w, ok := tt.want[r.Size.Name]; ok && (w.Count != r.Count || w.LimitedBy != r.LimitedBy) {
					t.Errorf("%s = %d by %s, want %d by %s", r.Size.Name, r.Count, r.LimitedBy, w.Count, w.LimitedBy)
				}
			}
		})
	}
	if got := RoomForWorkers(ServerCapacitySummary{VCPUFree: -3, MemoryAllocatableMB: -100}, "", nil); got[0].Count != 0 {
		t.Errorf("over-budget host has room: %+v", got[0])
	}
}

func TestForecastRAM(t *testing.T) {
	rows := []structs.ServerMetricRow{
		{Bucket: t0.Add(48 * time.Hour), MemAvailableMB: 3000, MemCommittedMB: 30000},
		{Bucket: t0, MemAvailableMB: 5000, MemCommittedMB: 10000},
		{Bucket: t0.Add(24 * time.Hour), MemAvailableMB: 4000, MemCommittedMB: 20000},
	}
	f := ForecastRAM(8192, rows)
	if f.AllocatableMB != 8192 || f.AvailableMinMB != 3000 || f.AvailableAvgMB != 4000 || f.CommittedTrendMBPerDay != 10000 || f.HistoryHours != 48 {
		t.Errorf("ForecastRAM = %+v", f)
	}
	if empty := ForecastRAM(1, nil); empty.AvailableMinMB != 0 {
		t.Errorf("empty = %+v", empty)
	}
}

func ptr[T any](v T) *T { return &v }

// connected is a healthy, connected server to start each case from.
func connected() ConditionInput {
	seen := t0.Add(-10 * time.Second)
	return ConditionInput{
		Server:    structs.Server{ID: 3, Name: "waterfall", Hostname: "WATERFALL", LastSeenAt: &seen},
		Connected: true,
		Now:       t0,
	}
}

func events(cs []Condition) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, c.Event+"/"+c.Priority)
	}
	return out
}

func recentRows(n int, f func(*structs.ServerMetricRow)) []structs.ServerMetricRow {
	out := make([]structs.ServerMetricRow, n)
	for i := range out {
		f(&out[i])
	}
	return out
}

func check(key, status string, evidence string) structs.ServerHealthCheck {
	c := structs.ServerHealthCheck{Key: key, Status: status, Summary: ptr(key + " " + status)}
	if evidence != "" {
		c.Evidence = json.RawMessage(evidence)
	}
	return c
}

func TestEvaluateServer(t *testing.T) {
	days := func(d int) time.Time { return t0.Add(-time.Duration(d) * 24 * time.Hour) }
	tests := []struct {
		name string
		mod  func(*ConditionInput)
		want []string
	}{
		{"healthy", func(*ConditionInput) {}, []string{}},
		{"offline", func(in *ConditionInput) {
			in.Connected = false
			in.Server.LastSeenAt = ptr(t0.Add(-5 * time.Minute))
			in.Health = []structs.ServerHealthCheck{check("hyperv.services", "crit", "")}
		}, []string{"server.offline/P1"}},
		{"just disconnected is not offline yet", func(in *ConditionInput) {
			in.Connected = false
			in.Server.LastSeenAt = ptr(t0.Add(-time.Minute))
		}, []string{}},
		{"never connected is not offline", func(in *ConditionInput) {
			in.Connected = false
			in.Server.LastSeenAt = nil
		}, []string{}},
		{"maintenance silences everything", func(in *ConditionInput) {
			in.Server.MaintenanceUntil = ptr(t0.Add(time.Hour))
			in.Connected = false
			in.Server.LastSeenAt = ptr(t0.Add(-time.Hour))
		}, []string{}},
		{"expired maintenance does not", func(in *ConditionInput) {
			in.Server.MaintenanceUntil = ptr(t0.Add(-time.Hour))
			in.Health = []structs.ServerHealthCheck{check("time.drift", "warn", "")}
		}, []string{"server.time.drift/P3"}},
		{"health checks", func(in *ConditionInput) {
			in.Health = []structs.ServerHealthCheck{
				check("hyperv.services", "crit", ""), check("disk.health", "crit", ""), check("hardware.whea", "warn", ""),
				check("os.unexpected_shutdown", "crit", ""), check("vss.writers", "warn", ""), check("storage.overprovisioning", "crit", ""),
				check("checkpoints.age", "warn", ""), check("time.drift", "ok", ""),
			}
		}, []string{"server.checkpoint.stale/P3", "server.disk.unhealthy/P1", "server.event.critical/P2", "server.hardware.whea/P2",
			"server.service.down/P1", "server.storage.overprovisioned/P3"}},
		{"whea crit is P1", func(in *ConditionInput) {
			in.Health = []structs.ServerHealthCheck{check("hardware.whea", "crit", "")}
		}, []string{"server.hardware.whea/P1"}},
		{"disk reliability evidence", func(in *ConditionInput) {
			in.Health = []structs.ServerHealthCheck{check("disk.reliability", "crit",
				`{"disks":[{"name":"ssd0","wear":92,"temperature":61,"temperature_max":70,"read_errors_uncorrected":2},
				           {"name":"ssd1","wear":81,"temperature":40,"temperature_max":50}]}`)}
		}, []string{"server.disk.temperature/P2", "server.disk.unhealthy/P1", "server.disk.wear/P2", "server.disk.wear/P3"}},
		{"managed vm off, unmanaged ignored", func(in *ConditionInput) {
			in.VMs = []structs.ServerVM{{Name: "w1", State: ptr("Off"), Managed: true, LatticeVMID: ptr(1)},
				{Name: "aplb", State: ptr("Off")}, {Name: "w2", State: ptr("Running"), Managed: true}}
		}, []string{"vm.unexpected_off/P1"}},
		{"live memory low and nic down", func(in *ConditionInput) {
			m := socket.HostMetrics{Memory: socket.HostMetricsMemory{TotalMB: 65536, AvailableMB: 3000},
				NICs: []socket.HostMetricsNIC{{Name: "ext", LinkUp: false}, {Name: "int", LinkUp: true}}}
			in.Live = &ServerLiveSample{Metrics: m}
		}, []string{"server.memory.low/P2", "server.nic.degraded/P2"}},
		{"recent contention, latency, agent", func(in *ConditionInput) {
			in.Recent = recentRows(6, func(r *structs.ServerMetricRow) {
				r.CPUWaitNs, r.DiskLatencyMs, r.AgentRSSMB = 80_000, 40, 400
			})
		}, []string{"server.agent.overbudget/P3", "server.cpu.contention/P2", "server.disk.latency/P2"}},
		{"too few recent rows hold nothing", func(in *ConditionInput) {
			in.Recent = recentRows(3, func(r *structs.ServerMetricRow) { r.CPUWaitNs, r.DiskLatencyMs = 80_000, 40 })
		}, []string{}},
		{"busy cpu without wait", func(in *ConditionInput) {
			in.Recent = recentRows(10, func(r *structs.ServerMetricRow) { r.CPURunPct = 95 })
		}, []string{"server.cpu.contention/P2"}},
		{"volumes low and filling", func(in *ConditionInput) {
			in.Volumes = []VolumeForecast{{Path: `C:\`, TotalBytes: 100, FreePct: 8, DaysToFull: ptr(30.0)},
				{Path: `D:\`, TotalBytes: 100, FreePct: 40, DaysToFull: ptr(5.0)}}
		}, []string{"server.disk.low/P2", "server.forecast.disk_full/P3"}},
		{"capacity low", func(in *ConditionInput) {
			in.Capacity = &ServerCapacitySummary{VCPUFree: 1, MemoryAllocatableMB: 100000}
		}, []string{"server.capacity.low/P3"}},
		{"updates", func(in *ConditionInput) {
			in.Updates = []structs.ServerUpdate{
				{UpdateID: "KB1", State: "pending", Classification: ptr("Critical Updates"), FirstSeenAt: days(8)},
				{UpdateID: "KB2", State: "pending", Classification: ptr("Security Updates"), FirstSeenAt: days(1), ReleasedAt: ptr(days(20))},
				{UpdateID: "KB3", State: "failed", InstalledAt: ptr(days(2))},
				{UpdateID: "KB4", State: "failed", InstalledAt: ptr(days(20))},
				{UpdateID: "KB5", State: "installed", InstalledAt: ptr(days(40))},
			}
		}, []string{"server.update.critical_overdue/P2", "server.update.install_failed/P2", "server.update.patch_missed/P3", "server.update.security_overdue/P3"}},
		{"fresh updates hold nothing", func(in *ConditionInput) {
			in.Updates = []structs.ServerUpdate{
				{UpdateID: "KB1", State: "pending", Classification: ptr("Critical Updates"), FirstSeenAt: days(2)},
				{UpdateID: "KB5", State: "installed", InstalledAt: ptr(days(10))},
			}
		}, []string{}},
		{"status: reboot, stale check, licence 20d, defender", func(in *ConditionInput) {
			in.UpdateStatus = &structs.ServerUpdateStatus{RebootPending: true, RebootPendingSince: ptr(days(9)),
				CheckedAt: ptr(t0.Add(-30 * time.Hour)), CheckOK: true,
				Licence:  json.RawMessage(`{"expires_at":"` + t0.Add(20*24*time.Hour).Format(time.RFC3339) + `","rearms_remaining":2}`),
				Defender: json.RawMessage(`{"enabled":true,"definitions_age_hours":100}`)}
		}, []string{"server.defender.stale/P3", "server.licence.expiring/P2", "server.reboot.overdue/P3", "server.update.check_stale/P3"}},
		{"licence 3d is P1, failed check", func(in *ConditionInput) {
			in.UpdateStatus = &structs.ServerUpdateStatus{CheckedAt: ptr(t0.Add(-time.Hour)), CheckOK: false, CheckError: ptr("0x8024402c"),
				Licence: json.RawMessage(`{"expires_at":"` + t0.Add(3*24*time.Hour).Format(time.RFC3339) + `"}`)}
		}, []string{"server.licence.expiring/P1", "server.update.check_stale/P3"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := connected()
			tt.mod(&in)
			got := events(EvaluateServer(in))
			want := slices.Clone(tt.want)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("conditions = %v\nwant         %v", got, want)
			}
		})
	}
}

func TestEvaluateServerFields(t *testing.T) {
	in := connected()
	in.Health = []structs.ServerHealthCheck{check("time.drift", "warn", "")}
	got := EvaluateServer(in)
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	f := got[0].Fields
	if f["server_id"] != 3 || f["server_name"] != "waterfall" || f["hostname"] != "WATERFALL" || got[0].Message == "" {
		t.Errorf("fields = %v, message %q", f, got[0].Message)
	}
}

func TestEvaluateWorkers(t *testing.T) {
	old := t0.Add(-20 * 24 * time.Hour)
	recent := t0.Add(-2 * 24 * time.Hour)
	got := events(EvaluateWorkers([]query.WorkerUpdateSummary{
		{WorkerID: 1, WorkerName: "w1", OldestSecurityPending: &old, SecurityPending: 3, RebootPending: true, RebootPendingSince: &old},
		{WorkerID: 2, WorkerName: "w2", OldestSecurityPending: &recent, RebootPending: true, RebootPendingSince: &recent},
		{WorkerID: 3, WorkerName: "w3", RebootPending: false, RebootPendingSince: &old},
	}, t0))
	want := []string{"worker.update.security_overdue/P3", "worker.reboot.overdue/P3"}
	if !slices.Equal(got, want) {
		t.Errorf("worker conditions = %v, want %v", got, want)
	}
}

func TestFilterSnoozed(t *testing.T) {
	conds := []Condition{
		{Event: EvDiskLow, Fields: map[string]any{"server_id": 3}},
		{Event: EvDiskLow, Fields: map[string]any{"server_id": 4}},
		{Event: EvWorkerRebootOverdue, Fields: map[string]any{"worker_id": 7}},
	}
	got := FilterSnoozed(conds, map[string]bool{"server:3/server.disk.low": true, "worker:7/worker.reboot.overdue": true})
	if len(got) != 1 || got[0].Fields["server_id"] != 4 {
		t.Errorf("FilterSnoozed = %+v", got)
	}
	if len(conds) != 3 {
		t.Error("FilterSnoozed modified its input")
	}
}

func TestMonitorSink(t *testing.T) {
	var body []byte
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("X-Api-Key")
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := &MonitorSink{URL: srv.URL, APIKey: "k", Env: "production"}
	conds := []Condition{
		{Event: EvServerOffline, Priority: P1, Message: "down", Fields: map[string]any{"server_id": 3}},
		{Event: EvDiskWear, Priority: P3, Message: "worn", Fields: map[string]any{"server_id": 3, "disk": "ssd1"}},
	}
	if err := sink.Send(context.Background(), "job1", conds); err != nil {
		t.Fatal(err)
	}
	if key != "k" {
		t.Errorf("X-Api-Key = %q", key)
	}
	sc := bufio.NewScanner(bytes.NewReader(body))
	var lines []monitorEvent
	for sc.Scan() {
		var e monitorEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, e)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d NDJSON lines", len(lines))
	}
	e := lines[0]
	if e.Service != ALERT_SERVICE || e.Name != EvServerOffline || e.Level != "error" || e.JobID != "job1" || e.Env != "production" ||
		e.Data["priority"] != P1 || e.Data["message"] != "down" || e.Data["server_id"] != float64(3) {
		t.Errorf("event = %+v", e)
	}
	if lines[1].Level != "info" || lines[1].Data["disk"] != "ssd1" {
		t.Errorf("second event = %+v", lines[1])
	}

	// Nothing to send, or no ingest URL: no request, no error.
	body = nil
	if err := sink.Send(context.Background(), "j", nil); err != nil || body != nil {
		t.Errorf("empty send: err %v, body %q", err, body)
	}
	if err := (&MonitorSink{}).Send(context.Background(), "j", conds); err != nil {
		t.Errorf("unconfigured sink: %v", err)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key", http.StatusUnauthorized)
	}))
	defer failing.Close()
	if err := (&MonitorSink{URL: failing.URL}).Send(context.Background(), "j", conds); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("failing ingest err = %v, want a 401 error", err)
	}
}

// TestRuleCatalogue keeps deploy/monitor-rules/server-alerts.json and the
// evaluator in step: every event has a rule for each priority it is emitted
// at, every rule matches an emitted event, and only server.offline and
// server.image.stale start enabled.
func TestRuleCatalogue(t *testing.T) {
	raw, err := os.ReadFile("../deploy/monitor-rules/server-alerts.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Rules []struct {
			Name         string `json:"name"`
			Event        string `json:"event"`
			Description  string `json:"description"`
			Type         string `json:"type"`
			Priority     string `json:"priority"`
			QueryFilters []struct {
				Field, Operator string
				Value           string
			} `json:"query_filters"`
			Condition       string   `json:"condition"`
			Threshold       float64  `json:"threshold"`
			EvalSeconds     int      `json:"evaluation_interval_seconds"`
			CooldownSeconds int      `json:"cooldown_seconds"`
			NotificationIDs []string `json:"notification_channel_ids"`
			Enabled         bool     `json:"enabled"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	// Events emitted at more than one priority; every other event has one rule.
	split := map[string][]string{
		EvLicenceExpiring: {P1, P2},
		EvHardwareWHEA:    {P1, P2},
		EvDiskWear:        {P2, P3},
	}
	seen := map[string][]string{}
	names := map[string]bool{}
	// Keyed by event, or event/data.status for server.patch.finished (one
	// rule per outcome, APL-931).
	apiEventRules := map[string]string{"vm.circuit_open": P2, "vm.token_rotate_failed": P3,
		"server.patch.finished/" + OPS_UNREACHABLE: P1, "server.patch.finished/" + OPS_VMS_NOT_BACK: P1,
		"server.patch.finished/" + OPS_INTERRUPTED: P1, "server.patch.finished/" + OPS_FAILED: P2,
		"server.patch.finished/" + OPS_BLOCKED: P2,

		// APL-1024: agent update and image build failures.
		EvAgentUpdateFailed: P2, EvImageBuildFailed: P2}
	apiSeen := map[string]int{}
	for _, r := range doc.Rules {
		if names[r.Name] {
			t.Errorf("duplicate rule name %q", r.Name)
		}
		names[r.Name] = true
		// Rules for events lattice-api emits itself (service lattice-api), not
		// the server evaluator: APL-929's circuit breaker, APL-931's patch runs.
		filters := map[string]string{}
		for _, f := range r.QueryFilters {
			filters[f.Field] = f.Value
		}
		key := r.Event
		if st := filters["data.status"]; st != "" {
			key += "/" + st
		}
		if want, ok := apiEventRules[key]; ok {
			apiSeen[key]++
			if filters["service"] != "lattice-api" || filters["name"] != r.Event || r.Priority != want || !r.Enabled ||
				r.CooldownSeconds <= 0 || !strings.Contains(r.Description, "https://lattice.appleby.cloud/") {
				t.Errorf("%q: api event rule must filter service lattice-api and its name, be %s, enabled, with cooldown and link", r.Name, want)
			}
			continue
		}
		if !slices.Contains(ConditionEvents, r.Event) {
			t.Errorf("rule %q is for %q, which the evaluator never emits", r.Name, r.Event)
		}
		seen[r.Event] = append(seen[r.Event], r.Priority)
		filters = map[string]string{}
		for _, f := range r.QueryFilters {
			if f.Operator != "eq" {
				t.Errorf("%q: filter %s uses %q", r.Name, f.Field, f.Operator)
			}
			filters[f.Field] = f.Value
		}
		if filters["service"] != ALERT_SERVICE || filters["name"] != r.Event {
			t.Errorf("%q: filters %v must match service %s and name %s", r.Name, filters, ALERT_SERVICE, r.Event)
		}
		if _, isSplit := split[r.Event]; isSplit != (filters["data.priority"] != "") || (isSplit && filters["data.priority"] != r.Priority) {
			t.Errorf("%q: data.priority filter %q (split event %v, rule priority %s)", r.Name, filters["data.priority"], isSplit, r.Priority)
		}
		if r.Type != "threshold" || r.Condition != "gte" || r.Threshold != 1 {
			t.Errorf("%q: want a threshold gte 1 rule", r.Name)
		}
		// The evaluator emits every 60 s; a window shorter than two ticks
		// could miss one and resolve the alert mid-incident.
		if r.EvalSeconds < 120 {
			t.Errorf("%q: evaluation interval %d s is under two evaluator ticks", r.Name, r.EvalSeconds)
		}
		if r.Enabled != (r.Event == EvServerOffline || r.Event == EvImageStale || r.Event == EvAgentOutdated) {
			t.Errorf("%q: enabled = %v; only server.offline, server.image.stale and server.agent.outdated start enabled", r.Name, r.Enabled)
		}
		if (r.Event == EvImageStale || r.Event == EvAgentOutdated) && r.Priority != P3 {
			t.Errorf("%q: %s is P3, got %s", r.Name, r.Event, r.Priority)
		}
		if !slices.Equal(r.NotificationIDs, []string{"887626ec-a696-4fe1-9ce0-699d3238db54"}) {
			t.Errorf("%q: notification channels %v", r.Name, r.NotificationIDs)
		}
		if !strings.Contains(r.Description, "https://lattice.appleby.cloud/") {
			t.Errorf("%q: description must link the Lattice page", r.Name)
		}
		if r.CooldownSeconds <= 0 {
			t.Errorf("%q: no cooldown", r.Name)
		}
	}
	for ev := range apiEventRules {
		if apiSeen[ev] != 1 {
			t.Errorf("%s: %d rules, want exactly 1", ev, apiSeen[ev])
		}
	}
	for _, ev := range ConditionEvents {
		want := split[ev]
		if want == nil {
			if len(seen[ev]) != 1 {
				t.Errorf("%s: %d rules, want exactly 1", ev, len(seen[ev]))
			}
			continue
		}
		got := slices.Clone(seen[ev])
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: rule priorities %v, want %v", ev, got, want)
		}
	}
}

func TestMetricsRange(t *testing.T) {
	for r, res := range map[string]string{"": "1m", "1h": "1m", "24h": "5m", "7d": "5m", "30d": "1h", "2y": "1h"} {
		if _, got, ok := MetricsRange(r); !ok || got != res {
			t.Errorf("MetricsRange(%q) = %q %v, want %q", r, got, ok, res)
		}
	}
	if _, _, ok := MetricsRange("3w"); ok {
		t.Error("unknown range accepted")
	}
}

func TestSnoozeUntil(t *testing.T) {
	tests := []struct {
		name    string
		body    snoozeBody
		wantErr bool
		want    time.Time
	}{
		{"minutes", snoozeBody{Event: EvDiskLow, Minutes: 60}, false, t0.Add(time.Hour)},
		{"until", snoozeBody{Event: EvDiskLow, Until: ptr(t0.Add(48 * time.Hour))}, false, t0.Add(48 * time.Hour)},
		{"both", snoozeBody{Event: EvDiskLow, Minutes: 5, Until: ptr(t0.Add(time.Hour))}, true, time.Time{}},
		{"neither", snoozeBody{Event: EvDiskLow}, true, time.Time{}},
		{"past", snoozeBody{Event: EvDiskLow, Until: ptr(t0.Add(-time.Hour))}, true, time.Time{}},
		{"too long", snoozeBody{Event: EvDiskLow, Minutes: 31 * 24 * 60}, true, time.Time{}},
		{"unknown event", snoozeBody{Event: "server.nope", Minutes: 5}, true, time.Time{}},
		{"worker event", snoozeBody{Event: EvWorkerRebootOverdue, Minutes: 5}, true, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.body.snoozeUntil(t0)
			if (err != nil) != tt.wantErr || (!tt.wantErr && !got.Equal(tt.want)) {
				t.Errorf("snoozeUntil = %v, %v; want %v (err %v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestWorkerUpdatesToRows(t *testing.T) {
	var u WorkerUpdates
	decode(t, `{"type":"worker_updates","payload":{"checked_at":"2026-12-21T12:00:00Z","check_ok":true,"check_error":null,"source":"apt",
		"pending":[{"id":"openssl","title":"openssl 3.0.13-0ubuntu3.4 → 3.0.13-0ubuntu3.5","classification":"security","severity":null,"reboot_required":false},
		           {"id":"openssl"},{"id":""},{"id":"curl:amd64","classification":"other","reboot_required":true}],
		"reboot_pending":true,"reboot_pending_since":"2026-12-20T06:12:40Z","last_upgrade_at":"2026-12-20T06:12:33Z"}}`, &u)
	source, pending, st := WorkerUpdatesToRows(u)
	if source != "apt" || len(pending) != 2 || pending[0].UpdateID != "openssl" || *pending[0].Classification != "security" ||
		pending[0].Severity != nil || !pending[1].RebootRequired {
		t.Errorf("source %q pending %+v", source, pending)
	}
	if !st.CheckOK || st.CheckError != nil || st.CheckedAt == nil || !st.RebootPending || st.RebootPendingSince == nil || st.LastUpgradeAt == nil {
		t.Errorf("status = %+v", st)
	}
	var failed WorkerUpdates
	decode(t, `{"type":"worker_updates","payload":{"check_ok":false,"check_error":"unsupported","pending":[]}}`, &failed)
	_, p2, st2 := WorkerUpdatesToRows(failed)
	if len(p2) != 0 || st2.CheckOK || st2.CheckError == nil || *st2.CheckError != "unsupported" || st2.CheckedAt != nil {
		t.Errorf("unsupported host: pending %v status %+v", p2, st2)
	}
}

func TestRollupSQL(t *testing.T) {
	for _, tbl := range query.MetricTables {
		for _, pair := range [][2]string{{"1m", "5m"}, {"5m", "1h"}} {
			q, err := query.RollupSQL(tbl, pair[0], pair[1])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(q, "WHERE resolution = '"+pair[0]+"'") || !strings.Contains(q, "'"+pair[1]+"'") ||
				!strings.Contains(q, "ON DUPLICATE KEY UPDATE") || strings.Count(q, "?") != 2 {
				t.Errorf("%s %v:\n%s", tbl.TableName(), pair, q)
			}
		}
	}
	if _, err := query.RollupSQL(query.MetricTables[0], "1h", "1d"); err == nil {
		t.Error("rollup into 1d accepted")
	}
}

func TestDropStartupOffline(t *testing.T) {
	conds := []Condition{{Event: EvServerOffline}, {Event: EvDiskLow}}
	if got := DropStartupOffline(conds, t0, t0.Add(time.Minute)); len(got) != 1 || got[0].Event != EvDiskLow {
		t.Errorf("in grace = %+v", got)
	}
	if got := DropStartupOffline(conds, t0, t0.Add(OfflineStartupGrace)); len(got) != 2 {
		t.Errorf("after grace = %+v", got)
	}
}
