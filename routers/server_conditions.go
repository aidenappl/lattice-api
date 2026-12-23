package routers

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// Server alert conditions (APL-925). EvaluateServer is pure: it turns what is
// stored about one server into the conditions that hold right now. The
// evaluator loop emits one Monitor event (service lattice-host) per condition
// per minute while it holds; Monitor's threshold rules notify, and an alert
// resolves when its event stops. deploy/monitor-rules/server-alerts.json is
// the rule catalogue and must list every event here (TestRuleCatalogue).

// Alert priorities, carried as data.priority so one event can feed a P1 and
// a P2 rule (licence, WHEA, wear).
const (
	P1 = "P1"
	P2 = "P2"
	P3 = "P3"
)

// Condition events. Each has at least one rule in the catalogue.
const (
	EvServerOffline          = "server.offline"
	EvServiceDown            = "server.service.down"
	EvDiskUnhealthy          = "server.disk.unhealthy"
	EvVMUnexpectedOff        = "vm.unexpected_off"
	EvLicenceExpiring        = "server.licence.expiring"
	EvUpdateCriticalOverdue  = "server.update.critical_overdue"
	EvUpdateInstallFailed    = "server.update.install_failed"
	EvDiskLow                = "server.disk.low"
	EvEventCritical          = "server.event.critical"
	EvCPUContention          = "server.cpu.contention"
	EvMemoryLow              = "server.memory.low"
	EvDiskLatency            = "server.disk.latency"
	EvDiskTemperature        = "server.disk.temperature"
	EvHardwareWHEA           = "server.hardware.whea"
	EvNICDegraded            = "server.nic.degraded"
	EvDiskWear               = "server.disk.wear"
	EvUpdateSecurityOverdue  = "server.update.security_overdue"
	EvUpdatePatchMissed      = "server.update.patch_missed"
	EvRebootOverdue          = "server.reboot.overdue"
	EvUpdateCheckStale       = "server.update.check_stale"
	EvDefenderStale          = "server.defender.stale"
	EvCapacityLow            = "server.capacity.low"
	EvStorageOverprovisioned = "server.storage.overprovisioned"
	EvCheckpointStale        = "server.checkpoint.stale"
	EvTimeDrift              = "server.time.drift"
	EvForecastDiskFull       = "server.forecast.disk_full"
	EvAgentOverbudget        = "server.agent.overbudget"
	EvWorkerSecurityOverdue  = "worker.update.security_overdue"
	EvWorkerRebootOverdue    = "worker.reboot.overdue"
	EvImageStale             = "server.image.stale"
	EvAgentOutdated          = "server.agent.outdated"
)

// ConditionEvents is every event the evaluator can emit.
var ConditionEvents = []string{
	EvServerOffline, EvServiceDown, EvDiskUnhealthy, EvVMUnexpectedOff, EvLicenceExpiring, EvUpdateCriticalOverdue,
	EvUpdateInstallFailed, EvDiskLow, EvEventCritical, EvCPUContention, EvMemoryLow, EvDiskLatency, EvDiskTemperature,
	EvHardwareWHEA, EvNICDegraded, EvDiskWear, EvUpdateSecurityOverdue, EvUpdatePatchMissed, EvRebootOverdue,
	EvUpdateCheckStale, EvDefenderStale, EvCapacityLow, EvStorageOverprovisioned, EvCheckpointStale, EvTimeDrift,
	EvForecastDiskFull, EvAgentOverbudget, EvWorkerSecurityOverdue, EvWorkerRebootOverdue, EvImageStale,
	EvAgentOutdated,
}

