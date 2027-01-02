package query

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/structs"
)

// Servers (APL-923): physical hosts running lattice-host. Every table here is
// from db/migrations/030_servers.sql.

var serverColumns = []string{
	"servers.id", "servers.name", "servers.hostname", "servers.os_family", "servers.os_version",
	"servers.build", "servers.ubr", "servers.edition", "servers.hypervisor", "servers.agent_version",
	"servers.capabilities", "servers.writable_modules", "servers.status", "servers.last_seen_at",
	"servers.cpu_overcommit_ratio", "servers.ram_reserve_mb", "servers.vm_storage_path", "servers.vm_vswitch",
	"servers.maintenance_until", "servers.agent_provisioning_enabled", "servers.agent_outdated_since",
	"servers.maint_helper", "servers.maint_helper_version", "servers.updated_at", "servers.created_at",
}

// rawJSON turns a scanned JSON column (nil for NULL) into a RawMessage that
// marshals as null when empty.
func rawJSON(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(append([]byte(nil), b...))
}

// jsonArg is a JSON column value: NULL for empty input.
func jsonArg(v json.RawMessage) any {
	if len(v) == 0 || string(v) == "null" {
		return nil
	}
	return string(v)
}

func scanServer(row scanner) (*structs.Server, error) {
	var s structs.Server
	var caps, writable []byte
	err := row.Scan(&s.ID, &s.Name, &s.Hostname, &s.OSFamily, &s.OSVersion, &s.Build, &s.UBR, &s.Edition,
		&s.Hypervisor, &s.AgentVersion, &caps, &writable, &s.Status, &s.LastSeenAt, &s.CPUOvercommitRatio,
		&s.RAMReserveMB, &s.VMStoragePath, &s.VMVSwitch, &s.MaintenanceUntil, &s.AgentProvisioningEnabled, &s.AgentOutdatedSince,
		&s.MaintHelper, &s.MaintHelperVersion, &s.UpdatedAt, &s.CreatedAt)
	if err != nil {
		return nil, err
	}
	s.Capabilities, s.WritableModules = rawJSON(caps), rawJSON(writable)
	return &s, nil
}

