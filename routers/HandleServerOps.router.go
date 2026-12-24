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

// Server patch / rearm routes (APL-931). Plans and runs are session admin
// only (RequireSessionAdmin in main.go): an API token never patches,
// reboots or rearms a server. Reads are open to any signed-in role.

// MaxRollingServers bounds a rolling run.
const MaxRollingServers = 20

func opUserID(r *http.Request) *int {
	if u, ok := middleware.GetUserFromContext(r.Context()); ok && u != nil {
		return &u.ID
	}
	return nil
}

// planMoveFlag reads move_stateless from the plan request: the query
// (?move_stateless=true) or the JSON body ({"move_stateless": true}).
func planMoveFlag(r *http.Request, body *bool) bool {
	if v, err := strconv.ParseBool(r.URL.Query().Get("move_stateless")); err == nil && v {
		return true
	}
	return body != nil && *body
}

// optionalPlanBody reads a single-server plan's optional JSON body.
func optionalPlanBody(w http.ResponseWriter, r *http.Request) (*bool, bool) {
	var body struct {
		MoveStateless *bool `json:"move_stateless"`
	}
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
	if err != nil && !errors.Is(err, io.EOF) {
		responder.BadBody(w, err)
		return nil, false
	}
	return body.MoveStateless, true
}

func (s *ServerOps) respondPlans(w http.ResponseWriter, r *http.Request, kind string, servers []*structs.Server, move bool) {
	ops, plans, err := s.CreatePlans(kind, servers, opUserID(r), move)
	if err != nil {
		responder.QueryError(w, err, "failed to plan")
		return
	}
	out := make([]map[string]any, 0, len(ops))
	for i, o := range ops {
		out = append(out, map[string]any{"plan_id": o.PlanID, "operation_id": o.ID, "server_id": o.ServerID,
			"expires_at": o.ExpiresAt, "plan": plans[i]})
		id := o.ServerID
		logAudit(r, kind+"_plan", "server", &id, &o.PlanID)
	}
	resp := map[string]any{"kind": kind, "move_stateless": move, "plans": out}
	if len(ops) > 0 && ops[0].RollingID != nil {
		resp["rolling_id"] = *ops[0].RollingID
	}
	responder.New(w, resp, "planned")
}

func (s *ServerOps) planOne(w http.ResponseWriter, r *http.Request, kind string) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	srv, ok := serverOrError(w, id)
	if !ok {
		return
	}
	bodyMove, ok := optionalPlanBody(w, r)
	if !ok {
		return
	}
	s.respondPlans(w, r, kind, []*structs.Server{srv}, planMoveFlag(r, bodyMove))
}

// HandlePlanPatch POST /admin/servers/{id}/patch/plan[?move_stateless=true]
// (session admin); the body may carry {"move_stateless": true} instead.
func (s *ServerOps) HandlePlanPatch(w http.ResponseWriter, r *http.Request) {
	s.planOne(w, r, OP_PATCH)
}

// HandlePlanRearm POST /admin/servers/{id}/rearm/plan (session admin).
func (s *ServerOps) HandlePlanRearm(w http.ResponseWriter, r *http.Request) {
	s.planOne(w, r, OP_REARM)
}

