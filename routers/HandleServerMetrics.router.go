package routers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// metricsRanges maps ?range= to how far back and at which resolution. Each
// resolution is read only within its retention (1m 30 d, 5m 180 d, 1h 2 y).
var metricsRanges = map[string]struct {
	since time.Duration
	res   string
}{
	"1h":   {time.Hour, structs.METRIC_RES_1M},
	"6h":   {6 * time.Hour, structs.METRIC_RES_1M},
	"24h":  {24 * time.Hour, structs.METRIC_RES_5M},
	"7d":   {7 * 24 * time.Hour, structs.METRIC_RES_5M},
	"30d":  {30 * 24 * time.Hour, structs.METRIC_RES_1H},
	"180d": {180 * 24 * time.Hour, structs.METRIC_RES_1H},
	"2y":   {730 * 24 * time.Hour, structs.METRIC_RES_1H},
}

// MetricsRange resolves ?range= (default 6h).
func MetricsRange(r string) (time.Duration, string, bool) {
	if r == "" {
		r = "6h"
	}
	m, ok := metricsRanges[r]
	return m.since, m.res, ok
}

func rangeOrError(w http.ResponseWriter, r *http.Request) (time.Time, string, bool) {
	since, res, ok := MetricsRange(r.URL.Query().Get("range"))
	if !ok {
		responder.SendError(w, http.StatusBadRequest, "range must be one of 1h, 6h, 24h, 7d, 30d, 180d, 2y")
		return time.Time{}, "", false
	}
	return time.Now().UTC().Add(-since), res, true
}