func serverExec(engine db.Queryable, b sq.Sqlizer) (int64, error) {
	qStr, args, err := b.ToSql()
	if err != nil {
		return 0, fmt.Errorf("failed to build sql query: %w", err)
	}
	res, err := engine.Exec(qStr, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to execute sql query: %w", err)
	}
	if id, err := res.LastInsertId(); err == nil && id > 0 {
		return id, nil
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListServers returns active servers, by name.
func ListServers(engine db.Queryable) ([]structs.Server, error) {
	qStr, args, err := sq.Select(serverColumns...).From("servers").
		Where(sq.Eq{"servers.active": true}).OrderBy("servers.name ASC").Limit(uint64(db.MAX_LIMIT)).ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build sql query: %w", err)
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to execute sql query: %w", err)
	}
	defer rows.Close()
	out := []structs.Server{}
	for rows.Next() {
		s, err := scanServer(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan server: %w", err)
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// GetServerByID returns an active server, or ErrNotFound.
func GetServerByID(engine db.Queryable, id int) (*structs.Server, error) {
	qStr, args, err := sq.Select(serverColumns...).From("servers").
		Where(sq.Eq{"servers.id": id, "servers.active": true}).ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build sql query: %w", err)
	}
	s, err := scanServer(engine.QueryRow(qStr, args...))
	if err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get server: %w", err)
	}
	return s, nil
}

// CreateServerRequest is what a join records about a new server.
type CreateServerRequest struct {
	Name, Hostname, OSFamily, OSVersion, Hypervisor, AgentVersion string
}

func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func CreateServer(engine db.Queryable, req CreateServerRequest) (int, error) {
	id, err := serverExec(engine, sq.Insert("servers").
		Columns("name", "hostname", "os_family", "os_version", "hypervisor", "agent_version").
		Values(req.Name, req.Hostname, nilIfEmpty(req.OSFamily), nilIfEmpty(req.OSVersion), nilIfEmpty(req.Hypervisor), nilIfEmpty(req.AgentVersion)))
	return int(id), err
}

// UpdateServerRequest is PATCH /admin/servers/{id}; nil fields are unchanged.
// An empty string clears vm_storage_path / vm_vswitch.
type UpdateServerRequest struct {
	Name               *string
	CPUOvercommitRatio *float64
	RAMReserveMB       *int
	VMStoragePath      *string
	VMVSwitch          *string
}

func UpdateServer(engine db.Queryable, id int, req UpdateServerRequest) error {
	q := sq.Update("servers").Where(sq.Eq{"id": id, "active": true})
	n := 0
	set := func(col string, v any) { q = q.Set(col, v); n++ }
	if req.Name != nil {
		set("name", *req.Name)
	}
	if req.CPUOvercommitRatio != nil {
		set("cpu_overcommit_ratio", *req.CPUOvercommitRatio)
	}
	if req.RAMReserveMB != nil {
		set("ram_reserve_mb", *req.RAMReserveMB)
	}
	if req.VMStoragePath != nil {
		set("vm_storage_path", nilIfEmpty(*req.VMStoragePath))
	}
	if req.VMVSwitch != nil {
		set("vm_vswitch", nilIfEmpty(*req.VMVSwitch))
	}
	if n == 0 {
		return ErrNoChanges
	}
	_, err := serverExec(engine, q)
	return err
}

// ServerRegistration is what host_registration updates.
type ServerRegistration struct {
	Hostname, OSFamily, OSVersion, Build, Edition, Hypervisor, AgentVersion string
	UBR                                                                     int
	Capabilities, WritableModules                                           []string
}

func RegisterServer(engine db.Queryable, id int, reg ServerRegistration) error {
	caps, _ := json.Marshal(nonNil(reg.Capabilities))
	writable, _ := json.Marshal(nonNil(reg.WritableModules))
	q := sq.Update("servers").Where(sq.Eq{"id": id}).
		Set("os_family", nilIfEmpty(reg.OSFamily)).Set("os_version", nilIfEmpty(reg.OSVersion)).
		Set("build", nilIfEmpty(reg.Build)).Set("ubr", reg.UBR).Set("edition", nilIfEmpty(reg.Edition)).
		Set("hypervisor", nilIfEmpty(reg.Hypervisor)).Set("agent_version", nilIfEmpty(reg.AgentVersion)).
		Set("capabilities", string(caps)).Set("writable_modules", string(writable)).
		Set("status", structs.SERVER_STATUS_ONLINE).Set("last_seen_at", sq.Expr("UTC_TIMESTAMP()"))
	if strings.TrimSpace(reg.Hostname) != "" {
		q = q.Set("hostname", reg.Hostname)
	}
	_, err := serverExec(engine, q)
	return err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// SetServerStatus marks a server online/offline and stamps last_seen_at.
func SetServerStatus(engine db.Queryable, id int, status string) error {
	_, err := serverExec(engine, sq.Update("servers").Where(sq.Eq{"id": id}).
		Set("status", status).Set("last_seen_at", sq.Expr("UTC_TIMESTAMP()")))
	return err
}

// DeleteServer soft-deletes a server and revokes its host tokens.
func DeleteServer(engine db.Queryable, id int) error {
	if _, err := serverExec(engine, sq.Update("servers").Where(sq.Eq{"id": id}).
		Set("active", false).Set("status", structs.SERVER_STATUS_OFFLINE)); err != nil {
		return err
	}
	_, err := serverExec(engine, sq.Update("host_tokens").Where(sq.Eq{"server_id": id, "active": true}).
		Set("active", false).Set("revoked_at", sq.Expr("UTC_TIMESTAMP()")))
	return err
}

// ---- Tokens ----

func CreateHostJoinToken(engine db.Queryable, hash string, createdBy *int, expiresAt time.Time) error {
	_, err := serverExec(engine, sq.Insert("host_join_tokens").Columns("token_hash", "created_by", "expires_at").
		Values(hash, createdBy, expiresAt.UTC()))
	return err
}

// ConsumeHostJoinToken marks an unused, unexpired join token used by
// serverID, atomically. It reports false when the token is unknown, used or
// expired.
func ConsumeHostJoinToken(engine db.Queryable, hash string, serverID int, now time.Time) (bool, error) {
	n, err := serverExec(engine, sq.Update("host_join_tokens").
		Set("used_at", now.UTC()).Set("server_id", serverID).
		Where(sq.Eq{"token_hash": hash, "used_at": nil}).Where(sq.Gt{"expires_at": now.UTC()}))
	return n == 1, err
}

// HostJoinTokenUsable reports whether hash names an unused, unexpired token,
// without consuming it.
func HostJoinTokenUsable(engine db.Queryable, hash string, now time.Time) (bool, error) {
	qStr, args, err := sq.Select("COUNT(*)").From("host_join_tokens").
		Where(sq.Eq{"token_hash": hash, "used_at": nil}).Where(sq.Gt{"expires_at": now.UTC()}).ToSql()
	if err != nil {
		return false, err
	}
	var n int
	if err := engine.QueryRow(qStr, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("failed to check join token: %w", err)
	}
	return n > 0, nil
}

func CreateHostToken(engine db.Queryable, serverID int, hash string) error {
	_, err := serverExec(engine, sq.Insert("host_tokens").Columns("server_id", "token_hash").Values(serverID, hash))
	return err
}

// GetActiveHostTokenByHash returns an active token whose server is active.
func GetActiveHostTokenByHash(engine db.Queryable, hash string) (*structs.HostToken, error) {
	qStr, args, err := sq.Select("host_tokens.id", "host_tokens.server_id", "host_tokens.token_hash",
		"host_tokens.active", "host_tokens.last_used_at", "host_tokens.created_at").
		From("host_tokens").Join("servers ON servers.id = host_tokens.server_id").
		Where(sq.Eq{"host_tokens.token_hash": hash, "host_tokens.active": true, "servers.active": true}).ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build sql query: %w", err)
	}
	var t structs.HostToken
	if err := engine.QueryRow(qStr, args...).Scan(&t.ID, &t.ServerID, &t.TokenHash, &t.Active, &t.LastUsedAt, &t.CreatedAt); err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get host token: %w", err)
	}
	return &t, nil
}

func TouchHostToken(engine db.Queryable, id int) error {
	_, err := serverExec(engine, sq.Update("host_tokens").Where(sq.Eq{"id": id}).Set("last_used_at", sq.Expr("UTC_TIMESTAMP()")))
	return err
}

// ---- Snapshots (inventory, capacity) ----

func upsertSnapshot(engine db.Queryable, table string, serverID int, data json.RawMessage, at time.Time) error {
	_, err := serverExec(engine, sq.Insert(table).Columns("server_id", "data", "collected_at").
		Values(serverID, string(data), at.UTC()).
		Suffix("ON DUPLICATE KEY UPDATE data = VALUES(data), collected_at = VALUES(collected_at)"))
	return err
}

func getSnapshot(engine db.Queryable, table string, serverID int) (*structs.ServerSnapshot, error) {
	qStr, args, err := sq.Select("server_id", "data", "collected_at").From(table).Where(sq.Eq{"server_id": serverID}).ToSql()
	if err != nil {
		return nil, err
	}
	var s structs.ServerSnapshot
	var data []byte
	if err := engine.QueryRow(qStr, args...).Scan(&s.ServerID, &data, &s.CollectedAt); err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to read %s: %w", table, err)
	}
	s.Data = rawJSON(data)
	return &s, nil
}

