package routers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/gorilla/mux"
)

// Agent VM controls a person sets (APL-929). Every write here is
// RequireSessionAdmin in main.go: no API token, so no agent and no MCP tool
// can widen its own allowance.

// AgentProvisioningView is GET/PUT /admin/settings/vm-agent-provisioning.
type AgentProvisioningView struct {
	Enabled     bool       `json:"enabled"`
	HostShare   float64    `json:"host_share"`
	CircuitOpen bool       `json:"circuit_open"`
	CircuitTill *string    `json:"circuit_until,omitempty"`
	Limits      agentLimit `json:"limits"`
}

type agentLimit struct {
	CreatesPerHour  int `json:"creates_per_hour"`
	CircuitFailures int `json:"circuit_failures"`
	CircuitWindowS  int `json:"circuit_window_s"`
}

// AgentGuardControls is the guard in use (set in init.go), read for the
// circuit state.
var AgentGuardControls *AgentControls

func agentProvisioningView(r *http.Request) (*AgentProvisioningView, error) {
	st, err := LoadAgentSettings(db.DB)
	if err != nil {
		return nil, err
	}
	v := &AgentProvisioningView{Enabled: st.Enabled, HostShare: st.HostShare,
		Limits: agentLimit{AgentCreatesPerHour, AgentCircuitFailures, int(AgentCircuitWindow.Seconds())}}
	if AgentGuardControls != nil {
		until, open, err := AgentGuardControls.CircuitOpen(r.Context(), db.DB)
		if err != nil {
			return nil, err
		}
		v.CircuitOpen = open
		if open {
			u := until.UTC().Format("2006-01-02T15:04:05Z")
			v.CircuitTill = &u
		}
	}
	return v, nil
}

// HandleGetAgentProvisioning GET /admin/settings/vm-agent-provisioning (admin).
func HandleGetAgentProvisioning(w http.ResponseWriter, r *http.Request) {
	v, err := agentProvisioningView(r)
	if err != nil {
		responder.QueryError(w, err, "failed to read agent provisioning settings")
		return
	}
	responder.New(w, v)
}