// Thresholds. Named so the rule descriptions and AGENTS.md can cite them.
const (
	OfflineAfter          = 2 * time.Minute
	LicenceWarnDays       = 30
	LicenceCritDays       = 7
	CriticalOverdueAfter  = 7 * 24 * time.Hour
	SecurityOverdueAfter  = 14 * 24 * time.Hour
	PatchMissedAfter      = 35 * 24 * time.Hour
	RebootOverdueAfter    = 7 * 24 * time.Hour
	InstallFailedWithin   = 7 * 24 * time.Hour
	UpdateCheckStaleAfter = 24 * time.Hour
	DefenderStaleHours    = 72
	DiskLowFreePct        = 10
	DiskFullForecastDays  = 14
	CPUWaitPerDispatchNs  = 50_000 // 50 µs average over the window
	CPURunPctHigh         = 90
	DiskLatencyMs         = 25
	MemoryLowMinMB        = 2048
	MemoryLowPct          = 5
	DiskTemperatureC      = 55
	DiskWearWarnPct       = 80
	DiskWearCritPct       = 90
	AgentCPUBudgetPct     = 5
	AgentRSSBudgetMB      = 300
	RecentWindowMinRows   = 5 // 1-minute rows needed before a rate condition holds
	CapacityLowMinMemMB   = 4096
	CapacityLowMinVCPUs   = 2
	// ImageStaleAfter: the newest build of a golden image is older than
	// this (APL-1017). Emitted at most once a day per server and image.
	ImageStaleAfter    = 35 * 24 * time.Hour
	ImageStaleInterval = 24 * time.Hour
)

// Condition is one alert that holds now.
type Condition struct {
	Event    string         `json:"event"`
	Priority string         `json:"priority"`
	Message  string         `json:"message"`
	Fields   map[string]any `json:"fields,omitempty"`
}

// ConditionInput is everything stored about one server.
type ConditionInput struct {
	Server       structs.Server
	Connected    bool
	Now          time.Time
	Live         *ServerLiveSample
	Recent       []structs.ServerMetricRow // last ~10 1-minute rows
	Health       []structs.ServerHealthCheck
	UpdateStatus *structs.ServerUpdateStatus
	Updates      []structs.ServerUpdate
	Capacity     *ServerCapacitySummary
	VMs          []structs.ServerVM
	Volumes      []VolumeForecast
	Images       []structs.ServerImage
	ImagesInUse  map[string]int // Lattice VMs (not destroyed) per image name
	AgentLatest  string         // latest lattice-host release, "" when unresolved (APL-1024)
}

func cond(ev, prio, msg string, fields map[string]any) Condition {
	return Condition{Event: ev, Priority: prio, Message: msg, Fields: fields}
}

func daysAgo(now time.Time, t time.Time) float64 { return now.Sub(t).Hours() / 24 }

// updateAge is how long a pending update has been outstanding: from its
// release when the host knows it, else from when Lattice first saw it.
func updateAge(u structs.ServerUpdate, now time.Time) time.Duration {
	if u.ReleasedAt != nil && !u.ReleasedAt.IsZero() && u.ReleasedAt.Before(u.FirstSeenAt) {
		return now.Sub(*u.ReleasedAt)
	}
	return now.Sub(u.FirstSeenAt)
}

func lc(p *string) string {
	if p == nil {
		return ""
	}
	return strings.ToLower(*p)
}

func isCritical(u structs.ServerUpdate) bool {
	return strings.Contains(lc(u.Classification), "critical") || lc(u.Severity) == "critical"
}

func isSecurity(u structs.ServerUpdate) bool {
	return strings.Contains(lc(u.Classification), "security")
}

// reliabilityDisk is one entry of disk.reliability's evidence.
type reliabilityDisk struct {
	Name                   string   `json:"name"`
	Wear                   *float64 `json:"wear"`
	Temperature            *float64 `json:"temperature"`
	TemperatureMax         *float64 `json:"temperature_max"`
	ReadErrorsUncorrected  *float64 `json:"read_errors_uncorrected"`
	WriteErrorsUncorrected *float64 `json:"write_errors_uncorrected"`
}