// HandleGetServerMetrics GET /admin/servers/{id}/metrics?range=
func HandleGetServerMetrics(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	since, res, ok := rangeOrError(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	host, err := query.ListServerMetrics(db.DB, id, res, since)
	if err != nil {
		responder.QueryError(w, err, "failed to read server metrics")
		return
	}
	vols, err := query.ListServerVolumeMetrics(db.DB, id, res, since)
	if err != nil {
		responder.QueryError(w, err, "failed to read volume metrics")
		return
	}
	responder.New(w, map[string]any{"resolution": res, "since": since, "host": host, "volumes": vols})
}

// HandleGetServerVMMetrics GET /admin/servers/{id}/vms/{hv_id}/metrics?range=
// ("all" for every VM).
func HandleGetServerVMMetrics(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	since, res, ok := rangeOrError(w, r)
	if !ok {
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	hv := mux.Vars(r)["hv_id"]
	if hv == "all" {
		hv = ""
	}
	rows, err := query.ListServerVMMetrics(db.DB, id, hv, res, since)
	if err != nil {
		responder.QueryError(w, err, "failed to read vm metrics")
		return
	}
	responder.New(w, map[string]any{"resolution": res, "since": since, "vms": rows})
}

// HandleGetServerForecast GET /admin/servers/{id}/forecast: disk-full per
// volume, RAM headroom and room for workers of each size.
func HandleGetServerForecast(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	now := time.Now().UTC()
	volRows, err := query.ListServerVolumeMetrics(db.DB, id, structs.METRIC_RES_1H, now.Add(-FORECAST_WINDOW))
	if err != nil {
		responder.QueryError(w, err, "failed to read volume metrics")
		return
	}
	memRows, err := query.ListServerMetrics(db.DB, id, structs.METRIC_RES_1H, now.Add(-7*24*time.Hour))
	if err != nil {
		responder.QueryError(w, err, "failed to read server metrics")
		return
	}
	sum, err := capacitySummary(s)
	if err != nil {
		responder.QueryError(w, err, "failed to compute server capacity")
		return
	}
	vols := ForecastVolumes(volRows)
	out := map[string]any{"volumes": vols, "ram": nil, "workers": nil, "window_days": FORECAST_WINDOW.Hours() / 24}
	if sum != nil {
		out["ram"] = ForecastRAM(sum.MemoryAllocatableMB, memRows)
		out["workers"] = RoomForWorkers(*sum, derefStr(s.VMStoragePath), vols)
	}
	responder.New(w, out)
}

// HandleGetServerAlerts GET /admin/servers/{id}/alerts: the conditions that
// hold now (each marked snoozed or not), the active snoozes and maintenance.
func (h *ServerHandler) HandleGetServerAlerts(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	s, ok := serverOrError(w, id)
	if !ok {
		return
	}
	now := time.Now().UTC()
	in, err := h.GatherConditionInput(*s, now)
	if err != nil {
		responder.QueryError(w, err, "failed to read server state")
		return
	}
	snoozes, err := query.ListActiveAlertSnoozes(db.DB, id, now)
	if err != nil {
		responder.QueryError(w, err, "failed to list snoozes")
		return
	}
	snoozed := map[string]bool{}
	for _, sn := range snoozes {
		snoozed[sn.Event] = true
	}
	type alertView struct {
		Condition
		Snoozed bool `json:"snoozed"`
	}
	alerts := []alertView{}
	for _, c := range EvaluateServer(in) {
		alerts = append(alerts, alertView{Condition: c, Snoozed: snoozed[c.Event]})
	}
	inMaint := s.MaintenanceUntil != nil && s.MaintenanceUntil.After(now)
	responder.New(w, map[string]any{"alerts": alerts, "snoozes": snoozes, "maintenance_until": s.MaintenanceUntil, "in_maintenance": inMaint})
}

type snoozeBody struct {
	Event   string     `json:"event"`
	Minutes int        `json:"minutes"`
	Until   *time.Time `json:"until"`
	Reason  string     `json:"reason"`
}

// MaxSnooze bounds a snooze; longer silences are maintenance or a rule change.
const MaxSnooze = 30 * 24 * time.Hour

// snoozeUntil validates a snooze body and returns its end.
func (b snoozeBody) snoozeUntil(now time.Time) (time.Time, error) {
	if !slices.Contains(ConditionEvents, b.Event) || strings.HasPrefix(b.Event, "worker.") {
		return time.Time{}, errors.New("event must be a server alert event")
	}
	var until time.Time
	switch {
	case b.Until != nil && b.Minutes != 0:
		return time.Time{}, errors.New("give minutes or until, not both")
	case b.Until != nil:
		until = b.Until.UTC()
	case b.Minutes > 0:
		until = now.Add(time.Duration(b.Minutes) * time.Minute)
	default:
		return time.Time{}, errors.New("minutes or until is required")
	}
	if !until.After(now) || until.Sub(now) > MaxSnooze {
		return time.Time{}, errors.New("a snooze must end within 30 days from now")
	}
	if len(b.Reason) > 512 {
		return time.Time{}, errors.New("reason is too long")
	}
	return until, nil
}

// HandleCreateServerSnooze POST /admin/servers/{id}/snoozes (editor)
func HandleCreateServerSnooze(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var body snoozeBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	until, err := body.snoozeUntil(time.Now().UTC())
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	sn := structs.ServerAlertSnooze{ServerID: &id, Event: body.Event, Until: until, Reason: hostStr(body.Reason)}
	if u, ok := middleware.GetUserFromContext(r.Context()); ok && u != nil {
		sn.CreatedBy = &u.ID
	}
	if err := query.UpsertAlertSnooze(db.DB, sn); err != nil {
		responder.QueryError(w, err, "failed to snooze alert")
		return
	}
	detail := body.Event + " until " + until.Format(time.RFC3339)
	logAudit(r, "snooze_alert", "server", &id, &detail)
	responder.New(w, sn, "alert snoozed")
}

// HandleDeleteServerSnooze DELETE /admin/servers/{id}/snoozes/{snooze_id} (editor)
func HandleDeleteServerSnooze(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	sid, err := strconv.Atoi(mux.Vars(r)["snooze_id"])
	if err != nil || sid <= 0 {
		responder.SendError(w, http.StatusBadRequest, "invalid snooze id")
		return
	}
	found, err := query.DeleteAlertSnooze(db.DB, id, sid)
	if err != nil {
		responder.QueryError(w, err, "failed to delete snooze")
		return
	}
	if !found {
		responder.NotFound(w)
		return
	}
	logAudit(r, "unsnooze_alert", "server", &id, nil)
	responder.New(w, nil, "snooze removed")
}

// MaxMaintenance bounds a maintenance window.
const MaxMaintenance = 14 * 24 * time.Hour

// HandleSetServerMaintenance PUT /admin/servers/{id}/maintenance {until}
// (editor): no alerts for the server until then. DELETE ends it.
func (h *ServerHandler) HandleSetServerMaintenance(w http.ResponseWriter, r *http.Request) {
	id, ok := serverIDVar(w, r)
	if !ok {
		return
	}
	var until *time.Time
	if r.Method == http.MethodPut {
		var body struct {
			Until *time.Time `json:"until"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil {
			responder.BadBody(w, err)
			return
		}
		now := time.Now().UTC()
		if body.Until == nil || !body.Until.After(now) || body.Until.Sub(now) > MaxMaintenance {
			responder.SendError(w, http.StatusBadRequest, "until is required and must be within 14 days from now")
			return
		}
		u := body.Until.UTC()
		until = &u
	}
	if _, ok := serverOrError(w, id); !ok {
		return
	}
	if err := query.SetServerMaintenance(db.DB, id, until); err != nil {
		responder.QueryError(w, err, "failed to set maintenance")
		return
	}
	var detail *string
	action := "end_maintenance"
	if until != nil {
		d := until.Format(time.RFC3339)
		detail, action = &d, "start_maintenance"
	}
	logAudit(r, action, "server", &id, detail)
	logger.EventCtx(r.Context(), logger.LevelInfo, "server."+action, "server", "server maintenance changed", logger.F{"server_id": id, "until": until})
	h.broadcastUpdated(id, "maintenance")
	responder.New(w, map[string]any{"maintenance_until": until}, "maintenance updated")
}

// HandleGetFleetUpdates GET /admin/updates: every server's and worker's
// update status with pending counts.
func HandleGetFleetUpdates(w http.ResponseWriter, r *http.Request) {
	rows, err := query.ListFleetUpdates(db.DB)
	if err != nil {
		responder.QueryError(w, err, "failed to list fleet updates")
		return
	}
	responder.New(w, rows)
}

// WorkerUpdates is lattice-runner's worker_updates payload (APL-925, T4).
type WorkerUpdates struct {
	CheckedAt  time.Time `json:"checked_at"`
	CheckOK    bool      `json:"check_ok"`
	CheckError *string   `json:"check_error"`
	Source     string    `json:"source"`
	Pending    []struct {
		ID             string  `json:"id"`
		Title          string  `json:"title"`
		Classification string  `json:"classification"`
		Severity       *string `json:"severity"`
		RebootRequired bool    `json:"reboot_required"`
	} `json:"pending"`
	RebootPending      bool       `json:"reboot_pending"`
	RebootPendingSince *time.Time `json:"reboot_pending_since"`
	LastUpgradeAt      *time.Time `json:"last_upgrade_at"`
}

// WorkerUpdatesToRows converts a worker_updates payload.
func WorkerUpdatesToRows(u WorkerUpdates) (string, []structs.ServerUpdate, structs.ServerUpdateStatus) {
	source := strings.TrimSpace(u.Source)
	if source == "" {
		source = "apt"
	}
	pending := []structs.ServerUpdate{}
	seen := map[string]bool{}
	for _, p := range u.Pending {
		id := truncate(strings.TrimSpace(p.ID), 128)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		pending = append(pending, structs.ServerUpdate{UpdateID: id, Title: hostStr(truncate(p.Title, 1024)),
			Classification: hostStr(p.Classification), Severity: p.Severity, RebootRequired: p.RebootRequired, State: structs.UPDATE_STATE_PENDING})
	}
	st := structs.ServerUpdateStatus{CheckOK: u.CheckOK, RebootPending: u.RebootPending,
		RebootPendingSince: u.RebootPendingSince, LastUpgradeAt: u.LastUpgradeAt}
	if u.CheckError != nil {
		st.CheckError = hostStr(truncate(*u.CheckError, 1024))
	}
	if !u.CheckedAt.IsZero() {
		c := u.CheckedAt.UTC()
		st.CheckedAt = &c
	}
	return source, pending, st
}

// IngestWorkerUpdates stores one worker_updates message.
func IngestWorkerUpdates(workerID int, msg socket.IncomingMessage) error {
	var u WorkerUpdates
	if err := socket.DecodeHostPayload(msg, &u); err != nil {
		return err
	}
	source, pending, st := WorkerUpdatesToRows(u)
	return withTx(func(tx db.Queryable) error {
		if err := query.ReplaceWorkerUpdates(tx, workerID, source, pending); err != nil {
			return err
		}
		return query.UpsertWorkerUpdateStatus(tx, workerID, st)
	})
}