// HandlePlanRollingPatch POST /admin/servers/patch/plan {server_ids,
// move_stateless?} (session admin): one plan per server, run one at a time.
func (s *ServerOps) HandlePlanRollingPatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ServerIDs     []int `json:"server_ids"`
		MoveStateless *bool `json:"move_stateless"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if len(body.ServerIDs) < 1 || len(body.ServerIDs) > MaxRollingServers {
		responder.SendError(w, http.StatusBadRequest, "server_ids must list 1-"+strconv.Itoa(MaxRollingServers)+" servers")
		return
	}
	seen := map[int]bool{}
	var servers []*structs.Server
	for _, id := range body.ServerIDs {
		if seen[id] {
			responder.SendError(w, http.StatusBadRequest, "server_ids repeats a server")
			return
		}
		seen[id] = true
		srv, ok := serverOrError(w, id)
		if !ok {
			return
		}
		servers = append(servers, srv)
	}
	s.respondPlans(w, r, OP_PATCH, servers, planMoveFlag(r, body.MoveStateless))
}

type runBody struct {
	PlanID          string   `json:"plan_id"`
	RollingID       string   `json:"rolling_id"`
	ConfirmName     string   `json:"confirm_name"`
	ConfirmNames    []string `json:"confirm_names"`
	AckUnmanagedVMs bool     `json:"ack_unmanaged_vms"`
	// MoveStateless: move the movable stacks off the affected workers
	// before maintenance instead of refusing the run.
	MoveStateless bool `json:"move_stateless"`
}

// ConfirmMatches checks a typed confirmation against the server names, in
// order.
func ConfirmMatches(names, typed []string) bool {
	if len(names) != len(typed) {
		return false
	}
	for i := range names {
		if strings.TrimSpace(typed[i]) != names[i] {
			return false
		}
	}
	return true
}

func (s *ServerOps) startRun(w http.ResponseWriter, r *http.Request, kind string, ops []query.ServerOperation, typed []string, ack, move bool) {
	now := s.now()
	var names []string
	refusals := map[string]any{}
	missingHelper := []map[string]any{}
	others := map[int]bool{}
	for _, o := range ops {
		others[o.ServerID] = true
	}
	for _, o := range ops {
		if o.Kind != kind {
			responder.SendError(w, http.StatusBadRequest, "the plan is not a "+kind+" plan")
			return
		}
		if ve := PlanExpired(o, now); ve != nil {
			sendVMError(w, ve, "")
			return
		}
		srv, err := query.GetServerByID(db.DB, o.ServerID)
		if err != nil {
			responder.QueryError(w, err, "failed to load server")
			return
		}
		names = append(names, srv.Name)
		set := map[int]bool{}
		for id := range others {
			if id != o.ServerID {
				set[id] = true
			}
		}
		fresh, err := s.PlanFor(kind, srv, set, move)
		if err != nil {
			responder.QueryError(w, err, "failed to re-plan")
			return
		}
		if msg := RunRefusal(fresh, ack); msg != "" {
			refusals[srv.Name] = map[string]any{"server_id": srv.ID, "reason": msg, "blockers": fresh.Blockers,
				"requires_unmanaged_ack": fresh.RequiresAck, "unmanaged_vms": fresh.UnmanagedVMs, "workers": fresh.Workers}
			if MaintHelperMissing(srv) {
				missingHelper = append(missingHelper, map[string]any{"server_id": srv.ID, "name": srv.Name})
			}
		}
	}
	if !ConfirmMatches(names, typed) {
		responder.SendErrorWithData(w, http.StatusBadRequest, "type the server name to confirm", 1000, map[string]any{"servers": names})
		return
	}
	if len(missingHelper) > 0 {
		sendVMError(w, MaintHelperMissingError(missingHelper, refusals, move), "")
		return
	}
	if len(refusals) > 0 {
		msg := "the run is refused: move the stacks and databases off the affected workers, or acknowledge unmanaged vms"
		if move {
			msg = "the run is refused: some stacks can't be moved automatically, or managed databases remain; move them, or acknowledge unmanaged vms"
		}
		responder.SendErrorWithData(w, http.StatusConflict, msg, 1000, map[string]any{"refusals": refusals, "move_stateless": move})
		return
	}
	if err := s.Start(r.Context(), ops, ack, move); err != nil {
		var ve *VMError
		if errors.As(err, &ve) {
			sendVMError(w, ve, "")
			return
		}
		responder.QueryError(w, err, "failed to start the run")
		return
	}
	for _, o := range ops {
		id := o.ServerID
		d, _ := json.Marshal(map[string]any{"plan_id": o.PlanID, "operation_id": o.ID, "ack_unmanaged_vms": ack, "move_stateless": move}) // plain values
		ds := string(d)
		logAudit(r, kind+"_start", "server", &id, &ds)
	}
	fresh, err := query.GetServerOperation(db.DB, ops[0].ID)
	if err != nil {
		responder.QueryError(w, err, "failed to load the run")
		return
	}
	resp := map[string]any{"operation": fresh}
	if ops[0].RollingID != nil {
		resp["rolling_id"] = *ops[0].RollingID
	}
	responder.New(w, resp, kind+" started")
}

func (s *ServerOps) runOne(w http.ResponseWriter, r *http.Request, kind string) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body runBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.PlanID == "" {
		responder.SendError(w, http.StatusBadRequest, "plan_id is required")
		return
	}
	op, err := query.GetServerOperationByPlan(db.DB, body.PlanID)
	if errors.Is(err, query.ErrNotFound) || (err == nil && (op.ServerID != id || op.RollingID != nil)) {
		responder.SendError(w, http.StatusNotFound, "no such plan for this server")
		return
	}
	if err != nil {
		responder.QueryError(w, err, "failed to load plan")
		return
	}
	s.startRun(w, r, kind, []query.ServerOperation{*op}, []string{body.ConfirmName}, body.AckUnmanagedVMs, body.MoveStateless)
}

// HandleRunPatch POST /admin/servers/{id}/patch {plan_id, confirm_name,
// ack_unmanaged_vms?, move_stateless?} (session admin).
func (s *ServerOps) HandleRunPatch(w http.ResponseWriter, r *http.Request) { s.runOne(w, r, OP_PATCH) }

// HandleRunRearm POST /admin/servers/{id}/rearm (session admin).
func (s *ServerOps) HandleRunRearm(w http.ResponseWriter, r *http.Request) { s.runOne(w, r, OP_REARM) }

// HandleRunRollingPatch POST /admin/servers/patch {rolling_id,
// confirm_names[] (in plan order), ack_unmanaged_vms?, move_stateless?}
// (session admin).
func (s *ServerOps) HandleRunRollingPatch(w http.ResponseWriter, r *http.Request) {
	var body runBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.RollingID == "" {
		responder.SendError(w, http.StatusBadRequest, "rolling_id is required")
		return
	}
	ops, err := query.ListRollingOperations(db.DB, body.RollingID)
	if err != nil {
		responder.QueryError(w, err, "failed to load the rolling plan")
		return
	}
	if len(ops) == 0 {
		responder.SendError(w, http.StatusNotFound, "no such rolling plan")
		return
	}
	s.startRun(w, r, OP_PATCH, ops, body.ConfirmNames, body.AckUnmanagedVMs, body.MoveStateless)
}

// HandleListServerOperations GET /admin/servers/operations?server_id=&status=&kind=
func HandleListServerOperations(w http.ResponseWriter, r *http.Request) {
	sid, _ := strconv.Atoi(r.URL.Query().Get("server_id")) // absent or bad = every server
	var statuses []string
	if st := r.URL.Query().Get("status"); st != "" {
		statuses = strings.Split(st, ",")
	}
	var kinds []string
	if k := r.URL.Query().Get("kind"); k != "" {
		kinds = strings.Split(k, ",")
	}
	ops, err := query.ListServerOperationsFiltered(db.DB, sid, statuses, kinds, 50)
	if err != nil {
		responder.QueryError(w, err, "failed to list operations")
		return
	}
	responder.New(w, ops)
}

// HandleGetServerOperation GET /admin/servers/operations/{op_id}
func HandleGetServerOperation(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(mux.Vars(r)["op_id"])
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, "invalid operation id")
		return
	}
	op, err := query.GetServerOperation(db.DB, id)
	if errors.Is(err, query.ErrNotFound) {
		responder.SendError(w, http.StatusNotFound, "operation not found")
		return
	}
	if err != nil {
		responder.QueryError(w, err, "failed to get operation")
		return
	}
	responder.New(w, op)
}
