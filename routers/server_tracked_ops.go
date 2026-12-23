package routers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// Agent self-update and golden-image builds (APL-1024). Each is one host
// command that runs on the host; the API records it as a server_operations
// row (kind agent_update / image_build) with the step log from the host's
// host_job_status reports. Unlike patch runs they take no server down, so
// they exclude only other operations on the same server, and an API
// restart does not interrupt them: the host still reports (for an update,
// the NEW agent reports success after it reconnects).

// Tracked operation kinds.
const (
	OP_AGENT_UPDATE = "agent_update"
	OP_IMAGE_BUILD  = "image_build"
)

// Events (service lattice-api). The failed ones have P2 rules.
const (
	EvAgentUpdateStarted   = "server.agent.update.started"
	EvAgentUpdateSucceeded = "server.agent.update.succeeded"
	EvAgentUpdateFailed    = "server.agent.update.failed"
	EvImageBuildStarted    = "server.image.build.started"
	EvImageBuildSucceeded  = "server.image.build.succeeded"
	EvImageBuildFailed     = "server.image.build.failed"
)

// Timeouts after which a tracked operation the host never finished is
// failed (error timed_out). An update downloads for up to 10 min and the new
// agent has 5 min to connect after the swap; a build has 60 min on the host.
const (
	AgentUpdateTimeout = 30 * time.Minute
	ImageBuildTimeout  = 75 * time.Minute
	TrackedErrTimedOut = "timed_out"
)

// BuildableImages are the golden images image_build accepts (lattice-host
// imagebuild: ubuntu-2404 only).
var BuildableImages = []string{"ubuntu-2404"}

const trackedJobPrefix = "srvjob-"

// HostCommander is what TrackedOps needs of the host hub.
type HostCommander interface {
	IsConnected(serverID int) bool
	SendJSONToHost(serverID int, v any) error
}

// TrackedOps starts agent updates and image builds and follows their
// host_job_status reports.
type TrackedOps struct {
	Hosts    HostCommander
	Releases *ReleaseResolver
	Now      func() time.Time
}

func (t *TrackedOps) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

type trackedKind struct {
	module, msgType                        string
	started, succeeded, failed, verb, noun string
	timeout                                time.Duration
}

var trackedKinds = map[string]trackedKind{
	OP_AGENT_UPDATE: {module: socket.HostModuleAgentUpdate, msgType: socket.MsgHostUpdate,
		started: EvAgentUpdateStarted, succeeded: EvAgentUpdateSucceeded, failed: EvAgentUpdateFailed,
		verb: "agent update", noun: "an agent update", timeout: AgentUpdateTimeout},
	OP_IMAGE_BUILD: {module: socket.HostModuleImagesBuild, msgType: socket.MsgImageBuild,
		started: EvImageBuildStarted, succeeded: EvImageBuildSucceeded, failed: EvImageBuildFailed,
		verb: "image build", noun: "an image build", timeout: ImageBuildTimeout},
}

// serverModuleWritable reports whether the host lists module in its
// writable_modules.
func serverModuleWritable(s *structs.Server, module string) bool {
	var mods []string
	if json.Unmarshal(s.WritableModules, &mods) != nil {
		return false
	}
	return slices.Contains(mods, module)
}

// TrackedRefusal is why an agent update or image build cannot start now
// ("" when it can): the module is not writable, or the host is not
// connected. A running operation on the server is checked atomically when
// the row is inserted.
func TrackedRefusal(s *structs.Server, module string, connected bool) (reason, msg string) {
	if !serverModuleWritable(s, module) {
		return socket.HostErrModuleNotWritable, "the host does not allow " + module + ": add it to writable_modules in the host's host.yaml"
	}
	if !connected {
		return "disconnected", "the host is not connected"
	}
	return "", ""
}

func refuse(w http.ResponseWriter, s *structs.Server, reason, msg string, extra map[string]any) {
	data := map[string]any{"reason": reason, "server_id": s.ID}
	for k, v := range extra {
		data[k] = v
	}
	responder.SendErrorWithData(w, http.StatusConflict, msg, 1000, data)
}

