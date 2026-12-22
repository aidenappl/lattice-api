package healthscan

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	monitor "github.com/aidenappl/go-monitor"
	"github.com/aidenappl/lattice-api/hostdisk"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// AnomalyType categorizes what kind of issue was detected.
type AnomalyType string

const (
	AnomalyOrphaned   AnomalyType = "orphaned_container"  // container on worker not tracked in DB
	AnomalyMissing    AnomalyType = "missing_container"   // container in DB but not running on worker
	AnomalyMismatch   AnomalyType = "status_mismatch"     // DB says running but worker says stopped (or vice versa)
	AnomalyUnmanaged  AnomalyType = "unmanaged_container" // container on worker not in any stack
	AnomalyStaleState AnomalyType = "stale_state"         // DB shows running but worker hasn't reported in >2min
	// AnomalyOrphanedDatabase is a managed database container (labelled
	// lattice-type=database) that no live database instance owns: left behind
	// by a create that outlived its delete, or by an instance retired while its
	// container survived. It still serves whatever credentials it was created
	// with, and a new instance under the same name must not adopt it (APL-1).
	AnomalyOrphanedDatabase AnomalyType = "orphaned_database"
	// AnomalyOrphanedDatabaseVolume is a lattice-dbdata-* volume no live
	// instance owns. Creating an instance with that name will refuse to start
	// until it is removed or deliberately adopted.
	AnomalyOrphanedDatabaseVolume AnomalyType = "orphaned_database_volume"
)

// OrphanDatabaseContainer is a managed database container no instance owns.
type OrphanDatabaseContainer struct {
	Name string
	// InstanceID is the (retired or unknown) instance its label names; 0 when
	// the container predates the label.
	InstanceID int
	State      string
}

// DatabaseOrphans is what one db_sync found that no live instance owns.
type DatabaseOrphans struct {
	Containers []OrphanDatabaseContainer
	Volumes    []string
	// VolumesKnown is false when the runner did not report volumes (older
	// runners), so absence of orphan volumes means nothing.
	VolumesKnown bool
}

// dbOrphanFreshness bounds how old a db_sync report may be and still count.
// Workers send one every 60s.
const dbOrphanFreshness = 3 * time.Minute

type workerDatabaseOrphans struct {
	DatabaseOrphans
	UpdatedAt time.Time
}

// Anomaly represents a single detected issue.
type Anomaly struct {
	ID            string         `json:"id"` // unique key for dedup
	Type          AnomalyType    `json:"type"`
	WorkerID      int            `json:"worker_id"`
	WorkerName    string         `json:"worker_name"`
	ContainerName string         `json:"container_name,omitempty"`
	Message       string         `json:"message"`
	DetectedAt    time.Time      `json:"detected_at"`
	Details       map[string]any `json:"details,omitempty"`
}

// managedDatabaseNames returns the container names of managed database instances
// on a worker. They live outside the containers table by design.
func (s *Scanner) managedDatabaseNames(ctx context.Context, workerID int) map[string]bool {
	out := map[string]bool{}
	instances, err := query.ListDatabaseInstancesByWorker(s.db, workerID)
	if err != nil {
		logger.ErrorCtx(ctx, "healthscan", "failed to list database instances for worker", logger.F{
			"worker_id": workerID, "error": err,
		})
		return out
	}
	for _, inst := range instances {
		out[inst.ContainerName] = true
	}
	return out
}

// Scanner periodically audits worker/container state and reports anomalies.
type Scanner struct {
	db        *sql.DB
	adminHub  *socket.AdminHub
	workerHub *socket.WorkerHub

	mu        sync.RWMutex
	anomalies []Anomaly

	// latestContainerState tracks the last container_sync snapshot per worker.
	// Updated from heartbeat container_stats payloads.
	containerStateMu sync.RWMutex
	containerState   map[int]workerContainerState // workerID -> state

	// dbOrphans is the last db_sync's unowned database containers and volumes
	// per worker, computed by the db_sync handler against database_instances.
	dbOrphans map[int]workerDatabaseOrphans

	// inventory is each worker's last container_inventory: every container
	// on the host in any state (APL-963). Kept apart from containerState,
	// which lists running containers only and drives the unmanaged check.
	inventory map[int]workerContainerState

	// scanRequests coalesces RequestScan calls into one pending scan.
	scanRequests chan struct{}
}

