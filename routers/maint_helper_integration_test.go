//go:build integration

package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// APL-931: host_capacity's maint_helper and maint_helper_version are stored
// on the server and shown by GET /admin/servers/{id}, with
// maint_helper_outdated.
func TestMaintHelperIngestAndDetail(t *testing.T) {
	conn := guardDB(t)
	srvID, err := query.CreateServer(conn, query.CreateServerRequest{Name: "sterling", Hostname: "STERLING"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("UPDATE servers SET agent_version = 'v0.0.16' WHERE id = ?", srvID); err != nil {
		t.Fatal(err)
	}
	h := &ServerHandler{HostHub: socket.NewHostHub(), AdminHub: socket.NewAdminHub(), Live: NewServerLiveSamples()}
	capacity := func(c socket.HostCapacity) {
		t.Helper()
		b, err := json.Marshal(map[string]any{"type": socket.MsgHostCapacity, "payload": c})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.HandleHostMessage(context.Background(), srvID, socket.IncomingMessage{Type: socket.MsgHostCapacity, Raw: b}); err != nil {
			t.Fatal(err)
		}
	}
	detail := func() map[string]any {
		t.Helper()
		r := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/admin/servers/x", nil), map[string]string{"id": strconv.Itoa(srvID)})
		w := httptest.NewRecorder()
		h.HandleGetServer(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("detail: %d %s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body["data"].(map[string]any)["server"].(map[string]any)
	}
	check := func(name string, helper, version any, outdated bool) {
		t.Helper()
		s := detail()
		if s["maint_helper"] != helper || s["maint_helper_version"] != version || s["maint_helper_outdated"] != outdated {
			t.Errorf("%s: maint_helper %v, version %v, outdated %v", name, s["maint_helper"], s["maint_helper_version"], s["maint_helper_outdated"])
		}
	}

	check("never reported", nil, nil, false)
	capacity(socket.HostCapacity{MaintHelper: "present", MaintHelperVersion: "v0.0.15"})
	check("present, behind the agent", "present", "v0.0.15", true)
	capacity(socket.HostCapacity{MaintHelper: "present", MaintHelperVersion: "v0.0.16"})
	check("present, current", "present", "v0.0.16", false)
	capacity(socket.HostCapacity{MaintHelper: "missing"})
	check("missing", "missing", nil, false)
	capacity(socket.HostCapacity{})
	check("an older agent", nil, nil, false)
}

// A patch run on a server whose helper is missing answers 409 4114
// maint_helper_missing (with the usual refusals) and starts nothing.
func TestRunRouteAnswersMaintHelperMissing(t *testing.T) {
	f := newFakeMover()
	ops, _, sid := moveTestOps(t, f)
	ops.plan = func(kind string, srv *structs.Server, rolling map[int]bool, move bool) (ServerOpPlan, error) {
		in := moveFixture()
		in.Kind = kind
		in.Server.ID, in.Server.Name, in.Server.MaintHelper = srv.ID, srv.Name, srv.MaintHelper
		in.Observed, in.LatticeVMs = nil, nil
		in.Stacks, in.Databases = map[int][]structs.Stack{}, map[int][]string{}
		return BuildServerOpPlan(in), nil
	}
	missing := socket.MaintHelperMissing
	if err := query.SetServerMaintHelper(db.DB, sid, &missing, nil); err != nil {
		t.Fatal(err)
	}
	srv, err := query.GetServerByID(db.DB, sid)
	if err != nil {
		t.Fatal(err)
	}
	planned, plans, err := ops.CreatePlans(OP_PATCH, []*structs.Server{srv}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if plans[0].Ready || derefStr(plans[0].MaintHelper) != "missing" {
		t.Fatalf("plan: ready %v maint_helper %v blockers %v", plans[0].Ready, plans[0].MaintHelper, plans[0].Blockers)
	}
	b, _ := json.Marshal(map[string]any{"plan_id": planned[0].PlanID, "confirm_name": "sterling", "ack_unmanaged_vms": true})
	req := mux.SetURLVars(httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(b)), map[string]string{"id": fmt.Sprint(sid)})
	w := httptest.NewRecorder()
	ops.HandleRunPatch(w, req)
	var out struct {
		ErrorCode int `json:"error_code"`
		Data      struct {
			Code     string           `json:"code"`
			Servers  []map[string]any `json:"servers"`
			Refusals map[string]any   `json:"refusals"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out) // checked through the fields below
	if w.Code != http.StatusConflict || out.ErrorCode != 4114 || out.Data.Code != "maint_helper_missing" ||
		len(out.Data.Servers) != 1 || out.Data.Servers[0]["name"] != "sterling" || out.Data.Refusals["sterling"] == nil {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	if op, err := query.GetServerOperation(db.DB, planned[0].ID); err != nil || op.Status != OPS_PLANNED {
		t.Errorf("the operation did not start: %+v %v", op, err)
	}
}