func UpsertServerInventory(engine db.Queryable, serverID int, data json.RawMessage, at time.Time) error {
	return upsertSnapshot(engine, "server_inventory", serverID, data, at)
}

func GetServerInventory(engine db.Queryable, serverID int) (*structs.ServerSnapshot, error) {
	return getSnapshot(engine, "server_inventory", serverID)
}

func UpsertServerCapacity(engine db.Queryable, serverID int, data json.RawMessage, at time.Time) error {
	return upsertSnapshot(engine, "server_capacity", serverID, data, at)
}

func GetServerCapacity(engine db.Queryable, serverID int) (*structs.ServerSnapshot, error) {
	return getSnapshot(engine, "server_capacity", serverID)
}

// ---- Health ----

func UpsertServerHealthChecks(engine db.Queryable, serverID int, checks []structs.ServerHealthCheck) error {
	if len(checks) == 0 {
		return nil
	}
	q := sq.Insert("server_health_checks").Columns("server_id", "check_key", "status", "summary", "evidence", "observed_at")
	for _, c := range checks {
		q = q.Values(serverID, c.Key, c.Status, c.Summary, jsonArg(c.Evidence), c.ObservedAt.UTC())
	}
	_, err := serverExec(engine, q.Suffix("ON DUPLICATE KEY UPDATE status = VALUES(status), summary = VALUES(summary), "+
		"evidence = VALUES(evidence), observed_at = VALUES(observed_at)"))
	return err
}

