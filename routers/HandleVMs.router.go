package routers

import (
	"encoding/json"

	"errors"
	"github.com/aidenappl/lattice-api/logger"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// VM REST handlers (APL-930). Planning needs editor; create, start, stop,
// resize, retry and destroy need admin (session or API token; APL-931 adds
// token-scope rules through VMService.Guard).

func vmActor(r *http.Request) VMActor {
	var a VMActor
	if u, ok := middleware.GetUserFromContext(r.Context()); ok && u != nil {
		a.UserID = &u.ID
	}
	if id, ok := middleware.GetAPITokenIDFromContext(r.Context()); ok {
		a.TokenID = &id
	}
	a.Scopes, a.IsToken = middleware.GetAPITokenScopesFromContext(r.Context())
	if s := SanitizeAgentSession(r.Header.Get("X-Agent-Session")); s != "" {
		a.AgentSession = &s
	}
	return a
}

// vmAuditDetails is the audit row's details for a VM write: who (token,
// agent session), why (reason, ref), from which plan, and the result.
func vmAuditDetails(a VMActor, result string, extra map[string]any) *string {
	d := map[string]any{"result": result}
	if a.TokenID != nil {
		d["api_token_id"] = *a.TokenID
	}
	if a.AgentSession != nil {
		d["agent_session"] = *a.AgentSession
	}
	for k, v := range extra {
		d[k] = v
	}
	b, err := json.Marshal(d)
	if err != nil {
		return nil
	}
	out := string(b)
	return &out
}

// denyVM answers an operation's error. Agent refusals (41xx) are also
// recorded: a vm.denied Monitor event with the code and an audit row.
func denyVM(w http.ResponseWriter, r *http.Request, err error, op string, vmID *int, what string) {
	if name := DenialName(err); name != "" {
		a := vmActor(r)
		fields := map[string]any{"code": name, "op": op}
		if a.TokenID != nil {
			fields["api_token_id"] = *a.TokenID
		}
		if vmID != nil {
			fields["vm_id"] = *vmID
		}
		logger.EventCtx(r.Context(), logger.LevelWarn, "vm.denied", "vm", "vm operation denied", fields)
		logAudit(r, "denied", "vm", vmID, vmAuditDetails(a, "denied", map[string]any{"op": op, "code": name}))
	}
	sendVMError(w, err, what)
}

// sendVMError answers with a VMError's status, or 500.
func sendVMError(w http.ResponseWriter, err error, what string) {
	var ve *VMError
	if errors.As(err, &ve) {
		code := ve.Code
		if code == 0 {
			code = 1000
		}
		if ve.Data != nil {
			responder.SendErrorWithData(w, ve.Status, ve.Message, code, ve.Data)
			return
		}
		if ve.Code != 0 {
			responder.SendErrorWithCode(w, ve.Status, ve.Message, code)
			return
		}
		responder.SendError(w, ve.Status, ve.Message)
		return
	}
	if errors.Is(err, query.ErrNotFound) {
		responder.NotFound(w)
		return
	}
	responder.SendError(w, http.StatusInternalServerError, what, err)
}

func decodeVMBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		responder.BadBody(w, err)
		return false
	}
	return true
}

func vmOrError(w http.ResponseWriter, r *http.Request) (*structs.VM, bool) {
	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || id <= 0 {
		responder.SendError(w, http.StatusBadRequest, "invalid vm id")
		return nil, false
	}
	vm, err := query.GetVM(db.DB, id)
	if err != nil {
		sendVMError(w, err, "failed to get vm")
		return nil, false
	}
	return vm, true
}

// HandleGetVMPresets GET /admin/vms/presets.
func HandleGetVMPresets(w http.ResponseWriter, r *http.Request) {
	responder.New(w, VMPresets)
}

// HandlePlanVM POST /admin/vms/plan (editor).
func (s *VMService) HandlePlanVM(w http.ResponseWriter, r *http.Request) {
	var req VMPlanRequest
	if !decodeVMBody(w, r, &req) {
		return
	}
	actor := vmActor(r)
	resp, err := s.Plan(r.Context(), actor, req)
	if err != nil {
		denyVM(w, r, err, "plan", nil, "failed to plan vm")
		return
	}
	extra := map[string]any{"fit": resp.Fit}
	if resp.PlanID != nil {
		extra["plan_id"] = *resp.PlanID
	}
	logAudit(r, "plan", "vm", nil, vmAuditDetails(actor, "ok", extra))
	responder.New(w, resp, "vm planned")
}

// HandleCreateVM POST /admin/vms (admin). Idempotent on plan_id.
func (s *VMService) HandleCreateVM(w http.ResponseWriter, r *http.Request) {
	var req VMCreateRequest
	if !decodeVMBody(w, r, &req) {
		return
	}
	actor := vmActor(r)
	vm, created, err := s.Create(r.Context(), actor, req)
	if err != nil {
		denyVM(w, r, err, "create", nil, "failed to create vm")
		return
	}
	if !created {
		responder.New(w, vm, "vm already created from this plan")
		return
	}
	extra := map[string]any{"reason": req.Reason, "plan_id": req.PlanID}
	if req.Ref != nil {
		extra["ref"] = *req.Ref
	}
	logAudit(r, "create", "vm", &vm.ID, vmAuditDetails(actor, "created", extra))
	if actor.IsToken {
		logger.EventCtx(r.Context(), logger.LevelInfo, "vm.agent_create", "vm", "vm created by an api token", logger.F{
			"vm_id": vm.ID, "server_id": vm.ServerID, "api_token_id": derefInt(actor.TokenID), "agent_session": derefStr(actor.AgentSession),
			"vcpu": vm.VCPU, "ram_mb": vm.RAMMB, "disk_gb": vm.DiskGB,
		})
	}
	responder.NewCreated(w, vm, "vm created")
}

