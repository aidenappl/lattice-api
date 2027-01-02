package routers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// Host message ingest (APL-923). The conversions are pure so they can be
// tested without a database; HandleHostMessage does the writes.

func hostStr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// validHealthStatus maps an unknown status to "unknown" rather than storing
// whatever a newer agent sent.
func validHealthStatus(s string) string {
	switch s {
	case socket.HostHealthOK, socket.HostHealthWarn, socket.HostHealthCrit:
		return s
	}
	return socket.HostHealthUnknown
}

// HealthChecksFromHost converts a host_health payload. Checks without a key
// are dropped; a zero observed_at becomes now.
func HealthChecksFromHost(h socket.HostHealth, now time.Time) []structs.ServerHealthCheck {
	out := make([]structs.ServerHealthCheck, 0, len(h.Checks))
	for _, c := range h.Checks {
		key := strings.TrimSpace(c.Key)
		if key == "" {
			continue
		}
		at := c.ObservedAt
		if at.IsZero() {
			at = now
		}
		var summary *string
		if c.Summary != "" {
			s := truncate(c.Summary, 1024)
			summary = &s
		}
		out = append(out, structs.ServerHealthCheck{Key: truncate(key, 64), Status: validHealthStatus(c.Status),
			Summary: summary, Evidence: c.Evidence, ObservedAt: at})
	}
	return out
}

// historyState maps a Windows Update result to a stored state.
func historyState(result string) string {
	if strings.EqualFold(result, "succeeded") {
		return structs.UPDATE_STATE_INSTALLED
	}
	return structs.UPDATE_STATE_FAILED
}

// UpdatesFromHost converts a host_updates payload into pending rows, history
// rows and the status row.
func UpdatesFromHost(u socket.HostUpdates) (source string, pending, history []structs.ServerUpdate, status structs.ServerUpdateStatus) {
	source = strings.TrimSpace(u.Source)
	if source == "" {
		source = "windows_update"
	}
	for _, p := range u.Pending {
		if strings.TrimSpace(p.ID) == "" {
			continue
		}
		var size *int64
		if p.SizeBytes > 0 {
			s := p.SizeBytes
			size = &s
		}
		pending = append(pending, structs.ServerUpdate{UpdateID: truncate(p.ID, 128), Title: hostStr(p.Title),
			Classification: hostStr(p.Classification), Severity: hostStr(p.Severity), SizeBytes: size,
			ReleasedAt: p.ReleasedAt, RebootRequired: p.RebootRequired, State: structs.UPDATE_STATE_PENDING})
	}
	for _, h := range u.History {
		if strings.TrimSpace(h.ID) == "" || h.InstalledAt == nil {
			continue
		}
		history = append(history, structs.ServerUpdate{UpdateID: truncate(h.ID, 128), Title: hostStr(h.Title),
			State: historyState(h.Result), HResult: hostStr(h.HResult), InstalledAt: h.InstalledAt})
	}
	var reasons json.RawMessage
	if len(u.RebootReasons) > 0 {
		reasons, _ = json.Marshal(u.RebootReasons) // []string never fails
	}
	checked := u.CheckedAt
	status = structs.ServerUpdateStatus{CheckOK: u.CheckOK, CheckError: hostStr(truncate(u.CheckError, 1024)),
		RebootPending: u.RebootPending, RebootPendingSince: u.RebootPendingSince, RebootReasons: reasons,
		Licence: u.Licence, Defender: u.Defender}
	if !checked.IsZero() {
		status.CheckedAt = &checked
	}
	return source, pending, history, status
}

