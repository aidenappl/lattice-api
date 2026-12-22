package routers

import (
	"encoding/json"
	"errors"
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
	if s := strings.TrimSpace(r.Header.Get("X-Agent-Session")); s != "" {
		if len(s) > 128 {
			s = s[:128]
		}
		a.AgentSession = &s
	}
	return a
}

// sendVMError answers with a VMError's status, or 500.
func sendVMError(w http.ResponseWriter, err error, what string) {
	var ve *VMError
	if errors.As(err, &ve) {
		if ve.Data != nil {
			responder.SendErrorWithData(w, ve.Status, ve.Message, 1000, ve.Data)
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
	resp, err := s.Plan(r.Context(), vmActor(r), req)
	if err != nil {
		sendVMError(w, err, "failed to plan vm")
		return
	}
	details := resp.Fit
	logAudit(r, "plan", "vm", nil, &details)
	responder.New(w, resp, "vm planned")
}

// HandleCreateVM POST /admin/vms (admin). Idempotent on plan_id.
func (s *VMService) HandleCreateVM(w http.ResponseWriter, r *http.Request) {
	var req VMCreateRequest
	if !decodeVMBody(w, r, &req) {
		return
	}
	vm, created, err := s.Create(r.Context(), vmActor(r), req)
	if err != nil {
		sendVMError(w, err, "failed to create vm")
		return
	}
	if !created {
		responder.New(w, vm, "vm already created from this plan")
		return
	}
	details := req.Reason
	logAudit(r, "create", "vm", &vm.ID, &details)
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
		sendVMError(w, err, "failed to "+action+" vm")
		return
	}
	logAudit(r, action, "vm", &vm.ID, nil)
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

// HandleDestroyVM DELETE /admin/vms/{id} (admin). 409 with data.stacks when
// the VM's worker still runs stacks.
func (s *VMService) HandleDestroyVM(w http.ResponseWriter, r *http.Request) {
	s.vmAction(w, r, "delete", func(vm *structs.VM) error { return s.Destroy(r.Context(), vmActor(r), vm) })
}