func newTrackedJobID(planID string) string { return trackedJobPrefix + planID }

// start records the operation and sends the host command.
func (t *TrackedOps) start(w http.ResponseWriter, r *http.Request, s *structs.Server, kind string, plan map[string]any, cmd func(jobID string) any) {
	k := trackedKinds[kind]
	if reason, msg := TrackedRefusal(s, k.module, t.Hosts.IsConnected(s.ID)); reason != "" {
		refuse(w, s, reason, msg, map[string]any{"module": k.module})
		return
	}
	planID := newUUID()
	jobID := newTrackedJobID(planID)
	planJSON, _ := json.Marshal(plan) // plain values
	now := t.now()
	id, ok, err := query.InsertTrackedOperation(db.DB, query.ServerOperation{PlanID: planID, Kind: kind, ServerID: s.ID,
		Plan: planJSON, JobID: &jobID, CreatedByUserID: opUserID(r)}, now)
	if err != nil {
		responder.QueryError(w, err, "failed to record the operation")
		return
	}
	if !ok {
		refuse(w, s, "busy", "another operation is running or queued on this server", nil)
		return
	}
	b, _ := json.Marshal(cmd(jobID)) // plain struct
	var payload map[string]any
	_ = json.Unmarshal(b, &payload)
	if err := t.Hosts.SendJSONToHost(s.ID, socket.NewCommand(r.Context(), k.msgType, payload)); err != nil {
		msg := "could not send " + k.msgType + ": " + err.Error()
		failed := OPS_FAILED
		_, _ = query.FinishTrackedOperation(db.DB, id, failed, &msg, nil, now) // best effort; the host never got it
		refuse(w, s, "disconnected", "the host is not connected", nil)
		return
	}
	fields := logger.F{"operation_id": id, "server_id": s.ID, "server_name": s.Name, "kind": kind, "job_id": jobID}
	for k, v := range plan {
		fields[k] = v
	}
	logger.EventCtx(r.Context(), logger.LevelInfo, k.started, "server", k.verb+" started", fields)
	d, _ := json.Marshal(fields) // plain values
	ds := string(d)
	sid := s.ID
	logAudit(r, kind+"_start", "server", &sid, &ds)
	op, err := query.GetServerOperation(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to read the operation")
		return
	}
	responder.New(w, op, k.verb+" started")
}