// VMsFromCapacity converts host_capacity's VM list. A VM is managed when it
// carries a lattice VM id (sent by the host, or parsed from Notes here).
func VMsFromCapacity(c socket.HostCapacity) []structs.ServerVM {
	out := make([]structs.ServerVM, 0, len(c.VMs))
	seen := map[string]bool{}
	for _, v := range c.VMs {
		id := strings.TrimSpace(v.HVID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		lvm := v.LatticeVMID
		if lvm == nil {
			lvm = ParseLatticeVMID(v.Notes)
		}
		out = append(out, structs.ServerVM{HVID: truncate(id, 64), Name: truncate(v.Name, 255), State: hostStr(v.State),
			VCPUs: v.VCPUs, StartupMB: v.StartupMB, AssignedMB: v.AssignedMB, LatticeVMID: lvm, Managed: lvm != nil,
			IPs: CleanObservedIPs(v.IPs), MACs: CleanObservedMACs(v.MACs)})
	}
	return out
}

// HandleHostMessage ingests one frame from a host. host_metrics stays in
// memory (and goes to admins on topic server:<id>); everything else is stored.
// ImagesFromCapacity converts host_capacity.images[] (APL-1017).
func ImagesFromCapacity(c socket.HostCapacity) []structs.ServerImage {
	out := make([]structs.ServerImage, 0, len(c.Images))
	for _, im := range c.Images {
		out = append(out, structs.ServerImage{Name: im.Name, Version: im.Version, OS: hostStr(im.OS), Path: hostStr(im.Path),
			SHA256: hostStr(im.SHA256), SizeBytes: im.SizeBytes, BuiltAt: im.BuiltAt})
	}
	return out
}

func (h *ServerHandler) HandleHostMessage(ctx context.Context, serverID int, msg socket.IncomingMessage) error {
	now := time.Now().UTC()
	switch msg.Type {
	case socket.MsgHostRegistration:
		var reg socket.HostRegistration
		if err := socket.DecodeHostPayload(msg, &reg); err != nil {
			return err
		}
		if err := query.RegisterServer(db.DB, serverID, query.ServerRegistration{
			Hostname: truncate(reg.Hostname, 255), OSFamily: truncate(reg.OSFamily, 32), OSVersion: truncate(reg.OSVersion, 128),
			Build: truncate(reg.Build, 64), UBR: reg.UBR, Edition: truncate(reg.Edition, 128), Hypervisor: truncate(reg.Hypervisor, 32),
			AgentVersion: truncate(reg.AgentVersion, 64), Capabilities: reg.Capabilities, WritableModules: reg.WritableModules,
		}); err != nil {
			return err
		}
		h.broadcastUpdated(serverID, "registration")

	case socket.MsgHostMetrics:
		var m socket.HostMetrics
		if err := socket.DecodeHostPayload(msg, &m); err != nil {
			return err
		}
		h.Live.Set(serverID, m)
		if h.Agg != nil {
			if done := h.Agg.Add(serverID, m, now); done != nil {
				writeMinute(ctx, *done)
			}
		}
		h.AdminHub.BroadcastFilteredJSON(map[string]any{"type": "server_metrics", "server_id": serverID, "payload": m},
			[]string{"server:" + strconv.Itoa(serverID)})

	case socket.MsgHostInventory:
		var raw json.RawMessage
		if err := socket.DecodeHostPayload(msg, &raw); err != nil {
			return err
		}
		if len(raw) == 0 || string(raw) == "null" {
			return errors.New("empty inventory")
		}
		if err := query.UpsertServerInventory(db.DB, serverID, raw, now); err != nil {
			return err
		}
		h.broadcastUpdated(serverID, "inventory")

	case socket.MsgHostHealth:
		var hh socket.HostHealth
		if err := socket.DecodeHostPayload(msg, &hh); err != nil {
			return err
		}
		if err := query.UpsertServerHealthChecks(db.DB, serverID, HealthChecksFromHost(hh, now)); err != nil {
			return err
		}
		h.broadcastUpdated(serverID, "health")

	case socket.MsgHostUpdates:
		var u socket.HostUpdates
		if err := socket.DecodeHostPayload(msg, &u); err != nil {
			return err
		}
		source, pending, history, status := UpdatesFromHost(u)
		if err := withTx(func(tx db.Queryable) error {
			if err := query.ReplaceServerUpdates(tx, serverID, source, pending, history); err != nil {
				return err
			}
			return query.UpsertServerUpdateStatus(tx, serverID, status)
		}); err != nil {
			return err
		}
		h.broadcastUpdated(serverID, "updates")

	case socket.MsgHostCapacity:
		var raw json.RawMessage
		if err := socket.DecodeHostPayload(msg, &raw); err != nil {
			return err
		}
		var c socket.HostCapacity
		if err := json.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("decode host_capacity: %w", err)
		}
		if err := withTx(func(tx db.Queryable) error {
			if err := query.UpsertServerCapacity(tx, serverID, raw, now); err != nil {
				return err
			}
			if err := query.ReplaceServerVMs(tx, serverID, VMsFromCapacity(c), now); err != nil {
				return err
			}
			if err := query.ReplaceServerImages(tx, serverID, ImagesFromCapacity(c), now); err != nil {
				return err
			}
			helper, version := MaintHelperFromCapacity(c)
			return query.SetServerMaintHelper(tx, serverID, helper, version)
		}); err != nil {
			return err
		}
		h.broadcastUpdated(serverID, "capacity")

	case socket.MsgHostJobStatus:
		var j socket.HostJobStatus
		if err := socket.DecodeHostPayload(msg, &j); err != nil {
			return err
		}
		// VM jobs (APL-930) drive their VM's status; every job status is
		// also logged.
		// Patch/rearm jobs (APL-931) go to their run; agent updates and
		// image builds (APL-1024) to their operation.
		opJob := (h.Ops != nil && h.Ops.OnJobStatus(j)) || (h.Tracked != nil && h.Tracked.OnJobStatus(ctx, serverID, j))
		if !opJob && h.VMs != nil {
			h.VMs.OnJobStatus(ctx, serverID, j)
		}
		level := logger.LevelInfo
		if j.Status == "failed" {
			level = logger.LevelWarn
		}
		logger.EventCtx(msg.Context(ctx), level, "server.job_status", "server", "host job status", logger.F{
			"server_id": serverID, "command_id": msg.CommandID, "job_id": j.JobID, "kind": j.Kind,
			"step": j.Step, "status": j.Status, "error": j.Error,
		})

	default:
		logger.WarnCtx(ctx, "server", "unknown host message type", logger.F{"server_id": serverID, "type": msg.Type})
	}
	return nil
}

func (h *ServerHandler) broadcastUpdated(serverID int, what string) {
	h.AdminHub.BroadcastJSON(map[string]any{"type": "server_updated", "server_id": serverID, "what": what})
}

// withTx runs fn in a transaction, committing on nil.
func withTx(fn func(tx db.Queryable) error) error {
	tx, err := db.BeginTx()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback() // the fn error is the one worth returning
		return err
	}
	return tx.Commit()
}