func ListServerHealthChecks(engine db.Queryable, serverID int) ([]structs.ServerHealthCheck, error) {
	qStr, args, err := sq.Select("check_key", "status", "summary", "evidence", "observed_at").
		From("server_health_checks").Where(sq.Eq{"server_id": serverID}).OrderBy("check_key").ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list health checks: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerHealthCheck{}
	for rows.Next() {
		var c structs.ServerHealthCheck
		var ev []byte
		if err := rows.Scan(&c.Key, &c.Status, &c.Summary, &ev, &c.ObservedAt); err != nil {
			return nil, err
		}
		c.Evidence = rawJSON(ev)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---- Updates ----

// ReplaceServerUpdates records one update report for a server: the pending set
// replaces the previous pending set; history rows are inserted once (keyed by
// update id + installed_at) as installed or failed.
func ReplaceServerUpdates(engine db.Queryable, serverID int, source string, pending, history []structs.ServerUpdate) error {
	firstSeen, err := pendingFirstSeen(engine, "server_id", serverID)
	if err != nil {
		return err
	}
	if _, err := serverExec(engine, sq.Delete("server_updates").
		Where(sq.Eq{"server_id": serverID, "state": structs.UPDATE_STATE_PENDING})); err != nil {
		return err
	}
	if len(pending) > 0 {
		now := time.Now().UTC()
		q := sq.Insert("server_updates").Columns("server_id", "source", "update_id", "title", "classification",
			"severity", "size_bytes", "released_at", "reboot_required", "state", "first_seen_at")
		for _, u := range pending {
			fs, ok := firstSeen[u.UpdateID]
			if !ok {
				fs = now
			}
			q = q.Values(serverID, source, u.UpdateID, u.Title, u.Classification, u.Severity, u.SizeBytes,
				u.ReleasedAt, u.RebootRequired, structs.UPDATE_STATE_PENDING, fs)
		}
		if _, err := serverExec(engine, q); err != nil {
			return err
		}
	}
	for _, h := range history {
		qStr, args, err := sq.Select("COUNT(*)").From("server_updates").
			Where(sq.Eq{"server_id": serverID, "update_id": h.UpdateID, "installed_at": h.InstalledAt}).
			Where(sq.NotEq{"state": structs.UPDATE_STATE_PENDING}).ToSql()
		if err != nil {
			return err
		}
		var n int
		if err := engine.QueryRow(qStr, args...).Scan(&n); err != nil {
			return fmt.Errorf("failed to check update history: %w", err)
		}
		if n > 0 {
			continue
		}
		if _, err := serverExec(engine, sq.Insert("server_updates").Columns("server_id", "source", "update_id", "title",
			"state", "hresult", "installed_at").
			Values(serverID, source, h.UpdateID, h.Title, h.State, h.HResult, h.InstalledAt)); err != nil {
			return err
		}
	}
	return nil
}

// ListServerUpdates returns a server's updates: pending first, then the most
// recent history.
func ListServerUpdates(engine db.Queryable, serverID int) ([]structs.ServerUpdate, error) {
	qStr, args, err := sq.Select("id", "server_id", "worker_id", "source", "update_id", "title", "classification",
		"severity", "size_bytes", "released_at", "reboot_required", "state", "hresult", "installed_at", "first_seen_at").
		From("server_updates").Where(sq.Eq{"server_id": serverID}).
		OrderBy("state = 'pending' DESC", "COALESCE(installed_at, first_seen_at) DESC").
		Limit(uint64(db.MAX_LIMIT)).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list updates: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerUpdate{}
	for rows.Next() {
		var u structs.ServerUpdate
		if err := rows.Scan(&u.ID, &u.ServerID, &u.WorkerID, &u.Source, &u.UpdateID, &u.Title, &u.Classification,
			&u.Severity, &u.SizeBytes, &u.ReleasedAt, &u.RebootRequired, &u.State, &u.HResult, &u.InstalledAt, &u.FirstSeenAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func UpsertServerUpdateStatus(engine db.Queryable, serverID int, st structs.ServerUpdateStatus) error {
	_, err := serverExec(engine, sq.Insert("server_update_status").Columns("server_id", "checked_at", "check_ok",
		"check_error", "reboot_pending", "reboot_pending_since", "reboot_reasons", "licence", "defender").
		Values(serverID, st.CheckedAt, st.CheckOK, st.CheckError, st.RebootPending, st.RebootPendingSince,
			jsonArg(st.RebootReasons), jsonArg(st.Licence), jsonArg(st.Defender)).
		Suffix("ON DUPLICATE KEY UPDATE checked_at = VALUES(checked_at), check_ok = VALUES(check_ok), "+
			"check_error = VALUES(check_error), reboot_pending = VALUES(reboot_pending), "+
			"reboot_pending_since = VALUES(reboot_pending_since), reboot_reasons = VALUES(reboot_reasons), "+
			"licence = VALUES(licence), defender = VALUES(defender)"))
	return err
}

func GetServerUpdateStatus(engine db.Queryable, serverID int) (*structs.ServerUpdateStatus, error) {
	qStr, args, err := sq.Select("server_id", "worker_id", "checked_at", "check_ok", "check_error", "reboot_pending",
		"reboot_pending_since", "reboot_reasons", "licence", "defender", "updated_at").
		From("server_update_status").Where(sq.Eq{"server_id": serverID}).ToSql()
	if err != nil {
		return nil, err
	}
	var s structs.ServerUpdateStatus
	var reasons, licence, defender []byte
	if err := engine.QueryRow(qStr, args...).Scan(&s.ServerID, &s.WorkerID, &s.CheckedAt, &s.CheckOK, &s.CheckError,
		&s.RebootPending, &s.RebootPendingSince, &reasons, &licence, &defender, &s.UpdatedAt); err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get update status: %w", err)
	}
	s.RebootReasons, s.Licence, s.Defender = rawJSON(reasons), rawJSON(licence), rawJSON(defender)
	return &s, nil
}

// ---- Observed VMs ----

// jsonList stores a string list as JSON, nil (NULL) when there is none.
func jsonList(l []string) any {
	if l == nil {
		return nil
	}
	b, err := json.Marshal(l)
	if err != nil {
		return nil
	}
	return string(b)
}

// stringList reads a JSON string list (nil for NULL or anything else).
func stringList(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	var l []string
	if json.Unmarshal(b, &l) != nil {
		return nil
	}
	return l
}

// ReplaceServerVMs replaces a server's observed VM list with vms.
func ReplaceServerVMs(engine db.Queryable, serverID int, vms []structs.ServerVM, at time.Time) error {
	if _, err := serverExec(engine, sq.Delete("server_vms_observed").Where(sq.Eq{"server_id": serverID})); err != nil {
		return err
	}
	if len(vms) == 0 {
		return nil
	}
	q := sq.Insert("server_vms_observed").Columns("server_id", "hv_id", "name", "state", "vcpus", "startup_mb",
		"assigned_mb", "lattice_vm_id", "managed", "ips", "macs", "observed_at")
	for _, v := range vms {
		q = q.Values(serverID, v.HVID, v.Name, v.State, v.VCPUs, v.StartupMB, v.AssignedMB, v.LatticeVMID, v.Managed,
			jsonList(v.IPs), jsonList(v.MACs), at.UTC())
	}
	_, err := serverExec(engine, q)
	return err
}

func ListServerVMs(engine db.Queryable, serverID int) ([]structs.ServerVM, error) {
	qStr, args, err := sq.Select("hv_id", "name", "state", "vcpus", "startup_mb", "assigned_mb", "lattice_vm_id",
		"managed", "ips", "macs", "observed_at").From("server_vms_observed").Where(sq.Eq{"server_id": serverID}).OrderBy("name").ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := engine.Query(qStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list vms: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerVM{}
	for rows.Next() {
		var v structs.ServerVM
		var ips, macs []byte
		if err := rows.Scan(&v.HVID, &v.Name, &v.State, &v.VCPUs, &v.StartupMB, &v.AssignedMB, &v.LatticeVMID,
			&v.Managed, &ips, &macs, &v.ObservedAt); err != nil {
			return nil, err
		}
		v.IPs, v.MACs = stringList(ips), stringList(macs)
		out = append(out, v)
	}
	return out, rows.Err()
}
