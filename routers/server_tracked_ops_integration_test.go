//go:build integration

package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/gorilla/mux"
)

type fakeHosts struct {
	mu        sync.Mutex
	connected map[int]bool
	sent      []socket.Envelope
}

func (f *fakeHosts) IsConnected(id int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[id]
}

func (f *fakeHosts) SendJSONToHost(id int, v any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, v.(socket.Envelope))
	return nil
}

// APL-1024: agent update and image build routes, their refusals, the
// operation row and step log built from host_job_status, the timeout sweep
// and agent_outdated on the server list.
func TestTrackedOperationsFlow(t *testing.T) {
	conn := guardDB(t)
	mk := func(name, version, modules string) int {
		t.Helper()
		id, err := query.CreateServer(conn, query.CreateServerRequest{Name: name, Hostname: strings.ToUpper(name), AgentVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.Exec("UPDATE servers SET writable_modules = ? WHERE id = ?", modules, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sterling := mk("sterling", "v1.3.0", `["hyperv","agent.update"]`)
	waterfall := mk("waterfall", "v1.5.0", `["agent.update","images.build"]`)

	hosts := &fakeHosts{connected: map[int]bool{}}
	gh := &fakeGitHub{tag: "v1.4.0"}
	releases := &ReleaseResolver{Client: gh.client()}
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	tr := &TrackedOps{Hosts: hosts, Releases: releases, Now: func() time.Time { return now }}

	call := func(h http.HandlerFunc, server int, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
		r = mux.SetURLVars(r, map[string]string{"id": strconv.Itoa(server)})
		w := httptest.NewRecorder()
		h(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	reason := func(out map[string]any) any {
		d, _ := out["data"].(map[string]any)
		return d["reason"]
	}

	// Refusals: disconnected, module not writable, bad input, downgrade.
	if code, out := call(tr.HandleAgentUpdate, sterling, `{"version":"v1.4.0"}`); code != http.StatusConflict || reason(out) != "disconnected" {
		t.Fatalf("disconnected: %d %v", code, out)
	}
	hosts.connected[sterling], hosts.connected[waterfall] = true, true
	if code, out := call(tr.HandleImageBuild, sterling, `{"image":"ubuntu-2404"}`); code != http.StatusConflict || reason(out) != socket.HostErrModuleNotWritable {
		t.Fatalf("images.build not writable: %d %v", code, out)
	}
	if code, _ := call(tr.HandleImageBuild, waterfall, `{"image":"windows-2025"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown image: %d", code)
	}
	if code, _ := call(tr.HandleImageBuild, waterfall, `{"image":"ubuntu-2404","runner_ref":"main"}`); code != http.StatusBadRequest {
		t.Fatalf("bad runner_ref: %d", code)
	}
	if code, _ := call(tr.HandleAgentUpdate, sterling, `{"version":"1.4"}`); code != http.StatusBadRequest {
		t.Fatalf("bad version: %d", code)
	}
	if code, out := call(tr.HandleAgentUpdate, waterfall, `{"version":"v1.4.0"}`); code != http.StatusBadRequest || reason(out) != socket.HostErrDowngradeRefused {
		t.Fatalf("downgrade without allow_downgrade: %d %v", code, out)
	}
	if len(hosts.sent) != 0 {
		t.Fatalf("nothing is sent for a refusal: %v", hosts.sent)
	}

	// Update to the latest release (resolved from the redirect).
	code, out := call(tr.HandleAgentUpdate, sterling, ``)
	if code != http.StatusOK {
		t.Fatalf("agent update: %d %v", code, out)
	}
	data := out["data"].(map[string]any)
	opID := int(data["id"].(float64))
	jobID, _ := data["job_id"].(string)
	if data["kind"] != OP_AGENT_UPDATE || data["status"] != OPS_RUNNING || !strings.HasPrefix(jobID, "srvjob-") || len(hosts.sent) != 1 {
		t.Fatalf("op %v, sent %v", data, hosts.sent)
	}
	cmd := hosts.sent[0]
	if cmd.Type != socket.MsgHostUpdate || cmd.Payload["version"] != "v1.4.0" || cmd.Payload["job_id"] != jobID {
		t.Fatalf("host_update %+v", cmd)
	}
	if code, out := call(tr.HandleAgentUpdate, sterling, `{"version":"v1.4.0"}`); code != http.StatusConflict || reason(out) != "busy" {
		t.Fatalf("a second operation on the server: %d %v", code, out)
	}

	// host_job_status: another server's report is ignored; steps are logged
	// once each; the new agent's success finishes it; a late report changes
	// nothing.
	report := func(server int, status, step, errCode, detail string) {
		t.Helper()
		j := socket.HostJobStatus{JobID: jobID, Kind: socket.MsgHostUpdate, Step: step, Status: status, Error: errCode}
		if detail != "" {
			j.Detail = json.RawMessage(detail)
		}
		if !tr.OnJobStatus(context.Background(), server, j) {
			t.Fatal("a srvjob- job is tracked")
		}
	}
	steps := func(id int) []query.OpStep {
		t.Helper()
		op, err := query.GetServerOperation(db.DB, id)
		if err != nil {
			t.Fatal(err)
		}
		var s []query.OpStep
		if len(op.Steps) > 0 {
			if err := json.Unmarshal(op.Steps, &s); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	report(waterfall, "failed", "", "vm_busy", "")
	report(sterling, "running", socket.HostStepDownloading, "", "")
	report(sterling, "running", socket.HostStepDownloading, "", "")
	report(sterling, "running", socket.HostStepVerifying, "", "")
	if s := steps(opID); len(s) != 2 || s[0].Step != socket.HostStepDownloading || s[1].Step != socket.HostStepVerifying {
		t.Fatalf("steps %+v", s)
	}
	report(sterling, "succeeded", socket.HostStepRestarting, "", `{"version":"v1.4.0","from_version":"v1.3.0","starts":1}`)
	report(sterling, "failed", socket.HostStepRestarting, socket.HostErrUpdateRolledBack, "")
	op, err := query.GetServerOperation(db.DB, opID)
	if err != nil || op.Status != OPS_SUCCEEDED || op.FinishedAt == nil || !strings.Contains(string(op.Report), `"from_version":"v1.3.0"`) {
		t.Fatalf("finished %+v %s (%v)", op, op.Report, err)
	}
	if s := steps(opID); len(s) != 3 || s[2].Status != "ok" {
		t.Fatalf("final step %+v", s)
	}
	if tr.OnJobStatus(context.Background(), sterling, socket.HostJobStatus{JobID: "srvop-1-x-y"}) {
		t.Fatal("patch jobs are not tracked here")
	}

	// Image build: progress kept in the report, then the sweep times it out.
	code, out = call(tr.HandleImageBuild, waterfall, `{"image":"ubuntu-2404","runner_ref":"v0.9.0"}`)
	if code != http.StatusOK {
		t.Fatalf("image build: %d %v", code, out)
	}
	data = out["data"].(map[string]any)
	buildID := int(data["id"].(float64))
	jobID = data["job_id"].(string)
	if cmd := hosts.sent[1]; cmd.Type != socket.MsgImageBuild || cmd.Payload["image"] != "ubuntu-2404" || cmd.Payload["runner_ref"] != "v0.9.0" {
		t.Fatalf("image_build %+v", cmd)
	}
	report(waterfall, "running", socket.HostStepBuild, "", `{"line":"[10:01:00] booting","minutes":1,"state":"Running"}`)
	report(waterfall, "running", socket.HostStepBuild, "", `{"line":"[10:02:00] provisioning","minutes":2,"state":"Running"}`)
	op, _ = query.GetServerOperation(db.DB, buildID)
	if s := steps(buildID); len(s) != 1 || !strings.Contains(string(op.Report), "provisioning") {
		t.Fatalf("one build step, latest progress: %+v %s", s, op.Report)
	}
	now = now.Add(ImageBuildTimeout - time.Minute)
	tr.Sweep(context.Background())
	if op, _ = query.GetServerOperation(db.DB, buildID); op.Status != OPS_RUNNING {
		t.Fatalf("not yet timed out: %s", op.Status)
	}
	now = now.Add(2 * time.Minute)
	tr.Sweep(context.Background())
	if op, _ = query.GetServerOperation(db.DB, buildID); op.Status != OPS_FAILED || op.Error == nil || !strings.HasPrefix(*op.Error, TrackedErrTimedOut) {
		t.Fatalf("timed out: %+v", op)
	}
	if ops, err := query.ListServerOperationsFiltered(db.DB, 0, nil, []string{OP_IMAGE_BUILD}, 10); err != nil || len(ops) != 1 {
		t.Fatalf("kind filter: %v %v", ops, err)
	}

	// The server list shows the latest release and who is behind it.
	h := &ServerHandler{HostHub: socket.NewHostHub(), AdminHub: socket.NewAdminHub(), Live: NewServerLiveSamples(), Releases: releases}
	w := httptest.NewRecorder()
	h.HandleListServers(w, httptest.NewRequest(http.MethodGet, "/", nil))
	var list struct {
		Data []struct {
			Name          string  `json:"name"`
			Latest        *string `json:"agent_latest_version"`
			AgentOutdated bool    `json:"agent_outdated"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Data) != 2 {
		t.Fatalf("list %s (%v)", w.Body.String(), err)
	}
	for _, s := range list.Data {
		if s.Latest == nil || *s.Latest != "v1.4.0" || s.AgentOutdated != (s.Name == "sterling") {
			t.Errorf("%s: latest %v outdated %v", s.Name, s.Latest, s.AgentOutdated)
		}
	}
	if gh.n() != 1 {
		t.Errorf("one release lookup for everything (cached): %d", gh.n())
	}
}
