package routers

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
)

// Agent controls for VM provisioning (APL-929). Everything here applies to
// API-token requests only: people are bound by their role, the session-only
// routes and the fit. An agent's chat approval never widens what its token
// may do: the token's scopes, quota and these limits are the ceiling.

// Agent refusal error codes (response error_code; data.code is the name).
const (
	ErrCodeScopeMissing         = 4101
	ErrCodeQuotaExceeded        = 4102
	ErrCodeProvisioningDisabled = 4103
	ErrCodeRateLimited          = 4104
	ErrCodeCircuitOpen          = 4105
	ErrCodeNotOwner             = 4106
	ErrCodeSpecDrift            = 4107
	ErrCodePlanExpired          = 4108
	ErrCodeHostLimit            = 4109
	ErrCodeRefRequired          = 4110
	ErrCodeImageNotAllowed      = 4111
	// ErrCodeImageNotFound: the server (or, for "auto", every eligible
	// server) reports images but not the requested one. People too.
	ErrCodeImageNotFound = 4112
	// ErrCodeServerPlanExpired: a server patch or rearm run's plan expired
	// or was already used (data.code "plan_expired"; VM plans use 4108).
	ErrCodeServerPlanExpired = 4113
)

// Settings.
const (
	SettingAgentProvisioningEnabled = "vm.agent_provisioning_enabled"
	SettingAgentHostShare           = "vm.agent_host_share"
	DefaultAgentHostShare           = 0.25
)

// Limits.
const (
	AgentCreatesPerHour      = 3
	AgentCircuitFailures     = 2
	AgentCircuitWindow       = time.Hour
	AgentRateWindow          = time.Hour
	AgentAttemptsRetention   = 24 * time.Hour
	agentSessionMaxLen       = 128
	agentCircuitEventRepeats = time.Hour
)

// AgentDenied builds a structured refusal: data always carries code.
func AgentDenied(status, code int, name, msg string, data map[string]any) *VMError {
	if data == nil {
		data = map[string]any{}
	}
	data["code"] = name
	return &VMError{Status: status, Code: code, Message: msg, Data: data}
}

// DenialName is data.code of an agent refusal ("" for other errors).
func DenialName(err error) string {
	var ve *VMError
	if !errors.As(err, &ve) || ve.Code < 4100 || ve.Code >= 4200 {
		return ""
	}
	if m, ok := ve.Data.(map[string]any); ok {
		if n, ok := m["code"].(string); ok {
			return n
		}
	}
	return ""
}