type workerContainerState struct {
	Containers []string // container names reported by worker
	UpdatedAt  time.Time
}

func New(db *sql.DB, adminHub *socket.AdminHub, workerHub *socket.WorkerHub) *Scanner {
	return &Scanner{
		db:             db,
		adminHub:       adminHub,
		workerHub:      workerHub,
		containerState: make(map[int]workerContainerState),
		dbOrphans:      make(map[int]workerDatabaseOrphans),
		inventory:      make(map[int]workerContainerState),
		scanRequests:   make(chan struct{}, 1),
	}
}

// Start launches the periodic scan goroutine.
func (s *Scanner) Start() {
	go func() {
		// Wait for workers to connect and report state
		time.Sleep(2 * time.Minute)
		s.safeScan()

		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
			case <-s.scanRequests:
				// Space requested scans out so a flapping worker can't
				// turn this into a busy loop.
				time.Sleep(minRequestedScanGap)
			}
			s.safeScan()
		}
	}()
}

// safeScan runs one scan cycle with panic recovery so a single bad cycle
// (e.g. a send to a shutting-down worker session) can never kill the
// long-lived scanner goroutine.
func (s *Scanner) safeScan() {
	defer logger.Recover("healthscan.scan")
	s.scan(monitor.WithJobID(context.Background(), monitor.NewJobID()))
}

// minRequestedScanGap is the least time between scans run on request.
const minRequestedScanGap = 5 * time.Second

// RequestScan asks for a scan before the next 5-minute tick, e.g. when a
// container was just marked missing, so lattice_get_anomalies reports it
// within seconds rather than minutes. Requests made while one is pending
// collapse into it. Before Start runs the request waits for the first scan.
func (s *Scanner) RequestScan() {
	select {
	case s.scanRequests <- struct{}{}:
	default:
	}
}

// UpdateWorkerInventory records a worker's complete container list from
// container_inventory.
func (s *Scanner) UpdateWorkerInventory(workerID int, containerNames []string) {
	s.containerStateMu.Lock()
	defer s.containerStateMu.Unlock()
	s.inventory[workerID] = workerContainerState{
		Containers: containerNames,
		UpdatedAt:  time.Now(),
	}
}

// UpdateWorkerContainers is called from the heartbeat handler to keep the scanner
// aware of what containers each worker currently has.
func (s *Scanner) UpdateWorkerContainers(workerID int, containerNames []string) {
	s.containerStateMu.Lock()
	defer s.containerStateMu.Unlock()
	s.containerState[workerID] = workerContainerState{
		Containers: containerNames,
		UpdatedAt:  time.Now(),
	}
}

// UpdateWorkerDatabaseOrphans records what a worker's latest db_sync found
// that no database instance owns.
func (s *Scanner) UpdateWorkerDatabaseOrphans(workerID int, orphans DatabaseOrphans) {
	s.containerStateMu.Lock()
	defer s.containerStateMu.Unlock()
	s.dbOrphans[workerID] = workerDatabaseOrphans{DatabaseOrphans: orphans, UpdatedAt: time.Now()}
}