// HandleListVMs GET /admin/vms?server_id=&status=&include_destroyed=true.
func HandleListVMs(w http.ResponseWriter, r *http.Request) {
	var f query.ListVMsFilter
	q := r.URL.Query()
	if v := q.Get("server_id"); v != "" {
		id, err := strconv.Atoi(v)
		if err != nil {
			responder.SendError(w, http.StatusBadRequest, "invalid server_id")
			return
		}
		f.ServerID = &id
	}
	if v := q.Get("status"); v != "" {
		f.Statuses = strings.Split(v, ",")
	}
	f.IncludeDestroyed = q.Get("include_destroyed") == "true"
	vms, err := query.ListVMs(db.DB, f)
	if err != nil {
		responder.QueryError(w, err, "failed to list vms")
		return
	}
	responder.New(w, vms)
}

// HandleGetVM GET /admin/vms/{id}: status, steps and the (redacted)
// console tail.
func HandleGetVM(w http.ResponseWriter, r *http.Request) {
	vm, ok := vmOrError(w, r)
	if !ok {
		return
	}
	responder.New(w, vm)
}

func (s *VMService) vmAction(w http.ResponseWriter, r *http.Request, action string, run func(vm *structs.VM) error) {
	vm, ok := vmOrError(w, r)
	if !ok {
		return
	}
	if err := run(vm); err != nil {
		denyVM(w, r, err, action, &vm.ID, "failed to "+action+" vm")
		return
	}
	logAudit(r, action, "vm", &vm.ID, vmAuditDetails(vmActor(r), "requested", nil))
	if fresh, err := query.GetVM(db.DB, vm.ID); err == nil {
		vm = fresh
	}
	responder.New(w, vm, action+" requested")
}

// HandleStartVM POST /admin/vms/{id}/start (admin).
func (s *VMService) HandleStartVM(w http.ResponseWriter, r *http.Request) {
	s.vmAction(w, r, "start", func(vm *structs.VM) error { return s.Start(r.Context(), vmActor(r), vm) })
}

// HandleStopVM POST /admin/vms/{id}/stop {force?, timeout_s?} (admin).
func (s *VMService) HandleStopVM(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Force    bool `json:"force"`
		TimeoutS int  `json:"timeout_s"`
	}
	if !decodeVMBody(w, r, &body) {
		return
	}
	if body.TimeoutS < 0 || body.TimeoutS > 3600 {
		responder.SendError(w, http.StatusBadRequest, "timeout_s must be 0-3600")
		return
	}
	s.vmAction(w, r, "stop", func(vm *structs.VM) error { return s.Stop(r.Context(), vmActor(r), vm, body.Force, body.TimeoutS) })
}

// HandleResizeVM POST /admin/vms/{id}/resize {vcpu?, ram_mb?, disk_gb?} (admin).
func (s *VMService) HandleResizeVM(w http.ResponseWriter, r *http.Request) {
	var body VMSpec
	if !decodeVMBody(w, r, &body) {
		return
	}
	s.vmAction(w, r, "resize", func(vm *structs.VM) error {
		_, err := s.Resize(r.Context(), vmActor(r), vm, body)
		return err
	})
}

// HandleRetryVM POST /admin/vms/{id}/retry (admin).
func (s *VMService) HandleRetryVM(w http.ResponseWriter, r *http.Request) {
	s.vmAction(w, r, "retry", func(vm *structs.VM) error { return s.Retry(r.Context(), vmActor(r), vm) })
}

// HandleDestroyVM DELETE /admin/vms/{id}?reason= (admin). 409 with
// data.stacks when the VM's worker still runs stacks. reason travels in the
// query (DELETE bodies are unreliable) and is required from API tokens.
func (s *VMService) HandleDestroyVM(w http.ResponseWriter, r *http.Request) {
	reason := strings.TrimSpace(r.URL.Query().Get("reason"))
	if msg := destroyReasonError(vmActor(r), reason); msg != "" {
		responder.SendError(w, http.StatusBadRequest, msg)
		return
	}
	vm, ok := vmOrError(w, r)
	if !ok {
		return
	}
	if err := s.Destroy(r.Context(), vmActor(r), vm, reason); err != nil {
		denyVM(w, r, err, "delete", &vm.ID, "failed to delete vm")
		return
	}
	var extra map[string]any
	if reason != "" {
		extra = map[string]any{"reason": reason}
	}
	logAudit(r, "delete", "vm", &vm.ID, vmAuditDetails(vmActor(r), "requested", extra))
	if fresh, err := query.GetVM(db.DB, vm.ID); err == nil {
		vm = fresh
	}
	responder.New(w, vm, "delete requested")
}

// destroyReasonError validates DELETE /admin/vms/{id}'s reason.
func destroyReasonError(a VMActor, reason string) string {
	if a.IsToken && reason == "" {
		return "reason is required when an API token destroys a vm (?reason=)"
	}
	if len(reason) > 512 {
		return "reason must be at most 512 characters"
	}
	return ""
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
