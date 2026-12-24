package routers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/aidenappl/lattice-api/tools"
	"github.com/gorilla/mux"
)

// HOST_JOIN_TOKEN_TTL is how long an enrolment token stays usable.
const HOST_JOIN_TOKEN_TTL = 30 * time.Minute

// ServerLiveSamples keeps each server's latest host_metrics sample in memory
// (APL-923). Metrics are persisted by T2 (APL-925); until then this feeds the
// live gauges on GET /admin/servers/{id}.
type ServerLiveSamples struct {
	mu sync.RWMutex
	m  map[int]ServerLiveSample
}

// ServerLiveSample is one host_metrics payload and when it arrived.
type ServerLiveSample struct {
	ReceivedAt time.Time          `json:"received_at"`
	Metrics    socket.HostMetrics `json:"metrics"`
}

func NewServerLiveSamples() *ServerLiveSamples {
	return &ServerLiveSamples{m: map[int]ServerLiveSample{}}
}

func (l *ServerLiveSamples) Set(serverID int, m socket.HostMetrics) {
	l.mu.Lock()
	l.m[serverID] = ServerLiveSample{ReceivedAt: time.Now().UTC(), Metrics: m}
	l.mu.Unlock()
}

func (l *ServerLiveSamples) Get(serverID int) (ServerLiveSample, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	s, ok := l.m[serverID]
	return s, ok
}

func (l *ServerLiveSamples) Delete(serverID int) {
	l.mu.Lock()
	delete(l.m, serverID)
	l.mu.Unlock()
}

// ServerHandler holds the host hub (refresh commands, disconnect on delete),
// the admin hub (server_updated broadcasts) and the live samples.
type ServerHandler struct {
	HostHub  *socket.HostHub
	AdminHub *socket.AdminHub
	Live     *ServerLiveSamples
	// Agg folds host_metrics into stored 1-minute rows (APL-925); nil keeps
	// metrics in memory only.
	Agg *MetricsAggregator
	// VMs applies host_job_status reports for VM jobs (APL-930); nil only
	// logs them.
	VMs *VMService
	// Ops runs patch and rearm operations (APL-931); it takes their
	// host_job_status reports.
	Ops *ServerOps
	// Tracked starts agent updates and image builds and takes their
	// host_job_status reports (APL-1024).
	Tracked *TrackedOps
	// Releases resolves the latest lattice-host release for
	// agent_latest_version / agent_outdated (APL-1024); nil leaves them unknown.
	Releases *ReleaseResolver
}

func serverIDVar(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || id <= 0 {
		responder.SendError(w, http.StatusBadRequest, "invalid server id")
		return 0, false
	}
	return id, true
}

// serverOrError loads an active server, writing the error response itself.
func serverOrError(w http.ResponseWriter, id int) (*structs.Server, bool) {
	s, err := query.GetServerByID(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to get server")
		return nil, false
	}
	return s, true
}

// ServerView is a server with its connection state.
type ServerView struct {
	structs.Server
	Connected bool `json:"connected"`
	// ImageNames are the distinct golden images the host last reported
	// (APL-1017); the detail response carries the full list as images.
	ImageNames []string `json:"image_names"`
	// AgentLatestVersion is the latest lattice-host release (null until
	// resolved); AgentOutdated is whether agent_version is behind it
	// (APL-1024).
	AgentLatestVersion *string `json:"agent_latest_version"`
	AgentOutdated      bool    `json:"agent_outdated"`
	// MaintHelperOutdated: the SYSTEM maintenance helper is present but its
	// copy is not the agent's release (APL-931; see MaintHelperOutdated).
	MaintHelperOutdated bool `json:"maint_helper_outdated"`
}

// view builds a ServerView.
func (h *ServerHandler) view(s structs.Server, imageNames []string) ServerView {
	v := ServerView{Server: s, Connected: h.HostHub.IsConnected(s.ID), ImageNames: imageNames, MaintHelperOutdated: MaintHelperOutdated(&s)}
	if latest := h.Releases.Peek(); latest != "" {
		v.AgentLatestVersion = &latest
		v.AgentOutdated = AgentOutdated(s.AgentVersion, latest)
	}
	return v
}