// HandleAgentUpdate POST /admin/servers/{id}/agent/update {version?,
// allow_downgrade?} (session admin): replace the host agent with a
// lattice-host release, the latest when version is omitted.
func (t *TrackedOps) HandleAgentUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body struct {
		Version        string `json:"version"`
		AllowDowngrade bool   `json:"allow_downgrade"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		responder.BadBody(w, err)
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	// Refuse before asking GitHub for the latest release.
	if reason, msg := TrackedRefusal(s, socket.HostModuleAgentUpdate, t.Hosts.IsConnected(s.ID)); reason != "" {
		refuse(w, s, reason, msg, map[string]any{"module": socket.HostModuleAgentUpdate})
		return
	}
	version := strings.TrimSpace(body.Version)
	if version == "" {
		latest, err := t.Releases.Latest(r.Context())
		if err != nil {
			responder.SendError(w, http.StatusBadGateway, "could not resolve the latest lattice-host release: pass version", err)
			return
		}
		version = latest
	}
	if !ValidReleaseVersion(version) {
		responder.SendError(w, http.StatusBadRequest, "version must be a release tag vX.Y.Z")
		return
	}
	from := derefStr(s.AgentVersion)
	if c, known := CompareVersions(version, from); known && c < 0 && !body.AllowDowngrade {
		responder.SendErrorWithData(w, http.StatusBadRequest, "the host runs a newer agent: set allow_downgrade to go back", 1000,
			map[string]any{"reason": socket.HostErrDowngradeRefused, "agent_version": from, "version": version})
		return
	}
	plan := map[string]any{"version": version, "from_version": from}
	if body.AllowDowngrade {
		plan["allow_downgrade"] = true
	}
	t.start(w, r, s, OP_AGENT_UPDATE, plan, func(jobID string) any {
		return socket.HostUpdate{JobID: jobID, Version: version, AllowDowngrade: body.AllowDowngrade}
	})
}

// ValidRunnerRef: "" or "latest" (the default) or a release tag.
func ValidRunnerRef(ref string) bool { return ref == "" || ref == "latest" || ValidReleaseVersion(ref) }

// HandleImageBuild POST /admin/servers/{id}/images/build {image,
// runner_ref?} (session admin): rebuild a golden image on the host.
func (t *TrackedOps) HandleImageBuild(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body struct {
		Image     string `json:"image"`
		RunnerRef string `json:"runner_ref"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if !slices.Contains(BuildableImages, body.Image) {
		responder.SendError(w, http.StatusBadRequest, "image must be one of: "+strings.Join(BuildableImages, ", "))
		return
	}
	if !ValidRunnerRef(body.RunnerRef) {
		responder.SendError(w, http.StatusBadRequest, "runner_ref must be latest or a release tag vX.Y.Z")
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	ref := body.RunnerRef
	if ref == "" {
		ref = "latest"
	}
	t.start(w, r, s, OP_IMAGE_BUILD, map[string]any{"image": body.Image, "runner_ref": ref}, func(jobID string) any {
		return socket.ImageBuild{JobID: jobID, Image: body.Image, RunnerRef: ref}
	})
}

// ---- host reports ----

// OnJobStatus applies a host_job_status for an agent update or image build
// job, and reports false for other jobs.
func (t *TrackedOps) OnJobStatus(ctx context.Context, serverID int, j socket.HostJobStatus) bool {
	if !strings.HasPrefix(j.JobID, trackedJobPrefix) {
		return false
	}
	op, err := query.GetServerOperationByJobID(db.DB, j.JobID)
	if err != nil {
		logger.WarnCtx(ctx, "server", "host reported an unknown tracked job", logger.F{"server_id": serverID, "job_id": j.JobID, "error": err})
		return true
	}
	if op.ServerID != serverID {
		logger.WarnCtx(ctx, "server", "host reported another server's job", logger.F{"server_id": serverID, "job_id": j.JobID, "operation_id": op.ID})
		return true
	}
	if op.Status != OPS_RUNNING {
		return true
	}
	var detail map[string]any
	if len(j.Detail) > 0 {
		_ = json.Unmarshal(j.Detail, &detail) // a bad detail is logged as none
	}
	now := t.now()
	switch j.Status {
	case "running":
		if j.Step != "" && (op.Step == nil || *op.Step != j.Step) {
			step := j.Step
			if err := query.AppendServerOperationStep(db.DB, op.ID, query.OpStep{Step: step, Status: "started", Detail: detail, At: now}); err != nil {
				logger.WarnCtx(ctx, "server", "could not log the operation step", logger.F{"operation_id": op.ID, "error": err})
			}
			_ = query.UpdateServerOperation(db.DB, op.ID, query.OpUpdate{Step: &step}) // the step log above is what matters
		}
		// A build reports progress every 15 s; keep only the latest.
		if op.Kind == OP_IMAGE_BUILD && detail != nil {
			b, _ := json.Marshal(map[string]any{"progress": detail}) // decoded JSON re-encodes
			_ = query.UpdateServerOperation(db.DB, op.ID, query.OpUpdate{Report: b})
		}
	case "succeeded":
		t.finish(ctx, op, OPS_SUCCEEDED, j.Step, "", detail, now)
	case "failed":
		t.finish(ctx, op, OPS_FAILED, j.Step, j.Error, detail, now)
	}
	return true
}

// TrackedFailureMessage is the operation's error text: the host's error code
// and its message when it sent one.
func TrackedFailureMessage(code string, detail map[string]any) string {
	if code == "" {
		code = "failed"
	}
	for _, k := range []string{"message", "reason", "error"} {
		if m, ok := detail[k].(string); ok && m != "" {
			return code + ": " + m
		}
	}
	return code
}

// finish ends an operation once: the report, the step log, the event and
// the audit entry.
func (t *TrackedOps) finish(ctx context.Context, op *query.ServerOperation, status, step, code string, detail map[string]any, now time.Time) {
	k := trackedKinds[op.Kind]
	report := map[string]any{"status": status}
	for key, v := range detail {
		report[key] = v
	}
	var msg *string
	if status != OPS_SUCCEEDED {
		m := TrackedFailureMessage(code, detail)
		msg = &m
		report["error"] = code
	}
	b, _ := json.Marshal(report) // decoded JSON and plain values
	ok, err := query.FinishTrackedOperation(db.DB, op.ID, status, msg, b, now)
	if err != nil {
		logger.ErrorCtx(ctx, "server", "could not finish operation", logger.F{"operation_id": op.ID, "error": err})
		return
	}
	if !ok {
		return // finished already
	}
	if step == "" {
		step = op.Kind
	}
	stepStatus := "ok"
	if status != OPS_SUCCEEDED {
		stepStatus = "failed"
	}
	if err := query.AppendServerOperationStep(db.DB, op.ID, query.OpStep{Step: step, Status: stepStatus, Detail: detail, At: now}); err != nil {
		logger.WarnCtx(ctx, "server", "could not log the operation step", logger.F{"operation_id": op.ID, "error": err})
	}

	f := logger.F{"operation_id": op.ID, "server_id": op.ServerID, "kind": op.Kind, "status": status, "job_id": derefStr(op.JobID)}
	if s, err := query.GetServerByID(db.DB, op.ServerID); err == nil {
		f["server_name"] = s.Name
	}
	var plan map[string]any
	_ = json.Unmarshal(op.Plan, &plan) // stored by start
	for key, v := range plan {
		f[key] = v
	}
	// Small result fields only: a build's console stays in the report.
	for _, key := range []string{"version", "from_version", "noop", "build_dir", "runner_ref", "minutes", "image"} {
		if v, ok := detail[key]; ok {
			f["result_"+key] = v
		}
	}
	level, name, text := logger.LevelInfo, k.succeeded, k.verb+" succeeded"
	if status != OPS_SUCCEEDED {
		level, name, text = logger.LevelError, k.failed, k.verb+" failed"
		f["error"], f["message"], f["priority"] = code, *msg, P2
	}
	logger.EventCtx(ctx, level, name, "server", text, f)
	d, _ := json.Marshal(f) // plain values
	ds := string(d)
	sid := op.ServerID
	if err := query.CreateAuditLog(db.DB, query.CreateAuditLogRequest{UserID: op.CreatedByUserID, Action: op.Kind + "_" + status,
		ResourceType: "server", ResourceID: &sid, Details: &ds}); err != nil {
		logger.WarnCtx(ctx, "server", "operation audit write failed", logger.F{"operation_id": op.ID, "error": err})
	}
}

// Sweep fails tracked operations the host never finished within their
// kind's timeout.
func (t *TrackedOps) Sweep(ctx context.Context) {
	now := t.now()
	for kind, k := range trackedKinds {
		ops, err := query.ListRunningOperationsOfKinds(db.DB, []string{kind}, now.Add(-k.timeout))
		if err != nil {
			logger.WarnCtx(ctx, "server", "could not list running operations", logger.F{"kind": kind, "error": err})
			continue
		}
		for i := range ops {
			t.finish(ctx, &ops[i], OPS_FAILED, "", TrackedErrTimedOut,
				map[string]any{"message": "the host did not finish " + k.noun + " within " + k.timeout.String()}, now)
		}
	}
}

// Run sweeps once a minute until ctx ends.
func (t *TrackedOps) Run(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				func() {
					defer logger.Recover("tracked-ops")
					t.Sweep(ctx)
				}()
			}
		}
	}()
}