// SanitizeAgentSession keeps an X-Agent-Session header printable and short:
// letters, digits and . _ : @ / - only, at most 128 characters.
func SanitizeAgentSession(v string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(v) {
		if b.Len() >= agentSessionMaxLen {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("._:@/-", r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// AgentSettings is what the guard reads from settings.
type AgentSettings struct {
	Enabled   bool
	HostShare float64
}

// AgentControls is the production VMGuard.
type AgentControls struct {
	Now func() time.Time

	mu              sync.Mutex
	lastCircuitWarn time.Time
}

func (a *AgentControls) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// LoadAgentSettings reads the kill switch (default off) and host share.
func LoadAgentSettings(engine db.Queryable) (AgentSettings, error) {
	st := AgentSettings{HostShare: DefaultAgentHostShare}
	v, err := query.GetSetting(engine, SettingAgentProvisioningEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	st.Enabled = v == "true"
	v, err = query.GetSetting(engine, SettingAgentHostShare)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	if f, perr := strconv.ParseFloat(v, 64); perr == nil && f >= 0 && f <= 1 {
		st.HostShare = f
	}
	return st, nil
}

// scopeOp maps a guard op to the scope check.
func scopeOp(op string) string {
	switch op {
	case "plan":
		return middleware.VMOpPlan
	case "create":
		return middleware.VMOpCreate
	case "destroy":
		return middleware.VMOpDestroy
	}
	return middleware.VMOpManage
}

// Guard is the VMGuard. People pass; API tokens are checked in this order:
// scope, ownership, kill switch, circuit breaker, ref, rate limit, quota,
// host safety.
func (a *AgentControls) Guard(ctx context.Context, req VMGuardRequest) error {
	if !req.Actor.IsToken {
		return nil
	}
	if req.Actor.TokenID == nil {
		return AgentDenied(403, ErrCodeScopeMissing, "scope_missing", "api token not identified", nil)
	}
	engine := req.Engine
	if engine == nil {
		engine = db.DB
	}
	tokenID := *req.Actor.TokenID
	if !middleware.VMScopeAllows(req.Actor.Scopes, scopeOp(req.Op)) {
		needed := middleware.VMScopeNeeded(scopeOp(req.Op))
		return AgentDenied(403, ErrCodeScopeMissing, "scope_missing", "api token lacks the "+needed+" scope", map[string]any{"needed": needed})
	}
	if req.VM != nil && (req.VM.CreatedByTokenID == nil || *req.VM.CreatedByTokenID != tokenID) {
		return AgentDenied(403, ErrCodeNotOwner, "not_owner", "this api token did not create the vm", nil)
	}

	provisioning := req.Op == "plan" || req.Op == "create" || req.Op == "retry"
	if provisioning {
		st, err := LoadAgentSettings(engine)
		if err != nil {
			return err
		}
		if !st.Enabled {
			return AgentDenied(403, ErrCodeProvisioningDisabled, "provisioning_disabled", "agent vm provisioning is turned off", map[string]any{"scope": "global"})
		}
		if req.Server != nil && !req.Server.AgentProvisioningEnabled {
			return AgentDenied(403, ErrCodeProvisioningDisabled, "provisioning_disabled", "agent provisioning is off on this server",
				map[string]any{"scope": "server", "server_id": req.Server.ID})
		}
		if until, open, err := a.CircuitOpen(ctx, engine); err != nil {
			return err
		} else if open {
			return AgentDenied(503, ErrCodeCircuitOpen, "circuit_open", "agent vm creates are paused after repeated join failures",
				map[string]any{"until": until})
		}
	}
	if req.Op == "create" && (req.Ref == nil || strings.TrimSpace(*req.Ref) == "") {
		return AgentDenied(400, ErrCodeRefRequired, "ref_required", "ref is required for vms created by an api token", nil)
	}
	if req.Op == "create" || req.Op == "retry" {
		if err := a.rateLimit(tokenID); err != nil {
			return err
		}
	}

	if req.Op == "plan" || req.Op == "create" || (req.Op == "resize" && req.Spec != nil) {
		q, err := query.GetVMQuota(engine, tokenID)
		if err != nil {
			return err
		}
		if req.Op != "resize" && q.AllowedImages != nil && !containsStr(q.AllowedImages, req.Image) {
			return AgentDenied(403, ErrCodeImageNotAllowed, "image_not_allowed", "this api token may not use that image",
				map[string]any{"allowed_images": q.AllowedImages})
		}
		used, err := query.TokenVMUsage(engine, tokenID)
		if err != nil {
			return err
		}
		newVMs := 1
		if req.Op == "resize" {
			newVMs = 0
		}
		if over := QuotaExceeded(q, used, newVMs, req.Add); over != nil {
			return over
		}
		if req.Server != nil && req.Fit != "" {
			if req.Fit == FIT_FITS_OVERCOMMIT && !q.AllowOvercommit {
				return AgentDenied(409, ErrCodeHostLimit, "host_limit", "this api token may not overcommit cpu",
					map[string]any{"reason": "cpu_overcommit"})
			}
			st, err := LoadAgentSettings(engine)
			if err != nil {
				return err
			}
			agent, err := query.AgentServerUsage(engine, req.Server.ID)
			if err != nil {
				return err
			}
			if over := HostShareExceeded(st.HostShare, req.VCPUBudget, req.RAMBudgetMB, agent, req.Add); over != nil {
				return over
			}
		}
	}
	return nil
}

func containsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// QuotaExceeded checks a token's live VMs plus what the op adds against its
// quota. nil when it fits; otherwise quota_exceeded with what remains.
func QuotaExceeded(q query.VMQuota, used query.VMUsage, newVMs int, add VMSpec) *VMError {
	remaining := map[string]any{
		"vms": q.MaxVMs - used.VMs, "vcpu": q.MaxVCPU - used.VCPU,
		"ram_mb": q.MaxRAMMB - used.RAMMB, "disk_gb": q.MaxDiskGB - used.DiskGB,
	}
	var over []string
	if used.VMs+newVMs > q.MaxVMs {
		over = append(over, "vms")
	}
	if used.VCPU+add.VCPU > q.MaxVCPU {
		over = append(over, "vcpu")
	}
	if used.RAMMB+add.RAMMB > q.MaxRAMMB {
		over = append(over, "ram_mb")
	}
	if used.DiskGB+add.DiskGB > q.MaxDiskGB {
		over = append(over, "disk_gb")
	}
	if len(over) == 0 {
		return nil
	}
	return AgentDenied(403, ErrCodeQuotaExceeded, "quota_exceeded", "over this api token's vm quota: "+strings.Join(over, ", "),
		map[string]any{"remaining": remaining, "exceeded": over})
}

// HostShareExceeded keeps agent-created VMs on a server within share of its
// vCPU budget and its RAM budget (total − reserve).
func HostShareExceeded(share float64, vcpuBudget int, ramBudgetMB int64, agent query.VMUsage, add VMSpec) *VMError {
	maxVCPU := int(math.Floor(share * float64(vcpuBudget)))
	maxRAM := int64(math.Floor(share * float64(ramBudgetMB)))
	var over []string
	if agent.VCPU+add.VCPU > maxVCPU {
		over = append(over, "vcpu")
	}
	if agent.RAMMB+add.RAMMB > maxRAM {
		over = append(over, "ram_mb")
	}
	if len(over) == 0 {
		return nil
	}
	return AgentDenied(409, ErrCodeHostLimit, "host_limit", "agent-created vms would exceed their share of this server",
		map[string]any{"reason": "agent_host_share", "share": share, "exceeded": over,
			"remaining": map[string]any{"vcpu": maxVCPU - agent.VCPU, "ram_mb": maxRAM - agent.RAMMB}})
}

// rateLimit allows AgentCreatesPerHour create attempts per token per hour
// (refused ones count), then records this attempt.
func (a *AgentControls) rateLimit(tokenID int) error {
	now := a.now()
	// Recorded outside the caller's transaction, so a refused create
	// still counts.
	attempts, err := query.VMAgentAttemptsSince(db.DB, tokenID, now.Add(-AgentRateWindow))
	if err != nil {
		return err
	}
	if retry, limited := RateLimited(attempts, now); limited {
		return AgentDenied(429, ErrCodeRateLimited, "rate_limited", "too many vm create attempts by this api token",
			map[string]any{"retry_after": retry})
	}
	return query.RecordVMAgentAttempt(db.DB, tokenID, now)
}

// RateLimited reports whether attempts (oldest first, within the window)
// exhaust the limit, and the seconds until the oldest ages out.
func RateLimited(attempts []time.Time, now time.Time) (int, bool) {
	if len(attempts) < AgentCreatesPerHour {
		return 0, false
	}
	wait := attempts[len(attempts)-AgentCreatesPerHour].Add(AgentRateWindow).Sub(now)
	return max(1, int(math.Ceil(wait.Seconds()))), true
}

// CircuitState reports whether join failures (newest first, within the
// window) open the breaker, and when it closes.
func CircuitState(failures []time.Time) (time.Time, bool) {
	if len(failures) < AgentCircuitFailures {
		return time.Time{}, false
	}
	return failures[AgentCircuitFailures-1].Add(AgentCircuitWindow), true
}

// CircuitOpen checks the breaker: AgentCircuitFailures agent-created VMs
// that failed before joining within the last hour pause all agent creates
// until the older of them ages out. Opening emits vm.circuit_open (P2).
func (a *AgentControls) CircuitOpen(ctx context.Context, engine db.Queryable) (time.Time, bool, error) {
	now := a.now()
	failures, err := query.AgentJoinFailuresSince(engine, now.Add(-AgentCircuitWindow))
	if err != nil {
		return time.Time{}, false, err
	}
	until, open := CircuitState(failures)
	if open {
		a.mu.Lock()
		warn := now.Sub(a.lastCircuitWarn) >= agentCircuitEventRepeats
		if warn {
			a.lastCircuitWarn = now
		}
		a.mu.Unlock()
		if warn {
			logger.EventCtx(ctx, logger.LevelError, "vm.circuit_open", "vm", "agent vm creates paused", logger.F{
				"priority": "P2", "failures": len(failures), "until": until,
			})
		}
	}
	return until, open, nil
}