// databaseOrphanAnomalies turns a worker's fresh db_sync orphans into
// anomalies. Stale reports (worker gone quiet) yield none.
func databaseOrphanAnomalies(workerID int, workerName string, o workerDatabaseOrphans, now time.Time) []Anomaly {
	if now.Sub(o.UpdatedAt) > dbOrphanFreshness {
		return nil
	}
	var out []Anomaly
	for _, c := range o.Containers {
		details := map[string]any{"state": c.State}
		msg := "Database container on worker is not owned by any database instance"
		if c.InstanceID > 0 {
			details["database_instance_id"] = c.InstanceID
			msg = fmt.Sprintf("Database container belongs to instance %d, which no longer exists", c.InstanceID)
		}
		out = append(out, Anomaly{
			ID:            anomalyID(workerID, string(AnomalyOrphanedDatabase), c.Name),
			Type:          AnomalyOrphanedDatabase,
			WorkerID:      workerID,
			WorkerName:    workerName,
			ContainerName: c.Name,
			Message:       msg,
			DetectedAt:    now,
			Details:       details,
		})
	}
	for _, v := range o.Volumes {
		out = append(out, Anomaly{
			ID:         anomalyID(workerID, string(AnomalyOrphanedDatabaseVolume), v),
			Type:       AnomalyOrphanedDatabaseVolume,
			WorkerID:   workerID,
			WorkerName: workerName,
			Message:    "Database data volume on worker is not owned by any database instance",
			DetectedAt: now,
			Details:    map[string]any{"volume_name": v},
		})
	}
	return out
}

// pruneContainerState drops per-worker state for any worker not in the current
// worker set, and any entry that has gone stale (not updated within an hour).
func (s *Scanner) pruneContainerState(workers []structs.Worker) {
	live := make(map[int]struct{}, len(workers))
	for _, w := range workers {
		live[w.ID] = struct{}{}
	}
	s.containerStateMu.Lock()
	defer s.containerStateMu.Unlock()
	for id, state := range s.containerState {
		if _, ok := live[id]; !ok || time.Since(state.UpdatedAt) > time.Hour {
			delete(s.containerState, id)
		}
	}
	for id, st := range s.inventory {
		if _, ok := live[id]; !ok || time.Since(st.UpdatedAt) > time.Hour {
			delete(s.inventory, id)
		}
	}
	for id, o := range s.dbOrphans {
		if _, ok := live[id]; !ok || time.Since(o.UpdatedAt) > time.Hour {
			delete(s.dbOrphans, id)
		}
	}
}

// GetAnomalies returns the current list of active anomalies.
func (s *Scanner) GetAnomalies() []Anomaly {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Anomaly, len(s.anomalies))
	copy(result, s.anomalies)
	return append(result, controlPlaneLowDiskAnomalies(hostdisk.Default.Latest(time.Now()))...)
}