// HandleListServers GET /admin/servers
func (h *ServerHandler) HandleListServers(w http.ResponseWriter, r *http.Request) {
	servers, err := query.ListServers(db.DB)
	if err != nil {
		responder.QueryError(w, err, "failed to list servers")
		return
	}
	images, err := query.ListImageNamesByServer(db.DB)
	if err != nil {
		responder.QueryError(w, err, "failed to list server images")
		return
	}
	out := make([]ServerView, 0, len(servers))
	for _, s := range servers {
		names := images[s.ID]
		if names == nil {
			names = []string{}
		}
		out = append(out, h.view(s, names))
	}
	responder.New(w, out)
}

// capacitySummary computes the summary from the stored capacity report and
// observed VMs, or nil when the host has not reported capacity yet.
func capacitySummary(s *structs.Server) (*ServerCapacitySummary, error) {
	snap, err := query.GetServerCapacity(db.DB, s.ID)
	if err != nil {
		if errors.Is(err, query.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var c socket.HostCapacity
	if err := json.Unmarshal(snap.Data, &c); err != nil {
		return nil, err
	}
	vms, err := query.ListServerVMs(db.DB, s.ID)
	if err != nil {
		return nil, err
	}
	sum := ComputeServerCapacity(c.LogicalProcessors, s.CPUOvercommitRatio, c.MemoryTotalMB, int64(s.RAMReserveMB), vms)
	return &sum, nil
}

// HandleGetServer GET /admin/servers/{id}: the server, its live sample, a
// capacity summary and the golden images the host last reported.
func (h *ServerHandler) HandleGetServer(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	sum, err := capacitySummary(s)
	if err != nil {
		responder.QueryError(w, err, "failed to compute server capacity")
		return
	}
	images, err := query.ListServerImages(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to list server images")
		return
	}
	names := []string{}
	for _, im := range images {
		if len(names) == 0 || names[len(names)-1] != im.Name {
			names = append(names, im.Name)
		}
	}
	out := map[string]any{
		"server":    h.view(*s, names),
		"images":    images,
		"live":      nil,
		"capacity":  sum,
		"connected": h.HostHub.IsConnected(id),
	}
	if live, ok := h.Live.Get(id); ok {
		out["live"] = live
	}
	responder.New(w, out)
}

// HandleGetServerInventory GET /admin/servers/{id}/inventory
func HandleGetServerInventory(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	inv, err := query.GetServerInventory(db.DB, id)
	if errors.Is(err, query.ErrNotFound) {
		responder.New(w, nil, "no inventory reported yet")
		return
	}
	if err != nil {
		responder.QueryError(w, err, "failed to get inventory")
		return
	}
	responder.New(w, inv)
}

// HandleGetServerHealth GET /admin/servers/{id}/health
func HandleGetServerHealth(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	checks, err := query.ListServerHealthChecks(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to get health checks")
		return
	}
	responder.New(w, checks)
}

// HandleGetServerUpdates GET /admin/servers/{id}/updates: pending, history and
// the latest check status.
func HandleGetServerUpdates(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	updates, err := query.ListServerUpdates(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to list updates")
		return
	}
	pending, history := []structs.ServerUpdate{}, []structs.ServerUpdate{}
	for _, u := range updates {
		if u.State == structs.UPDATE_STATE_PENDING {
			pending = append(pending, u)
		} else {
			history = append(history, u)
		}
	}
	status, err := query.GetServerUpdateStatus(db.DB, id)
	if err != nil && !errors.Is(err, query.ErrNotFound) {
		responder.QueryError(w, err, "failed to get update status")
		return
	}
	responder.New(w, map[string]any{"pending": pending, "history": history, "status": status})
}

// HandleGetServerCapacity GET /admin/servers/{id}/capacity: the raw report
// and the computed summary.
func HandleGetServerCapacity(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	snap, err := query.GetServerCapacity(db.DB, id)
	if err != nil && !errors.Is(err, query.ErrNotFound) {
		responder.QueryError(w, err, "failed to get capacity")
		return
	}
	sum, err := capacitySummary(s)
	if err != nil {
		responder.QueryError(w, err, "failed to compute server capacity")
		return
	}
	responder.New(w, map[string]any{"report": snap, "summary": sum})
}

// HandleGetServerVMs GET /admin/servers/{id}/vms
func HandleGetServerVMs(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	vms, err := query.ListServerVMs(db.DB, id)
	if err != nil {
		responder.QueryError(w, err, "failed to list vms")
		return
	}
	responder.New(w, vms)
}

// HandleCreateHostJoinToken POST /admin/servers/join-tokens (session admin):
// a single-use enrolment token, valid 30 minutes. The plaintext is returned
// once.
func HandleCreateHostJoinToken(w http.ResponseWriter, r *http.Request) {
	plain, hash, err := tools.GenerateToken()
	if err != nil {
		responder.SendError(w, http.StatusInternalServerError, "failed to generate token", err)
		return
	}
	var createdBy *int
	if u, ok := middleware.GetUserFromContext(r.Context()); ok && u != nil {
		createdBy = &u.ID
	}
	expires := time.Now().UTC().Add(HOST_JOIN_TOKEN_TTL)
	if err := query.CreateHostJoinToken(db.DB, hash, createdBy, expires); err != nil {
		responder.QueryError(w, err, "failed to create join token")
		return
	}
	logAudit(r, "create_join_token", "server", nil, nil)
	responder.New(w, map[string]any{"token": plain, "expires_at": expires}, "join token created")
}

// updateServerBody is PATCH /admin/servers/{id}'s body.
type updateServerBody struct {
	Name               *string  `json:"name"`
	CPUOvercommitRatio *float64 `json:"cpu_overcommit_ratio"`
	RAMReserveMB       *int     `json:"ram_reserve_mb"`
	VMStoragePath      *string  `json:"vm_storage_path"`
	VMVSwitch          *string  `json:"vm_vswitch"`
}

func (b updateServerBody) validate() error {
	if b.Name != nil && (strings.TrimSpace(*b.Name) == "" || len(*b.Name) > 255) {
		return errors.New("name must be 1-255 characters")
	}
	if b.CPUOvercommitRatio != nil && (*b.CPUOvercommitRatio < 1 || *b.CPUOvercommitRatio > 16) {
		return errors.New("cpu_overcommit_ratio must be between 1 and 16")
	}
	if b.RAMReserveMB != nil && (*b.RAMReserveMB < 0 || *b.RAMReserveMB > 1<<20) {
		return errors.New("ram_reserve_mb must be between 0 and 1048576")
	}
	if b.VMStoragePath != nil && len(*b.VMStoragePath) > 512 {
		return errors.New("vm_storage_path is too long")
	}
	if b.VMVSwitch != nil && len(*b.VMVSwitch) > 255 {
		return errors.New("vm_vswitch is too long")
	}
	return nil
}

// HandleUpdateServer PATCH /admin/servers/{id} (session admin)
func (h *ServerHandler) HandleUpdateServer(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body updateServerBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if err := body.validate(); err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	if body.Name != nil {
		trimmed := strings.TrimSpace(*body.Name)
		body.Name = &trimmed
	}
	err := query.UpdateServer(db.DB, id, query.UpdateServerRequest{Name: body.Name, CPUOvercommitRatio: body.CPUOvercommitRatio,
		RAMReserveMB: body.RAMReserveMB, VMStoragePath: body.VMStoragePath, VMVSwitch: body.VMVSwitch})
	if errors.Is(err, query.ErrNoChanges) {
		responder.SendError(w, http.StatusBadRequest, "no fields to update")
		return
	}
	if err != nil {
		responder.QueryError(w, err, "failed to update server")
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	logAudit(r, "update", "server", &id, nil)
	h.AdminHub.BroadcastJSON(map[string]any{"type": "server_updated", "server_id": id})
	responder.New(w, s, "server updated")
}

// HandleRefreshServer POST /admin/servers/{id}/refresh {what} (editor): asks
// the host to report inventory, health, updates or capacity now.
func (h *ServerHandler) HandleRefreshServer(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body socket.HostRefresh
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if !slices.Contains(socket.HostRefreshTargets, body.What) {
		responder.SendError(w, http.StatusBadRequest, "what must be one of inventory, health, updates, capacity")
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	cmd := socket.NewCommand(r.Context(), socket.MsgHostRefresh, map[string]any{"what": body.What})
	if err := h.HostHub.SendJSONToHost(id, cmd); err != nil {
		if errors.Is(err, socket.ErrHostNotConnected) {
			responder.SendError(w, http.StatusConflict, "server is not connected")
			return
		}
		responder.SendError(w, http.StatusServiceUnavailable, "could not reach server", err)
		return
	}
	logAudit(r, "refresh", "server", &id, &body.What)
	responder.New(w, map[string]any{"command_id": cmd.CommandID, "what": body.What}, "refresh requested")
}

// HandleDeleteServer DELETE /admin/servers/{id} (session admin): soft-deletes
// the server, revokes its host token and drops its connection.
func (h *ServerHandler) HandleDeleteServer(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	if err := query.DeleteServer(db.DB, id); err != nil {
		responder.QueryError(w, err, "failed to delete server")
		return
	}
	h.HostHub.Disconnect(id, "server deleted")
	h.Live.Delete(id)
	if h.Agg != nil {
		h.Agg.Drop(id)
	}
	logAudit(r, "delete", "server", &id, nil)
	h.AdminHub.BroadcastJSON(map[string]any{"type": "server_updated", "server_id": id, "deleted": true})
	responder.New(w, nil, "server deleted")
}

// validateHostJoin checks a join body; it returns a message for a 400, or "".
func validateHostJoin(req socket.HostJoinRequest) string {
	if strings.TrimSpace(req.JoinToken) == "" {
		return "join_token is required"
	}
	if strings.TrimSpace(req.Hostname) == "" {
		return "hostname is required"
	}
	if len(req.Hostname) > 255 || len(req.OSVersion) > 128 || len(req.AgentVersion) > 64 ||
		len(req.OSFamily) > 32 || len(req.Hypervisor) > 32 {
		return "a field is too long"
	}
	return ""
}

// HandleHostJoin POST /api/hosts/join (public, rate-limited like auth): trades
// a single-use join token for a server record and a long-lived host token.
func HandleHostJoin(w http.ResponseWriter, r *http.Request) {
	var req socket.HostJoinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		responder.BadBody(w, err)
		return
	}
	if msg := validateHostJoin(req); msg != "" {
		responder.SendError(w, http.StatusBadRequest, msg)
		return
	}
	now := time.Now().UTC()
	joinHash := tools.HashToken(strings.TrimSpace(req.JoinToken))
	usable, err := query.HostJoinTokenUsable(db.DB, joinHash, now)
	if err != nil {
		responder.QueryError(w, err, "failed to check join token")
		return
	}
	if !usable {
		responder.SendError(w, http.StatusUnauthorized, "join token is invalid, used or expired")
		return
	}
	plain, hostHash, err := tools.GenerateToken()
	if err != nil {
		responder.SendError(w, http.StatusInternalServerError, "failed to generate host token", err)
		return
	}

	tx, err := db.BeginTx()
	if err != nil {
		responder.QueryError(w, err, "failed to begin transaction")
		return
	}
	defer func() { _ = tx.Rollback() }()
	serverID, err := query.CreateServer(tx, query.CreateServerRequest{Name: req.Hostname, Hostname: req.Hostname,
		OSFamily: req.OSFamily, OSVersion: req.OSVersion, Hypervisor: req.Hypervisor, AgentVersion: req.AgentVersion})
	if err != nil {
		responder.QueryError(w, err, "failed to create server")
		return
	}
	// The consume is the race guard: two joins with one token both pass the
	// usable check, and only one UPDATE matches.
	consumed, err := query.ConsumeHostJoinToken(tx, joinHash, serverID, now)
	if err != nil {
		responder.QueryError(w, err, "failed to consume join token")
		return
	}
	if !consumed {
		responder.SendError(w, http.StatusUnauthorized, "join token is invalid, used or expired")
		return
	}
	if err := query.CreateHostToken(tx, serverID, hostHash); err != nil {
		responder.QueryError(w, err, "failed to create host token")
		return
	}
	if err := tx.Commit(); err != nil {
		responder.QueryError(w, err, "failed to commit join")
		return
	}
	logger.EventCtx(r.Context(), logger.LevelInfo, "server.enrolled", "server", "server enrolled", logger.F{
		"server_id": serverID, "hostname": req.Hostname, "agent_version": req.AgentVersion, "remote_ip": middleware.ClientIP(r),
	})
	responder.New(w, socket.HostJoinResponse{ServerID: serverID, HostToken: plain}, "server enrolled")
}

// InstallHostScript is install/host.ps1, set from main's embed.
var InstallHostScript []byte

// HandleInstallHost GET /install/host: the PowerShell installer for lattice-host.
func HandleInstallHost(w http.ResponseWriter, r *http.Request) {
	if len(InstallHostScript) == 0 {
		responder.SendError(w, http.StatusInternalServerError, "install script not found", errors.New("embedded host install script is empty"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	if _, err := w.Write(InstallHostScript); err != nil {
		logger.WarnCtx(r.Context(), "install", "host install script write failed", logger.F{"error": err})
	}
}
