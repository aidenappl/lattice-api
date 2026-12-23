package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aidenappl/go-monitor"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
)

// ALERT_SERVICE is the Monitor service server alerts are filed under, so the
// rule catalogue's filters (service = lattice-host) match them.
const ALERT_SERVICE = "lattice-host"

// ConditionSink receives one evaluation's conditions.
type ConditionSink interface {
	Send(ctx context.Context, jobID string, conds []Condition) error
}

// MonitorSink posts conditions straight to Monitor's ingest as NDJSON, filed
// under service lattice-host. lattice-api's own SDK client is bound to service
// lattice-api, so it cannot be used for these. A failed post is not retried:
// the next evaluation, a minute later, emits every condition that still holds.
type MonitorSink struct {
	URL, APIKey, Env string
	Client           *http.Client
}

type monitorEvent struct {
	Timestamp string         `json:"timestamp"`
	Service   string         `json:"service"`
	Env       string         `json:"env,omitempty"`
	JobID     string         `json:"job_id,omitempty"`
	Name      string         `json:"name"`
	Level     string         `json:"level"`
	Data      map[string]any `json:"data"`
}

func priorityLevel(p string) string {
	switch p {
	case P1:
		return "error"
	case P2:
		return "warn"
	}
	return "info"
}

// EncodeConditions renders conditions as Monitor NDJSON.
func EncodeConditions(conds []Condition, env, jobID string, now time.Time) ([]byte, error) {
	var buf bytes.Buffer
	for _, c := range conds {
		data := map[string]any{"priority": c.Priority, "message": c.Message}
		for k, v := range c.Fields {
			data[k] = v
		}
		line, err := json.Marshal(monitorEvent{Timestamp: now.UTC().Format(time.RFC3339Nano), Service: ALERT_SERVICE,
			Env: env, JobID: jobID, Name: c.Event, Level: priorityLevel(c.Priority), Data: data})
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func (s *MonitorSink) Send(ctx context.Context, jobID string, conds []Condition) error {
	if len(conds) == 0 || s.URL == "" {
		return nil
	}
	body, err := EncodeConditions(conds, s.Env, jobID, time.Now())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	if s.APIKey != "" {
		req.Header.Set("X-Api-Key", s.APIKey)
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("monitor ingest: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// ServerAlertLoop runs once a minute: writes completed metric minutes, rolls
// them up, evaluates every server and worker and emits what holds. It does no
// work while no server has enrolled and no worker reported updates.
type ServerAlertLoop struct {
	Handler *ServerHandler
	Sink    ConditionSink

	lastRollup5m, lastRollup1h time.Time
	started                    time.Time
	// imageStaleSent: when server.image.stale or server.agent.outdated was
	// last sent per server/image (in memory: a restart may send one more).
	imageStaleSent map[string]time.Time
}

// OfflineStartupGrace holds server.offline back after the API starts: hosts
// reconnect within seconds of a restart, but until they do every one looks
// disconnected.
const OfflineStartupGrace = 3 * time.Minute

// DropStartupOffline removes server.offline while the API is in its startup
// grace.
func DropStartupOffline(conds []Condition, started, now time.Time) []Condition {
	if now.Sub(started) >= OfflineStartupGrace {
		return conds
	}
	out := conds[:0:0]
	for _, c := range conds {
		if c.Event != EvServerOffline {
			out = append(out, c)
		}
	}
	return out
}

func (l *ServerAlertLoop) Start(ctx context.Context) {
	l.started = time.Now().UTC()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				l.tick(ctx, now.UTC())
			}
		}
	}()
}

func (l *ServerAlertLoop) tick(ctx context.Context, now time.Time) {
	defer logger.Recover("server-alerts")
	ctx = monitor.WithJobID(ctx, monitor.NewJobID())
	l.Handler.FlushMetrics(ctx, now.Truncate(time.Minute))
	l.rollup(ctx, now)

	servers, err := query.ListServers(db.DB)
	if err != nil {
		logger.ErrorCtx(ctx, "server-alerts", "failed to list servers", logger.F{"error": err})
		return
	}
	snoozed := map[string]bool{}
	if snoozes, err := query.ListActiveAlertSnoozes(db.DB, 0, now); err == nil {
		for _, s := range snoozes {
			if s.ServerID != nil {
				snoozed[fmt.Sprintf("server:%d/%s", *s.ServerID, s.Event)] = true
			}
		}
	} else {
		logger.WarnCtx(ctx, "server-alerts", "failed to list snoozes", logger.F{"error": err})
	}
	if ws, err := query.ListWorkerAlertSnoozes(db.DB, now); err == nil {
		for k := range ws {
			snoozed["worker:"+k] = true
		}
	}

	// The latest lattice-host release (cached for an hour): "" while it
	// cannot be resolved, which leaves agent_outdated_since as it is.
	latest, err := l.Handler.Releases.Latest(ctx)
	if err != nil && l.Handler.Releases != nil {
		logger.WarnCtx(ctx, "server-alerts", "could not resolve the latest lattice-host release", logger.F{"error": err})
	}

	var all []Condition
	for _, s := range servers {
		if since, changed := NextOutdatedSince(s.AgentVersion, latest, s.AgentOutdatedSince, now); changed {
			if err := query.SetServerAgentOutdatedSince(db.DB, s.ID, since); err != nil {
				logger.WarnCtx(ctx, "server-alerts", "failed to record agent_outdated_since", logger.F{"server_id": s.ID, "error": err})
			} else {
				s.AgentOutdatedSince = since
			}
		}
		// last_seen_at is otherwise written only on connect and disconnect;
		// keep it current so it means "seen", and so server.offline after an
		// unclean API exit counts from the last minute, not the last connect.
		if l.Handler.HostHub.IsConnected(s.ID) {
			if err := query.SetServerStatus(db.DB, s.ID, structs.SERVER_STATUS_ONLINE); err != nil {
				logger.WarnCtx(ctx, "server-alerts", "failed to touch server", logger.F{"server_id": s.ID, "error": err})
			}
		}
		in, err := l.Handler.GatherConditionInput(s, now)
		if err != nil {
			logger.WarnCtx(ctx, "server-alerts", "failed to gather server state", logger.F{"server_id": s.ID, "error": err})
			continue
		}
		in.AgentLatest = latest
		all = append(all, EvaluateServer(in)...)
	}
	if summaries, err := query.ListWorkerUpdateSummaries(db.DB); err == nil {
		all = append(all, EvaluateWorkers(summaries, now)...)
	} else {
		logger.WarnCtx(ctx, "server-alerts", "failed to read worker updates", logger.F{"error": err})
	}
	all = DropStartupOffline(FilterSnoozed(all, snoozed), l.started, now)
	if l.imageStaleSent == nil {
		l.imageStaleSent = map[string]time.Time{}
	}
	all, dailyKeys := DueDaily(all, l.imageStaleSent, now)
	if err := l.Sink.Send(ctx, monitor.JobID(ctx), all); err != nil {
		logger.WarnCtx(ctx, "server-alerts", "failed to emit server conditions", logger.F{"conditions": len(all), "error": err})
	} else {
		for _, k := range dailyKeys {
			l.imageStaleSent[k] = now
		}
	}
}

// rollup folds 1m into 5m every 5 minutes and 5m into 1h every hour, each
// over a window covering the last few buckets (re-running is idempotent).
func (l *ServerAlertLoop) rollup(ctx context.Context, now time.Time) {
	to5 := now.Truncate(5 * time.Minute)
	if to5.After(l.lastRollup5m) {
		if err := query.Rollup(db.DB, structs.METRIC_RES_1M, structs.METRIC_RES_5M, to5.Add(-30*time.Minute), to5); err != nil {
			logger.WarnCtx(ctx, "server-alerts", "5m rollup failed", logger.F{"error": err})
		} else {
			l.lastRollup5m = to5
		}
	}
	toH := now.Truncate(time.Hour)
	if toH.After(l.lastRollup1h) {
		if err := query.Rollup(db.DB, structs.METRIC_RES_5M, structs.METRIC_RES_1H, toH.Add(-3*time.Hour), toH); err != nil {
			logger.WarnCtx(ctx, "server-alerts", "1h rollup failed", logger.F{"error": err})
		} else {
			l.lastRollup1h = toH
		}
	}
}

// writeMinute stores one completed minute.
func writeMinute(ctx context.Context, b MinuteBatch) {
	if b.Host.Samples == 0 {
		return
	}
	if err := query.InsertMinute(db.DB, b.ServerID, b.Host, b.VMs, b.Volumes); err != nil {
		logger.WarnCtx(ctx, "server-metrics", "failed to store metrics minute", logger.F{"server_id": b.ServerID, "bucket": b.Host.Bucket, "error": err})
	}
}

// FlushMetrics writes minutes that ended before cutoff for servers that went
// quiet mid-minute.
func (h *ServerHandler) FlushMetrics(ctx context.Context, cutoff time.Time) {
	if h.Agg == nil {
		return
	}
	for _, b := range h.Agg.FlushBefore(cutoff) {
		writeMinute(ctx, b)
	}
}

// GatherConditionInput reads everything EvaluateServer needs about one server.
func (h *ServerHandler) GatherConditionInput(s structs.Server, now time.Time) (ConditionInput, error) {
	in := ConditionInput{Server: s, Connected: h.HostHub.IsConnected(s.ID), Now: now}
	if !in.Connected || (s.MaintenanceUntil != nil && s.MaintenanceUntil.After(now)) {
		return in, nil // EvaluateServer needs nothing else
	}
	if live, ok := h.Live.Get(s.ID); ok {
		in.Live = &live
	}
	var err error
	if in.Recent, err = query.ListServerMetrics(db.DB, s.ID, structs.METRIC_RES_1M, now.Add(-10*time.Minute)); err != nil {
		return in, err
	}
	if in.Health, err = query.ListServerHealthChecks(db.DB, s.ID); err != nil {
		return in, err
	}
	if in.Updates, err = query.ListServerUpdates(db.DB, s.ID); err != nil {
		return in, err
	}
	if st, err := query.GetServerUpdateStatus(db.DB, s.ID); err == nil {
		in.UpdateStatus = st
	} else if !errors.Is(err, query.ErrNotFound) {
		return in, err
	}
	if in.VMs, err = query.ListServerVMs(db.DB, s.ID); err != nil {
		return in, err
	}
	if in.Images, err = query.ListServerImages(db.DB, s.ID); err != nil {
		return in, err
	}
	if in.ImagesInUse, err = query.ImagesInUse(db.DB, s.ID); err != nil {
		return in, err
	}
	if in.Capacity, err = capacitySummary(&s); err != nil {
		return in, err
	}
	vols, err := query.ListServerVolumeMetrics(db.DB, s.ID, structs.METRIC_RES_1H, now.Add(-FORECAST_WINDOW))
	if err != nil {
		return in, err
	}
	in.Volumes = ForecastVolumes(withLiveVolumes(vols, in.Live, now))
	return in, nil
}

// withLiveVolumes appends the live sample's volumes as the newest point, so
// free space is current even before the first hourly rollup.
func withLiveVolumes(rows []structs.ServerVolumeMetricRow, live *ServerLiveSample, now time.Time) []structs.ServerVolumeMetricRow {
	if live == nil {
		return rows
	}
	for _, v := range live.Metrics.Volumes {
		if v.Path != "" {
			rows = append(rows, structs.ServerVolumeMetricRow{Path: v.Path, Bucket: now, TotalBytes: v.TotalBytes, FreeBytes: v.FreeBytes})
		}
	}
	return rows
}
