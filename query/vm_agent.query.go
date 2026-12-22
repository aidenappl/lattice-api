package query

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aidenappl/lattice-api/db"
)

// Agent (API token) controls for VMs (APL-929).

// VMQuota is an API token's VM allowance. Totals are over the token's live
// (not destroyed) VMs. AllowedImages nil = any image.
type VMQuota struct {
	TokenID         int       `json:"token_id"`
	MaxVMs          int       `json:"max_vms"`
	MaxVCPU         int       `json:"max_vcpu"`
	MaxRAMMB        int64     `json:"max_ram_mb"`
	MaxDiskGB       int64     `json:"max_disk_gb"`
	AllowedImages   []string  `json:"allowed_images"`
	AllowOvercommit bool      `json:"allow_overcommit"`
	Default         bool      `json:"default"`
	UpdatedBy       *int      `json:"updated_by"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// DefaultVMQuota is what a token without a row gets.
func DefaultVMQuota(tokenID int) VMQuota {
	return VMQuota{TokenID: tokenID, MaxVMs: 1, MaxVCPU: 2, MaxRAMMB: 4096, MaxDiskGB: 40, Default: true}
}

func GetVMQuota(engine db.Queryable, tokenID int) (VMQuota, error) {
	q := VMQuota{TokenID: tokenID}
	var images []byte
	err := engine.QueryRow(`SELECT max_vms, max_vcpu, max_ram_mb, max_disk_gb, allowed_images, allow_overcommit, updated_by, updated_at
		FROM api_token_vm_quotas WHERE token_id = ?`, tokenID).Scan(&q.MaxVMs, &q.MaxVCPU, &q.MaxRAMMB, &q.MaxDiskGB,
		&images, &q.AllowOvercommit, &q.UpdatedBy, &q.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultVMQuota(tokenID), nil
	}
	if err != nil {
		return q, err
	}
	if len(images) > 0 && string(images) != "null" {
		if err := json.Unmarshal(images, &q.AllowedImages); err != nil {
			return q, err
		}
	}
	return q, nil
}

func UpsertVMQuota(engine db.Queryable, q VMQuota) error {
	var images any
	if q.AllowedImages != nil {
		b, err := json.Marshal(q.AllowedImages)
		if err != nil {
			return err
		}
		images = string(b)
	}
	_, err := engine.Exec(`INSERT INTO api_token_vm_quotas (token_id, max_vms, max_vcpu, max_ram_mb, max_disk_gb, allowed_images, allow_overcommit, updated_by)
		VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE max_vms = VALUES(max_vms), max_vcpu = VALUES(max_vcpu),
		max_ram_mb = VALUES(max_ram_mb), max_disk_gb = VALUES(max_disk_gb), allowed_images = VALUES(allowed_images),
		allow_overcommit = VALUES(allow_overcommit), updated_by = VALUES(updated_by)`,
		q.TokenID, q.MaxVMs, q.MaxVCPU, q.MaxRAMMB, q.MaxDiskGB, images, q.AllowOvercommit, q.UpdatedBy)
	return err
}

// VMUsage sums live VMs.
type VMUsage struct {
	VMs    int   `json:"vms"`
	VCPU   int   `json:"vcpu"`
	RAMMB  int64 `json:"ram_mb"`
	DiskGB int64 `json:"disk_gb"`
}

func vmUsage(engine db.Queryable, where string, arg any) (VMUsage, error) {
	var u VMUsage
	err := engine.QueryRow(`SELECT COUNT(*), COALESCE(SUM(vcpu),0), COALESCE(SUM(ram_mb),0), COALESCE(SUM(disk_gb),0)
		FROM vms WHERE status <> 'destroyed' AND `+where, arg).Scan(&u.VMs, &u.VCPU, &u.RAMMB, &u.DiskGB)
	return u, err
}

// TokenVMUsage is what a token's live VMs hold.
func TokenVMUsage(engine db.Queryable, tokenID int) (VMUsage, error) {
	return vmUsage(engine, "created_by_token_id = ?", tokenID)
}

// AgentServerUsage is what live token-created VMs hold on a server.
func AgentServerUsage(engine db.Queryable, serverID int) (VMUsage, error) {
	return vmUsage(engine, "created_by_token_id IS NOT NULL AND server_id = ?", serverID)
}

// LockAPIToken serialises a token's creates (quota counting). Call in a tx.
func LockAPIToken(tx db.Queryable, tokenID int) error {
	var id int
	err := tx.QueryRow("SELECT id FROM api_tokens WHERE id = ? FOR UPDATE", tokenID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func RecordVMAgentAttempt(engine db.Queryable, tokenID int, at time.Time) error {
	_, err := engine.Exec("INSERT INTO vm_agent_attempts (token_id, at) VALUES (?, ?)", tokenID, at)
	return err
}

// VMAgentAttemptsSince lists a token's attempt times at or after since, oldest first.
func VMAgentAttemptsSince(engine db.Queryable, tokenID int, since time.Time) ([]time.Time, error) {
	return times(engine, "SELECT at FROM vm_agent_attempts WHERE token_id = ? AND at >= ? ORDER BY at", tokenID, since)
}

func PurgeVMAgentAttempts(engine db.Queryable, before time.Time) error {
	_, err := engine.Exec("DELETE FROM vm_agent_attempts WHERE at < ?", before)
	return err
}

// AgentJoinFailuresSince lists failed_at of token-created VMs that failed
// before ever joining, at or after since, newest first.
func AgentJoinFailuresSince(engine db.Queryable, since time.Time) ([]time.Time, error) {
	return times(engine, `SELECT failed_at FROM vms WHERE created_by_token_id IS NOT NULL AND online_at IS NULL
		AND failed_at IS NOT NULL AND failed_at >= ? ORDER BY failed_at DESC`, since)
}

func times(engine db.Queryable, q string, args ...any) ([]time.Time, error) {
	rows, err := engine.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var t time.Time
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func SetServerAgentProvisioning(engine db.Queryable, serverID int, enabled bool) error {
	_, err := engine.Exec("UPDATE servers SET agent_provisioning_enabled = ? WHERE id = ? AND active = 1", enabled, serverID)
	return err
}