func (s *Scanner) scan(ctx context.Context) {
	logger.DebugCtx(ctx, "healthscan", "starting worker health scan")

	var anomalies []Anomaly

	// Get all workers
	workers, err := query.ListWorkers(s.db, query.ListWorkersRequest{})
	if err != nil {
		logger.ErrorCtx(ctx, "healthscan", "failed to list workers", logger.F{"error": err})
		return
	}
	if workers == nil {
		return
	}

	// Prune per-worker container state for workers that no longer exist so the
	// map can't grow unbounded as workers are added and removed over time.
	s.pruneContainerState(*workers)

	// Low disk comes from heartbeat metrics, one query for every worker.
	latestMetrics := map[int]*structs.WorkerMetrics{}
	if all, err := query.GetLatestMetricsForAllWorkers(s.db); err != nil {
		logger.ErrorCtx(ctx, "healthscan", "failed to load latest worker metrics", logger.F{"error": err})
	} else {
		for i := range all {
			latestMetrics[all[i].WorkerID] = &all[i]
		}
	}

	for _, w := range *workers {
		// Only scan online workers that have reported container state
		if !s.workerHub.IsConnected(w.ID) {
			// Check for stale state: DB says containers are running but worker is offline
			anomalies = append(anomalies, s.checkStaleWorker(ctx, w.ID, w.Name)...)
			continue
		}

		if a := lowDiskAnomaly(w.ID, w.Name, latestMetrics[w.ID], time.Now()); a != nil {
			anomalies = append(anomalies, *a)
		}

		s.containerStateMu.RLock()
		state, hasState := s.containerState[w.ID]
		dbOrphans, hasDbOrphans := s.dbOrphans[w.ID]
		inv, hasInv := s.inventory[w.ID]
		s.containerStateMu.RUnlock()

		// Unowned database containers and volumes come from db_sync, which is
		// independent of the heartbeat state checked below.
		orphanedDatabases := map[string]bool{}
		if hasDbOrphans {
			found := databaseOrphanAnomalies(w.ID, w.Name, dbOrphans, time.Now())
			anomalies = append(anomalies, found...)
			for _, a := range found {
				if a.ContainerName != "" {
					orphanedDatabases[a.ContainerName] = true
				}
			}
		}

		// A fresh inventory alone is enough for the missing check: it is
		// sent every heartbeat, container_stats only every third.
		invFresh := hasInv && time.Since(inv.UpdatedAt) <= 2*time.Minute
		stateFresh := hasState && time.Since(state.UpdatedAt) <= 2*time.Minute
		if !invFresh && !stateFresh {
			continue // no fresh data to compare
		}
		if !stateFresh {
			state = workerContainerState{}
		}

		// Get expected containers for this worker from DB
		expected, err := query.ListAllContainers(s.db, query.ListAllContainersRequest{
			WorkerID: &w.ID,
		})
		if err != nil {
			logger.ErrorCtx(ctx, "healthscan", "failed to list containers for worker", logger.F{"worker_id": w.ID, "error": err})
			continue
		}

		expectedNames := make(map[string]string) // name -> expected status
		if expected != nil {
			for _, c := range *expected {
				expectedNames[c.Name] = c.Status
			}
		}

		// Managed databases are tracked in database_instances, not containers —
		// that separation is deliberate (they are their own resource with their
		// own lifecycle, reconciled by databaseReconciler against db_sync).
		//
		// They are excluded from this scan entirely rather than injected as
		// "expected running": marking them expected would report a deliberately
		// stopped database as a status mismatch, trading one false positive for
		// another. Left unhandled they are reported as unmanaged forever — one
		// permanent, unfixable anomaly per database, which is exactly the noise
		// that teaches an operator to stop reading this list.
		managedDatabases := s.managedDatabaseNames(ctx, w.ID)

		// What the missing check compares against: the inventory when the
		// runner sends one (every container, any state), else the running
		// containers from container_stats (older runners).
		workerNames := make(map[string]bool)
		present := state.Containers
		if invFresh {
			present = inv.Containers
		}
		for _, name := range present {
			workerNames[name] = true
		}

		// Check for orphaned/unmanaged containers on worker
		for _, name := range state.Containers {
			// Reported above with what it is; don't repeat it as unmanaged.
			if managedDatabases[name] || orphanedDatabases[name] {
				continue
			}
			if _, tracked := expectedNames[name]; !tracked {
				aType := AnomalyUnmanaged
				msg := "Container running on worker but not tracked in any stack"
				if strings.Contains(name, "-retired-") ||
					strings.HasSuffix(name, "-lattice-retired") ||
					strings.HasSuffix(name, "-lattice-updating") {
					aType = AnomalyOrphaned
					msg = "Orphaned container from a failed deployment"
				}
				anomalies = append(anomalies, Anomaly{
					ID:            anomalyID(w.ID, string(aType), name),
					Type:          aType,
					WorkerID:      w.ID,
					WorkerName:    w.Name,
					ContainerName: name,
					Message:       msg,
					DetectedAt:    time.Now(),
				})
			}
		}

		// Check for missing containers (in DB but not on worker)
		anomalies = append(anomalies, missingContainerAnomalies(w.ID, w.Name, expectedNames, workerNames, time.Now())...)
	}

	// Update stored anomalies and broadcast if changed
	s.mu.Lock()
	changed := len(anomalies) != len(s.anomalies)
	if !changed {
		// Quick check: compare IDs
		oldIDs := make(map[string]bool, len(s.anomalies))
		for _, a := range s.anomalies {
			oldIDs[a.ID] = true
		}
		for _, a := range anomalies {
			if !oldIDs[a.ID] {
				changed = true
				break
			}
		}
	}
	s.anomalies = anomalies
	s.mu.Unlock()

	if changed {
		// The full list, control-plane disk included: lattice-web replaces its
		// banner with each broadcast, so a scan-only payload would hide it.
		s.broadcast(s.GetAnomalies())
	}

	// Every five minutes, forever: only a change in what the scan found is news.
	switch {
	case changed && len(anomalies) > 0:
		logger.WarnCtx(ctx, "healthscan", "scan found anomalies", logger.F{"anomalies": len(anomalies)})
	case changed:
		logger.InfoCtx(ctx, "healthscan", "scan complete, anomalies resolved")
	case len(anomalies) > 0:
		logger.DebugCtx(ctx, "healthscan", "scan complete, anomalies unchanged", logger.F{"anomalies": len(anomalies)})
	default:
		logger.DebugCtx(ctx, "healthscan", "scan complete, all workers healthy")
	}
}