// HandleSetAgentProvisioning PUT /admin/settings/vm-agent-provisioning
// {enabled, host_share?} (session admin).
func HandleSetAgentProvisioning(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled   *bool    `json:"enabled"`
		HostShare *float64 `json:"host_share"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.Enabled == nil {
		responder.MissingBodyFields(w, "enabled is required")
		return
	}
	if body.HostShare != nil && (*body.HostShare < 0 || *body.HostShare > 1) {
		responder.SendError(w, http.StatusBadRequest, "host_share must be between 0 and 1")
		return
	}
	if err := query.SetSetting(db.DB, SettingAgentProvisioningEnabled, strconv.FormatBool(*body.Enabled)); err != nil {
		responder.QueryError(w, err, "failed to save setting")
		return
	}
	if body.HostShare != nil {
		if err := query.SetSetting(db.DB, SettingAgentHostShare, strconv.FormatFloat(*body.HostShare, 'f', -1, 64)); err != nil {
			responder.QueryError(w, err, "failed to save setting")
			return
		}
	}
	fields := logger.F{"scope": "global", "enabled": *body.Enabled}
	if body.HostShare != nil {
		fields["host_share"] = *body.HostShare
	}
	logger.EventCtx(r.Context(), logger.LevelInfo, "vm.agent_provisioning_toggled", "vm", "agent vm provisioning changed", fields)
	details := "global enabled=" + strconv.FormatBool(*body.Enabled)
	logAudit(r, "update", "vm_agent_provisioning", nil, &details)
	v, err := agentProvisioningView(r)
	if err != nil {
		responder.QueryError(w, err, "failed to read agent provisioning settings")
		return
	}
	responder.New(w, v, "agent provisioning updated")
}

// HandleSetServerAgentProvisioning PUT /admin/servers/{id}/agent-provisioning
// {enabled} (session admin).
func HandleSetServerAgentProvisioning(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.Enabled == nil {
		responder.MissingBodyFields(w, "enabled is required")
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	if err := query.SetServerAgentProvisioning(db.DB, id, *body.Enabled); err != nil {
		responder.QueryError(w, err, "failed to update server")
		return
	}
	logger.EventCtx(r.Context(), logger.LevelInfo, "vm.agent_provisioning_toggled", "vm", "agent vm provisioning changed",
		logger.F{"scope": "server", "server_id": id, "enabled": *body.Enabled})
	details := "server enabled=" + strconv.FormatBool(*body.Enabled)
	logAudit(r, "update", "server_agent_provisioning", &id, &details)
	responder.New(w, map[string]any{"server_id": id, "agent_provisioning_enabled": *body.Enabled}, "server agent provisioning updated")
}

func apiTokenIDVar(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || id <= 0 {
		responder.SendError(w, http.StatusBadRequest, "invalid api token id")
		return 0, false
	}
	var exists int
	err = db.DB.QueryRow("SELECT id FROM api_tokens WHERE id = ?", id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		responder.NotFound(w)
		return 0, false
	}
	if err != nil {
		responder.QueryError(w, err, "failed to get api token")
		return 0, false
	}
	return id, true
}

// VMQuotaView is a token's quota with what its live VMs hold.
type VMQuotaView struct {
	query.VMQuota
	Used query.VMUsage `json:"used"`
}

// HandleGetVMQuota GET /admin/api-tokens/{id}/vm-quota (admin).
func HandleGetVMQuota(w http.ResponseWriter, r *http.Request) {
	id, ok := apiTokenIDVar(w, r)
	if !ok {
		return
	}
	q, err := query.GetVMQuota(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to read vm quota")
		return
	}
	used, err := query.TokenVMUsage(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to read vm usage")
		return
	}
	responder.New(w, VMQuotaView{VMQuota: q, Used: used})
}

// ValidateVMQuota bounds a quota.
func ValidateVMQuota(q query.VMQuota) string {
	switch {
	case q.MaxVMs < 0 || q.MaxVMs > 100:
		return "max_vms must be 0-100"
	case q.MaxVCPU < 0 || q.MaxVCPU > 512:
		return "max_vcpu must be 0-512"
	case q.MaxRAMMB < 0 || q.MaxRAMMB > 4<<20:
		return "max_ram_mb must be 0-4194304"
	case q.MaxDiskGB < 0 || q.MaxDiskGB > 100000:
		return "max_disk_gb must be 0-100000"
	case len(q.AllowedImages) > 50:
		return "allowed_images holds at most 50 names"
	}
	for _, im := range q.AllowedImages {
		if im == "" || len(im) > 128 {
			return "allowed_images names must be 1-128 characters"
		}
	}
	return ""
}

// HandleSetVMQuota PUT /admin/api-tokens/{id}/vm-quota (session admin).
// The body replaces the quota; omitted numbers take the defaults.
func HandleSetVMQuota(w http.ResponseWriter, r *http.Request) {
	id, ok := apiTokenIDVar(w, r)
	if !ok {
		return
	}
	q := query.DefaultVMQuota(id)
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q); err != nil {
		responder.BadBody(w, err)
		return
	}
	q.TokenID, q.Default, q.UpdatedBy = id, false, nil
	if msg := ValidateVMQuota(q); msg != "" {
		responder.SendError(w, http.StatusBadRequest, msg)
		return
	}
	if u, ok := middleware.GetUserFromContext(r.Context()); ok && u != nil {
		q.UpdatedBy = &u.ID
	}
	if err := query.UpsertVMQuota(db.DB, q); err != nil {
		responder.QueryError(w, err, "failed to save vm quota")
		return
	}
	b, _ := json.Marshal(q) // plain struct
	details := string(b)
	logAudit(r, "update", "api_token_vm_quota", &id, &details)
	HandleGetVMQuota(w, r)
}