func fv(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// avgRecent averages f over the recent rows, false with too few rows.
func avgRecent(rows []structs.ServerMetricRow, f func(structs.ServerMetricRow) float64) (float64, bool) {
	if len(rows) < RecentWindowMinRows {
		return 0, false
	}
	var s float64
	for _, r := range rows {
		s += f(r)
	}
	return s / float64(len(rows)), true
}

// EvaluateServer returns the conditions that hold for one server, sorted by
// event. A server in maintenance, or offline, gets at most server.offline:
// everything else stored about an offline host is stale.
func EvaluateServer(in ConditionInput) []Condition {
	now := in.Now
	s := in.Server
	if s.MaintenanceUntil != nil && s.MaintenanceUntil.After(now) {
		return nil
	}
	base := func(extra map[string]any) map[string]any {
		f := map[string]any{"server_id": s.ID, "server_name": s.Name, "hostname": s.Hostname}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	if !in.Connected {
		if s.LastSeenAt != nil && now.Sub(*s.LastSeenAt) > OfflineAfter {
			return []Condition{cond(EvServerOffline, P1,
				fmt.Sprintf("%s has not been connected since %s", s.Name, s.LastSeenAt.UTC().Format(time.RFC3339)),
				base(map[string]any{"last_seen_at": s.LastSeenAt.UTC(), "offline_minutes": int(now.Sub(*s.LastSeenAt).Minutes())}))}
		}
		return nil
	}

	var out []Condition
	add := func(ev, prio, msg string, extra map[string]any) { out = append(out, cond(ev, prio, msg, base(extra))) }

	health := map[string]structs.ServerHealthCheck{}
	for _, h := range in.Health {
		health[h.Key] = h
	}
	summary := func(h structs.ServerHealthCheck) string {
		if h.Summary != nil {
			return *h.Summary
		}
		return h.Status
	}
	healthIs := func(key string, statuses ...string) (structs.ServerHealthCheck, bool) {
		h, ok := health[key]
		if !ok {
			return h, false
		}
		for _, st := range statuses {
			if h.Status == st {
				return h, true
			}
		}
		return h, false
	}
	crit, warn := socket.HostHealthCrit, socket.HostHealthWarn

	// ---- health checks ----
	if h, ok := healthIs("hyperv.services", crit); ok {
		add(EvServiceDown, P1, "Hyper-V services: "+summary(h), map[string]any{"check": h.Key})
	}
	diskBad := false
	if h, ok := healthIs("disk.health", crit); ok {
		diskBad = true
		add(EvDiskUnhealthy, P1, "Physical disk health: "+summary(h), map[string]any{"check": h.Key})
	}
	if h, ok := health["disk.reliability"]; ok && len(h.Evidence) > 0 {
		var ev struct {
			Disks []reliabilityDisk `json:"disks"`
		}
		if json.Unmarshal(h.Evidence, &ev) == nil {
			for _, d := range ev.Disks {
				if errs := fv(d.ReadErrorsUncorrected) + fv(d.WriteErrorsUncorrected); errs > 0 && !diskBad {
					diskBad = true
					add(EvDiskUnhealthy, P1, fmt.Sprintf("%s: %.0f uncorrected read/write errors", d.Name, errs), map[string]any{"disk": d.Name, "uncorrected_errors": errs})
				}
				limit := float64(DiskTemperatureC)
				if d.TemperatureMax != nil && *d.TemperatureMax > 0 {
					limit = min(limit, *d.TemperatureMax-5)
				}
				if t := fv(d.Temperature); t > 0 && t >= limit {
					add(EvDiskTemperature, P2, fmt.Sprintf("%s at %.0f°C (limit %.0f°C)", d.Name, t, limit), map[string]any{"disk": d.Name, "temperature_c": t})
				}
				if w := fv(d.Wear); w >= DiskWearCritPct {
					add(EvDiskWear, P2, fmt.Sprintf("%s is %.0f%% worn", d.Name, w), map[string]any{"disk": d.Name, "wear_pct": w})
				} else if w >= DiskWearWarnPct {
					add(EvDiskWear, P3, fmt.Sprintf("%s is %.0f%% worn", d.Name, w), map[string]any{"disk": d.Name, "wear_pct": w})
				}
			}
		}
	}
	if h, ok := healthIs("hardware.whea", crit); ok {
		add(EvHardwareWHEA, P1, "WHEA: "+summary(h), map[string]any{"check": h.Key})
	} else if h, ok := healthIs("hardware.whea", warn); ok {
		add(EvHardwareWHEA, P2, "WHEA: "+summary(h), map[string]any{"check": h.Key})
	}
	for _, key := range []string{"os.unexpected_shutdown", "disk.ntfs_events", "vss.writers", "certs.expiring"} {
		if h, ok := healthIs(key, crit); ok {
			add(EvEventCritical, P2, key+": "+summary(h), map[string]any{"check": key})
		}
	}
	if h, ok := healthIs("storage.overprovisioning", warn, crit); ok {
		add(EvStorageOverprovisioned, P3, summary(h), map[string]any{"check": h.Key})
	}
	if h, ok := healthIs("checkpoints.age", warn, crit); ok {
		add(EvCheckpointStale, P3, summary(h), map[string]any{"check": h.Key})
	}
	if h, ok := healthIs("time.drift", warn, crit); ok {
		add(EvTimeDrift, P3, summary(h), map[string]any{"check": h.Key})
	}

	// ---- VMs ----
	for _, v := range in.VMs {
		if v.Managed && !strings.EqualFold(derefStr(v.State), "running") {
			add(EvVMUnexpectedOff, P1, fmt.Sprintf("Lattice VM %s is %s", v.Name, derefOr(v.State, "unknown")),
				map[string]any{"vm": v.Name, "hv_id": v.HVID, "lattice_vm_id": v.LatticeVMID, "state": derefStr(v.State)})
		}
	}

	// ---- live and recent metrics ----
	if in.Live != nil {
		m := in.Live.Metrics
		if total := m.Memory.TotalMB; total > 0 {
			floor := max(int64(MemoryLowMinMB), total*MemoryLowPct/100)
			if m.Memory.AvailableMB < floor {
				add(EvMemoryLow, P2, fmt.Sprintf("%d MB available of %d MB", m.Memory.AvailableMB, total),
					map[string]any{"available_mb": m.Memory.AvailableMB, "total_mb": total})
			}
		}
		for _, n := range m.NICs {
			if !n.LinkUp {
				add(EvNICDegraded, P2, n.Name+" link is down", map[string]any{"nic": n.Name})
			}
		}
	}
	if w, ok := avgRecent(in.Recent, func(r structs.ServerMetricRow) float64 { return r.CPUWaitNs }); ok && w > CPUWaitPerDispatchNs {
		add(EvCPUContention, P2, fmt.Sprintf("CPU wait per dispatch %.0f µs (10 min average)", w/1000), map[string]any{"wait_per_dispatch_ns": w})
	} else if r, ok := avgRecent(in.Recent, func(r structs.ServerMetricRow) float64 { return r.CPURunPct }); ok && r > CPURunPctHigh {
		add(EvCPUContention, P2, fmt.Sprintf("logical processors %.0f%% busy (10 min average)", r), map[string]any{"total_run_pct": r})
	}
	if l, ok := avgRecent(in.Recent, func(r structs.ServerMetricRow) float64 { return r.DiskLatencyMs }); ok && l > DiskLatencyMs {
		add(EvDiskLatency, P2, fmt.Sprintf("worst disk latency %.0f ms (10 min average)", l), map[string]any{"latency_ms": l})
	}
	agentCPU, okC := avgRecent(in.Recent, func(r structs.ServerMetricRow) float64 { return r.AgentCPUPct })
	agentRSS, okR := avgRecent(in.Recent, func(r structs.ServerMetricRow) float64 { return r.AgentRSSMB })
	if (okC && agentCPU > AgentCPUBudgetPct) || (okR && agentRSS > AgentRSSBudgetMB) {
		add(EvAgentOverbudget, P3, fmt.Sprintf("lattice-host using %.1f%% CPU, %.0f MB", agentCPU, agentRSS),
			map[string]any{"agent_cpu_pct": agentCPU, "agent_rss_mb": agentRSS})
	}

	// ---- volumes ----
	for _, v := range in.Volumes {
		if v.TotalBytes > 0 && v.FreePct < DiskLowFreePct {
			add(EvDiskLow, P2, fmt.Sprintf("%s has %.1f%% free", v.Path, v.FreePct), map[string]any{"volume": v.Path, "free_pct": v.FreePct, "free_bytes": v.FreeBytes})
		}
		if v.DaysToFull != nil && *v.DaysToFull < DiskFullForecastDays {
			add(EvForecastDiskFull, P3, fmt.Sprintf("%s full in about %.0f days at the current rate", v.Path, *v.DaysToFull),
				map[string]any{"volume": v.Path, "days_to_full": *v.DaysToFull})
		}
	}

	// ---- capacity ----
	if c := in.Capacity; c != nil && (c.VCPUFree < CapacityLowMinVCPUs || c.MemoryAllocatableMB < CapacityLowMinMemMB) {
		add(EvCapacityLow, P3, fmt.Sprintf("%d vCPU and %d MB left to allocate", c.VCPUFree, c.MemoryAllocatableMB),
			map[string]any{"vcpu_free": c.VCPUFree, "memory_allocatable_mb": c.MemoryAllocatableMB})
	}

	// ---- updates, reboot, licence, Defender ----
	var oldestCrit, oldestSec time.Duration
	var critN, secN int
	var lastInstalled *time.Time
	var recentFailed []string
	for _, u := range in.Updates {
		switch u.State {
		case structs.UPDATE_STATE_PENDING:
			age := updateAge(u, now)
			if isCritical(u) {
				critN++
				oldestCrit = max(oldestCrit, age)
			}
			if isSecurity(u) {
				secN++
				oldestSec = max(oldestSec, age)
			}
		case structs.UPDATE_STATE_INSTALLED:
			if u.InstalledAt != nil && (lastInstalled == nil || u.InstalledAt.After(*lastInstalled)) {
				lastInstalled = u.InstalledAt
			}
		case structs.UPDATE_STATE_FAILED:
			if u.InstalledAt != nil && now.Sub(*u.InstalledAt) < InstallFailedWithin {
				recentFailed = append(recentFailed, u.UpdateID)
			}
		}
	}
	pendingAny := false
	for _, u := range in.Updates {
		if u.State == structs.UPDATE_STATE_PENDING {
			pendingAny = true
			break
		}
	}
	if oldestCrit > CriticalOverdueAfter {
		add(EvUpdateCriticalOverdue, P2, fmt.Sprintf("%d critical updates pending, oldest %.0f days", critN, oldestCrit.Hours()/24),
			map[string]any{"count": critN, "oldest_days": oldestCrit.Hours() / 24})
	}
	if oldestSec > SecurityOverdueAfter {
		add(EvUpdateSecurityOverdue, P3, fmt.Sprintf("%d security updates pending, oldest %.0f days", secN, oldestSec.Hours()/24),
			map[string]any{"count": secN, "oldest_days": oldestSec.Hours() / 24})
	}
	if len(recentFailed) > 0 {
		add(EvUpdateInstallFailed, P2, "failed to install: "+strings.Join(recentFailed, ", "), map[string]any{"updates": recentFailed})
	}
	if pendingAny && lastInstalled != nil && now.Sub(*lastInstalled) > PatchMissedAfter {
		add(EvUpdatePatchMissed, P3, fmt.Sprintf("no update installed for %.0f days", daysAgo(now, *lastInstalled)),
			map[string]any{"last_installed_at": lastInstalled.UTC()})
	}
	if st := in.UpdateStatus; st != nil {
		if st.RebootPending && st.RebootPendingSince != nil && now.Sub(*st.RebootPendingSince) > RebootOverdueAfter {
			add(EvRebootOverdue, P3, fmt.Sprintf("reboot pending for %.0f days", daysAgo(now, *st.RebootPendingSince)),
				map[string]any{"reboot_pending_since": st.RebootPendingSince.UTC()})
		}
		if st.CheckedAt == nil || now.Sub(*st.CheckedAt) > UpdateCheckStaleAfter {
			add(EvUpdateCheckStale, P3, "no successful Windows Update check in 24 hours", map[string]any{"checked_at": st.CheckedAt})
		} else if !st.CheckOK {
			add(EvUpdateCheckStale, P3, "Windows Update check failed: "+derefOr(st.CheckError, "unknown error"), map[string]any{"check_error": derefStr(st.CheckError)})
		}
		var lic struct {
			Name            string     `json:"name"`
			ExpiresAt       *time.Time `json:"expires_at"`
			RearmsRemaining *int       `json:"rearms_remaining"`
		}
		if len(st.Licence) > 0 && json.Unmarshal(st.Licence, &lic) == nil && lic.ExpiresAt != nil {
			left := lic.ExpiresAt.Sub(now).Hours() / 24
			fields := map[string]any{"expires_at": lic.ExpiresAt.UTC(), "days_left": left, "rearms_remaining": lic.RearmsRemaining}
			msg := fmt.Sprintf("licence expires in %.0f days (%s)", left, lic.ExpiresAt.UTC().Format("2006-01-02"))
			if left < LicenceCritDays {
				add(EvLicenceExpiring, P1, msg, fields)
			} else if left < LicenceWarnDays {
				add(EvLicenceExpiring, P2, msg, fields)
			}
		}
		var def struct {
			Enabled             bool    `json:"enabled"`
			DefinitionsAgeHours float64 `json:"definitions_age_hours"`
		}
		if len(st.Defender) > 0 && json.Unmarshal(st.Defender, &def) == nil {
			if !def.Enabled {
				add(EvDefenderStale, P3, "Defender is disabled", map[string]any{"enabled": false})
			} else if def.DefinitionsAgeHours > DefenderStaleHours {
				add(EvDefenderStale, P3, fmt.Sprintf("Defender definitions are %.0f hours old", def.DefinitionsAgeHours),
					map[string]any{"definitions_age_hours": def.DefinitionsAgeHours})
			}
		}
	}

	out = append(out, StaleImages(in.Images, in.ImagesInUse, now, base)...)
	out = append(out, OutdatedAgent(s, in.AgentLatest, now, base)...)

	sort.SliceStable(out, func(i, j int) bool { return out[i].Event < out[j].Event })
	return out
}

// StaleImages: one server.image.stale (P3) per image name whose newest build
// (built_at) is older than ImageStaleAfter. Images without built_at are not
// judged. vms_using says whether Lattice VMs run on it.
func StaleImages(imgs []structs.ServerImage, inUse map[string]int, now time.Time, base func(map[string]any) map[string]any) []Condition {
	newest := map[string]structs.ServerImage{}
	var names []string
	for _, im := range imgs {
		if im.BuiltAt == nil {
			continue
		}
		cur, ok := newest[im.Name]
		if !ok {
			names = append(names, im.Name)
		}
		if !ok || im.BuiltAt.After(*cur.BuiltAt) {
			newest[im.Name] = im
		}
	}
	sort.Strings(names)
	var out []Condition
	for _, n := range names {
		im := newest[n]
		age := now.Sub(*im.BuiltAt)
		if age <= ImageStaleAfter {
			continue
		}
		days := int(age.Hours() / 24)
		out = append(out, cond(EvImageStale, P3,
			fmt.Sprintf("golden image %s: newest build %s is %d days old", n, im.Version, days),
			base(map[string]any{"image": n, "version": im.Version, "built_at": im.BuiltAt.UTC(), "age_days": days,
				"vms_using": inUse[n]})))
	}
	return out
}

// OutdatedAgent: server.agent.outdated (P3) once the agent has been behind
// the latest lattice-host release for AgentOutdatedAfter
// (servers.agent_outdated_since, kept by the alert loop). Nothing while the
// latest release is unresolved or the agent version is not vX.Y.Z.
func OutdatedAgent(s structs.Server, latest string, now time.Time, base func(map[string]any) map[string]any) []Condition {
	if s.AgentOutdatedSince == nil || !AgentOutdated(s.AgentVersion, latest) {
		return nil
	}
	behind := now.Sub(*s.AgentOutdatedSince)
	if behind <= AgentOutdatedAfter {
		return nil
	}
	days := int(behind.Hours() / 24)
	return []Condition{cond(EvAgentOutdated, P3,
		fmt.Sprintf("%s runs lattice-host %s; %s has been out for %d days", s.Name, *s.AgentVersion, latest, days),
		base(map[string]any{"agent_version": *s.AgentVersion, "latest_version": latest,
			"outdated_since": s.AgentOutdatedSince.UTC(), "outdated_days": days}))}
}

// dailyEvents are emitted at most once per ImageStaleInterval per key.
var dailyEvents = map[string]bool{EvImageStale: true, EvAgentOutdated: true}

// DueDaily drops server.image.stale and server.agent.outdated conditions
// already emitted for the same server (and image) within
// ImageStaleInterval. It returns the conditions to send and the keys to
// record once they were sent.
func DueDaily(conds []Condition, last map[string]time.Time, now time.Time) ([]Condition, []string) {
	out := conds[:0:0]
	var keys []string
	for _, c := range conds {
		if !dailyEvents[c.Event] {
			out = append(out, c)
			continue
		}
		key := fmt.Sprintf("%v/%v", c.Fields["server_id"], c.Fields["image"])
		if c.Event == EvAgentOutdated {
			key = fmt.Sprintf("%v/agent:outdated", c.Fields["server_id"]) // image names have no ':'
		}
		if t, ok := last[key]; ok && now.Sub(t) < ImageStaleInterval {
			continue
		}
		out = append(out, c)
		keys = append(keys, key)
	}
	return out, keys
}

// EvaluateWorkers returns the worker update conditions.
func EvaluateWorkers(summaries []query.WorkerUpdateSummary, now time.Time) []Condition {
	var out []Condition
	for _, w := range summaries {
		f := func(extra map[string]any) map[string]any {
			m := map[string]any{"worker_id": w.WorkerID, "worker_name": w.WorkerName}
			for k, v := range extra {
				m[k] = v
			}
			return m
		}
		if w.OldestSecurityPending != nil && now.Sub(*w.OldestSecurityPending) > SecurityOverdueAfter {
			out = append(out, cond(EvWorkerSecurityOverdue, P3,
				fmt.Sprintf("%s: %d security updates pending, oldest %.0f days", w.WorkerName, w.SecurityPending, daysAgo(now, *w.OldestSecurityPending)),
				f(map[string]any{"count": w.SecurityPending, "oldest_since": w.OldestSecurityPending.UTC()})))
		}
		if w.RebootPending && w.RebootPendingSince != nil && now.Sub(*w.RebootPendingSince) > RebootOverdueAfter {
			out = append(out, cond(EvWorkerRebootOverdue, P3,
				fmt.Sprintf("%s: reboot pending for %.0f days", w.WorkerName, daysAgo(now, *w.RebootPendingSince)),
				f(map[string]any{"reboot_pending_since": w.RebootPendingSince.UTC()})))
		}
	}
	return out
}

// FilterSnoozed drops conditions whose event is snoozed for their server or
// worker. keys are "server:<id>/<event>" and "worker:<id>/<event>".
func FilterSnoozed(conds []Condition, snoozed map[string]bool) []Condition {
	if len(snoozed) == 0 {
		return conds
	}
	out := conds[:0:0]
	for _, c := range conds {
		var key string
		if id, ok := c.Fields["server_id"]; ok {
			key = fmt.Sprintf("server:%v/%s", id, c.Event)
		} else if id, ok := c.Fields["worker_id"]; ok {
			key = fmt.Sprintf("worker:%v/%s", id, c.Event)
		}
		if !snoozed[key] {
			out = append(out, c)
		}
	}
	return out
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefOr(p *string, def string) string {
	if p == nil || *p == "" {
		return def
	}
	return *p
}