// missingContainerAnomalies reports stack containers that should be on the
// worker but are not: stored running and absent from what the worker reports,
// or already marked missing by the container_inventory reconciler (APL-963).
func missingContainerAnomalies(workerID int, workerName string, expected map[string]string, onWorker map[string]bool, now time.Time) []Anomaly {
	var out []Anomaly
	for name, status := range expected {
		msg := ""
		switch {
		case status == string(structs.ContainerStatusMissing):
			msg = "Container is gone from its worker (removed outside a deployment); redeploy the stack to recreate it"
		case status == string(structs.ContainerStatusRunning) && !onWorker[name]:
			msg = "Container expected to be running but not found on worker"
		default:
			continue
		}
		out = append(out, Anomaly{
			ID:            anomalyID(workerID, string(AnomalyMissing), name),
			Type:          AnomalyMissing,
			WorkerID:      workerID,
			WorkerName:    workerName,
			ContainerName: name,
			Message:       msg,
			DetectedAt:    now,
			Details:       map[string]any{"expected_status": status},
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ContainerName < out[j].ContainerName })
	return out
}

func (s *Scanner) checkStaleWorker(ctx context.Context, workerID int, workerName string) []Anomaly {
	containers, err := query.ListAllContainers(s.db, query.ListAllContainersRequest{
		WorkerID: &workerID,
	})
	if err != nil {
		// Without the list the stale-worker check cannot run for this worker.
		logger.ErrorCtx(ctx, "healthscan", "could not list worker containers", logger.F{"worker_id": workerID, "error": err})
		return nil
	}
	if containers == nil {
		return nil
	}

	var anomalies []Anomaly
	for _, c := range *containers {
		if c.Status == "running" {
			anomalies = append(anomalies, Anomaly{
				ID:            anomalyID(workerID, "stale_state", c.Name),
				Type:          AnomalyStaleState,
				WorkerID:      workerID,
				WorkerName:    workerName,
				ContainerName: c.Name,
				Message:       "Container shows as running but worker is offline",
				DetectedAt:    time.Now(),
			})
		}
	}
	return anomalies
}

func (s *Scanner) broadcast(anomalies []Anomaly) {
	s.adminHub.BroadcastJSON(map[string]any{
		"type":    "health_anomalies",
		"payload": anomalies,
	})
}

func anomalyID(workerID int, anomalyType, containerName string) string {
	return strings.Join([]string{
		strconv.Itoa(workerID),
		anomalyType,
		containerName,
	}, ":")
}

// ParseContainerNames extracts container names from heartbeat container_stats payload.
func ParseContainerNames(payload map[string]any) []string {
	statsRaw, ok := payload["container_stats"]
	if !ok {
		return nil
	}
	// container_stats is a JSON-decoded []any from the heartbeat
	statsSlice, ok := statsRaw.([]any)
	if !ok {
		return nil
	}
	var names []string
	for _, item := range statsSlice {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, ok := m["name"].(string); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

// ParseContainerNamesFromSync builds a name list from individual container_sync messages.
// Call this on each sync message and aggregate externally.
func ParseContainerNameFromSync(payload map[string]any) string {
	name, _ := payload["container_name"].(string)
	return name
}
