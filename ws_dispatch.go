package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/healthscan"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/mailer"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/routers"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/aidenappl/lattice-api/webhooks"

	"net/http"

	"github.com/aidenappl/lattice-api/middleware"
)

// msgSem limits concurrent message handler goroutines to prevent unbounded
// goroutine growth under heavy WebSocket traffic.
var msgSem = make(chan struct{}, 100)

// POOL_SATURATED_LOG_INTERVAL is the least time between two "worker handler
// pool saturated" warnings; the ones in between are counted into the next.
const POOL_SATURATED_LOG_INTERVAL = time.Minute

var poolSaturation struct {
	mu      sync.Mutex
	lastLog time.Time
	missed  int
}

// logPoolSaturated warns that every msgSem slot is taken — at most once per
// POOL_SATURATED_LOG_INTERVAL, carrying how many saturations went unlogged.
func logPoolSaturated(name string) {
	poolSaturation.mu.Lock()
	now := time.Now()
	if !poolSaturation.lastLog.IsZero() && now.Sub(poolSaturation.lastLog) < POOL_SATURATED_LOG_INTERVAL {
		poolSaturation.missed++
		poolSaturation.mu.Unlock()
		return
	}
	suppressed := poolSaturation.missed
	poolSaturation.lastLog, poolSaturation.missed = now, 0
	poolSaturation.mu.Unlock()

	logger.WarnCtx(context.Background(), "worker", "worker handler pool saturated", logger.F{
		"slots":               cap(msgSem),
		"handler":             name,
		"unlogged_since_last": suppressed,
	})
}

// safeGo runs fn on a pooled goroutine. When the pool is full it blocks the
// caller — the worker's read pump — until a slot frees, which is the intended
// backpressure; saturation is logged so that stall is not silent.
func safeGo(name string, fn func()) {
	select {
	case msgSem <- struct{}{}: // acquire semaphore
	default:
		logPoolSaturated(name)
		msgSem <- struct{}{}
	}
	go func() {
		defer func() { <-msgSem }() // release semaphore
		defer logger.Recover(name)
		fn()
	}()
}

// logWorkerWriteErr records a failed write of worker state. These writes used
// to discard their error, so a worker whose status stopped updating left no
// trace of why.
func logWorkerWriteErr(op string, workerID int, err error) {
	if err != nil {
		logger.ErrorCtx(context.Background(), "worker", op+" failed", logger.F{"worker_id": workerID, "error": err})
	}
}

// configureWorkerHandler sets up OnConnect, OnDisconnect, and OnMessage
// callbacks for the worker WebSocket handler.
func configureWorkerHandler(wh *socket.WorkerHandler, adminHub *socket.AdminHub, scanner *healthscan.Scanner) {
	wh.OnConnect = func(session *socket.WorkerSession) {
		connectFields := logger.F{"worker_id": session.WorkerID, "remote_ip": session.RemoteIP}
		if w, err := query.GetWorkerByID(db.DB, session.WorkerID); err == nil {
			connectFields["worker_name"] = w.Name
			if w.RunnerVersion != nil {
				// As last registered: an upgraded runner reports its new
				// version in the registration that follows.
				connectFields["runner_version"] = *w.RunnerVersion
			}
		} else {
			logger.WarnCtx(context.Background(), "worker", "failed to load worker for connect event", logger.F{"worker_id": session.WorkerID, "error": err})
		}
		logger.EventCtx(context.Background(), logger.LevelInfo, "worker.connected", "worker", "worker connected", connectFields)
		logWorkerWriteErr("heartbeat update", session.WorkerID, query.UpdateWorkerHeartbeat(db.DB, session.WorkerID, "online"))
		mailer.CancelDisconnectAlert(session.WorkerID)
		adminHub.BroadcastJSON(map[string]any{
			"type":      "worker_connected",
			"worker_id": session.WorkerID,
		})

		// Distribute database snapshot schedules to the reconnected worker
		safeGo("db-schedule-sync", func() {
			routers.DistributeDbSchedules(session.WorkerID, wh.Hub)
		})

		// Ask the worker what database containers it actually has before
		// trusting anything stored about them. Anything that changed while it
		// was offline is corrected now rather than up to a reconcile interval
		// later.
		safeGo("db-sync-request", func() {
			dbReconciler.RequestSync(context.Background(), session.WorkerID)
		})
	}

	wh.OnDisconnect = func(session *socket.WorkerSession, err error) {
		workerName := fmt.Sprintf("Worker %d", session.WorkerID)
		w, wErr := query.GetWorkerByID(db.DB, session.WorkerID)
		if wErr == nil {
			workerName = w.Name
		} else {
			logger.WarnCtx(context.Background(), "worker", "failed to load worker for disconnect event", logger.F{"worker_id": session.WorkerID, "error": wErr})
		}

		fields := logger.F{
			"worker_id":     session.WorkerID,
			"worker_name":   workerName,
			"remote_ip":     session.RemoteIP,
			"connected_for": time.Since(session.ConnectedAt).Round(time.Second).String(),
		}
		if err != nil {
			fields["cause"] = err.Error()
		}
		// A worker that announced worker_shutdown first is a planned stop (an
		// upgrade, a reboot); only an unannounced drop is worth a warning.
		level := logger.LevelWarn
		if session.GracefulShutdown.Load() {
			fields["graceful"] = true
			level = logger.LevelInfo
		}
		// A replaced session is a reconnect, not an outage: the new session is
		// already registered and its OnConnect has run. Marking the worker
		// offline, firing the webhook or scheduling an alert here would undo
		// that — and nothing would cancel the alert.
		if session.Replaced.Load() {
			fields["replaced"] = true
			logger.EventCtx(context.Background(), logger.LevelInfo, "worker.disconnected", "worker", "worker disconnected", fields)
			return
		}
		logger.EventCtx(context.Background(), level, "worker.disconnected", "worker", "worker disconnected", fields)
		logWorkerWriteErr("offline status update", session.WorkerID, query.UpdateWorkerHeartbeat(db.DB, session.WorkerID, "offline"))
		adminHub.BroadcastJSON(map[string]any{
			"type":      "worker_disconnected",
			"worker_id": session.WorkerID,
		})
		webhooks.Fire("worker.disconnected", map[string]any{
			"worker_id":   session.WorkerID,
			"worker_name": workerName,
		})
		wID := session.WorkerID
		wName := workerName
		mailer.ScheduleDisconnectAlert(wID, func() {
			mailer.Notify(mailer.WorkerDisconnectedEmail(wID, wName, time.Now()))
		})
	}

	wh.OnMessage = func(session *socket.WorkerSession, msg socket.IncomingMessage) {
		// A reply to a command carries the command's request_id/trace_id, so
		// what its handler logs joins the request that issued the command.
		// Unsolicited messages carry none and ctx stays empty of ids.
		ctx := msg.Context(context.Background())
		switch msg.Type {
		case socket.MsgHeartbeat:
			logWorkerWriteErr("heartbeat update", session.WorkerID, query.UpdateWorkerHeartbeat(db.DB, session.WorkerID, "online"))
			if rv, ok := msg.Payload["runner_version"].(string); ok && rv != "" {
				logWorkerWriteErr("runner version update", session.WorkerID, query.UpdateWorkerRunnerVersion(db.DB, session.WorkerID, rv))
			}
			handleHeartbeatMetrics(session.WorkerID, msg.Payload)
			if names := healthscan.ParseContainerNames(msg.Payload); len(names) > 0 {
				scanner.UpdateWorkerContainers(session.WorkerID, names)
			}
			adminHub.BroadcastJSON(map[string]any{
				"type":      "worker_heartbeat",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})

		case socket.MsgRegistration:
			osStr, _ := msg.Payload["os"].(string)
			arch, _ := msg.Payload["arch"].(string)
			dockerVersion, _ := msg.Payload["docker_version"].(string)
			ipAddress, _ := msg.Payload["ip_address"].(string)
			runnerVersion, _ := msg.Payload["runner_version"].(string)

			// Resolve pending upgrade action on reconnect
			if runnerVersion != "" {
				if worker, err := query.GetWorkerByID(db.DB, session.WorkerID); err == nil && worker.PendingAction != nil {
					var pa map[string]string
					if json.Unmarshal([]byte(*worker.PendingAction), &pa) == nil && pa["action"] == "upgrade_runner" {
						oldVersion := ""
						if worker.RunnerVersion != nil {
							oldVersion = *worker.RunnerVersion
						}
						logWorkerWriteErr("pending action clear", session.WorkerID, query.SetWorkerPendingAction(db.DB, session.WorkerID, nil))
						status := "success"
						message := fmt.Sprintf("upgraded to %s", runnerVersion)
						if runnerVersion == oldVersion {
							status = "failed"
							message = "runner restarted with same version"
						}
						adminHub.BroadcastJSON(map[string]any{
							"type":      "worker_action_status",
							"worker_id": session.WorkerID,
							"payload": map[string]any{
								"action":  "upgrade_runner",
								"status":  status,
								"message": message,
							},
						})
					}
				}
			}

			logWorkerWriteErr("worker info update", session.WorkerID, query.UpdateWorkerInfo(db.DB, session.WorkerID, osStr, arch, dockerVersion, ipAddress, runnerVersion))
			// APL-930: a VM's runner registering on its seed token marks the VM online.
			if routers.VMs != nil {
				routers.VMs.OnWorkerRegistered(ctx, session.WorkerID, ipAddress, routers.WorkerRegistration{
					TokenID: session.TokenID, Capabilities: routers.ParseCapabilities(msg.Payload)})
			}

		case socket.MsgTokenRotated:
			// APL-930: the runner's answer to token_rotate (never carries a token).
			if routers.VMs != nil && routers.VMs.Rotator != nil {
				reqID, _ := msg.Payload["request_id"].(string)
				if reqID == "" {
					reqID = msg.RequestID
				}
				ok, _ := msg.Payload["ok"].(bool)
				errMsg, _ := msg.Payload["error"].(string)
				routers.VMs.Rotator.OnReply(ctx, session.WorkerID, reqID, ok, errMsg)
			}

		case socket.MsgDeploymentProgress:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "deployment_progress",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			if cn, _ := msg.Payload["container_name"].(string); cn != "" {
				if message, _ := msg.Payload["message"].(string); message != "" {
					// The managed container's own name when there is one, so
					// "courier-worker" is not cut to "courier" (APL-1197).
					canonical := stripDeploySuffix(cn)
					if c, err := containerNameCache.LookupReported(cn); err == nil {
						canonical = c.Name
					}
					lcPayload := map[string]any{
						"container_name": canonical,
						"event":          "deploy",
						"message":        message,
					}
					handleLifecycleLog(ctx, session.WorkerID, lcPayload)
					adminHub.BroadcastJSON(map[string]any{
						"type":      "lifecycle_log",
						"worker_id": session.WorkerID,
						"payload":   lcPayload,
					})
				}
			}
			handleDeploymentProgress(ctx, msg.Payload)

		case socket.MsgDeploymentStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "deployment_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			if depID, ok := msg.Payload["deployment_id"].(float64); ok {
				// Kept so a stall/timeout force-fail can tell whether the runner is
				// still executing the deploy (see routers.failDeployment).
				inProgress, _ := msg.Payload["in_progress"].(bool)
				routers.RecordRunnerDeploymentStatus(int(depID), inProgress)
				message, _ := msg.Payload["message"].(string)
				if message != "" {
					stage := "status_check"
					if err := query.CreateDeploymentLog(db.DB, query.CreateDeploymentLogRequest{
						DeploymentID: int(depID),
						Level:        "info",
						Stage:        &stage,
						Message:      fmt.Sprintf("Runner status check: %s", message),
					}); err != nil {
						logger.ErrorCtx(ctx, "deploy", "deployment log write failed", logger.F{"deployment_id": int(depID), "error": err})
					}
				}
			}

		case socket.MsgContainerStatus:
			enriched := handleContainerStatus(ctx, session.WorkerID, msg.Payload)
			adminHub.BroadcastJSON(map[string]any{
				"type":      "container_status",
				"worker_id": session.WorkerID,
				"payload":   enriched,
			})
			if action, _ := msg.Payload["action"].(string); action == "stop" || action == "kill" {
				webhooks.Fire("container.status", enriched)
			}
			if status, _ := msg.Payload["status"].(string); status == "error" {
				webhooks.Fire("container.status", enriched)
			}

		case socket.MsgContainerHealthStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "container_health_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("container-health", func() { handleContainerHealthStatus(ctx, msg.Payload) })
			hs, _ := msg.Payload["health_status"].(string)
			cName, _ := msg.Payload["container_name"].(string)
			if hs == "unhealthy" {
				webhooks.Fire("container.unhealthy", msg.Payload)
				if mailer.TrackUnhealthy(cName) && mailer.ShouldAlert("container.unhealthy", cName) {
					containerID := 0
					if c, cErr := query.GetContainerByName(db.DB, cName); cErr == nil && c != nil {
						containerID = c.ID
					}
					mailer.Notify(mailer.ContainerUnhealthyEmail(containerID, cName, time.Now()))
				}
			} else if hs == "healthy" && cName != "" {
				mailer.ClearUnhealthy(cName)
			}

		case socket.MsgContainerSync:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "container_sync",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			if containerName, _ := msg.Payload["container_name"].(string); containerName != "" {
				if strings.Contains(containerName, "-retired-") ||
					strings.HasSuffix(containerName, "-lattice-retired") ||
					strings.HasSuffix(containerName, "-lattice-updating") {
					latticeStatus, _ := msg.Payload["status"].(string)
					adminHub.BroadcastJSON(map[string]any{
						"type":      "orphaned_container",
						"worker_id": session.WorkerID,
						"payload": map[string]any{
							"container_name": containerName,
							"status":         latticeStatus,
						},
					})
				}
			}
			safeGo("container-sync", func() {
				// A missing container back on the worker (redeploy,
				// recreate): rescan now so missing_container clears within
				// seconds rather than at the next 5-minute scan (APL-963).
				if handleContainerSync(session.WorkerID, msg.Payload) {
					scanner.RequestScan()
				}
			})

		case socket.MsgContainerInventory:
			// The worker's complete container list (APL-963). It feeds the
			// health scanner (authoritative over heartbeat container_stats,
			// which lists running containers only) and marks stack containers
			// gone from the worker as missing.
			if names, ok := parseInventoryNames(msg.Payload); ok {
				scanner.UpdateWorkerInventory(session.WorkerID, names)
				workerID := session.WorkerID
				busy := parseInventoryBusy(msg.Payload)
				safeGo("container-inventory", func() {
					if handleContainerInventory(ctx, workerID, names, busy) {
						scanner.RequestScan()
					}
				})
			}

		case socket.MsgContainerLogs:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "container_logs",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			// Inline, not through safeGo: handleContainerLog only queues the line
			// (containerLogs.Add never waits on the database), so it cannot hold
			// the read pump, and a log flood must not take the msgSem slots that
			// status and health messages need. See containerLogBatcher.Add.
			handleContainerLog(session.WorkerID, msg.Payload)

		case socket.MsgLifecycleLog:
			handleLifecycleLog(ctx, session.WorkerID, msg.Payload)
			adminHub.BroadcastJSON(map[string]any{
				"type":      "lifecycle_log",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})

		case socket.MsgWorkerUpdates:
			if err := routers.IngestWorkerUpdates(session.WorkerID, msg); err != nil {
				logger.WarnCtx(context.Background(), "worker", "failed to store worker updates", logger.F{"worker_id": session.WorkerID, "error": err})
			} else {
				adminHub.BroadcastJSON(map[string]any{"type": "worker_updates", "worker_id": session.WorkerID})
			}

		case socket.MsgWorkerActionStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "worker_action_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			actionName, _ := msg.Payload["action"].(string)
			actionStatus, _ := msg.Payload["status"].(string)
			actionMessage, _ := msg.Payload["message"].(string)
			if actionName == "upgrade_runner" || actionName == "reboot_os" {
				if actionStatus == "success" || actionStatus == "failed" || actionStatus == "error" {
					logWorkerWriteErr("pending action clear", session.WorkerID, query.SetWorkerPendingAction(db.DB, session.WorkerID, nil))
				} else {
					actionData := map[string]string{
						"action":     actionName,
						"status":     actionStatus,
						"message":    actionMessage,
						"started_at": time.Now().UTC().Format(time.RFC3339),
					}
					actionBytes, _ := json.Marshal(actionData)
					actionJSON := string(actionBytes)
					logWorkerWriteErr("pending action update", session.WorkerID, query.SetWorkerPendingAction(db.DB, session.WorkerID, &actionJSON))
				}
			}

		case socket.MsgWorkerShutdown:
			reason, _ := msg.Payload["reason"].(string)
			message, _ := msg.Payload["message"].(string)
			session.GracefulShutdown.Store(true)
			logger.InfoCtx(ctx, "worker", "shutting down gracefully", logger.F{"worker_id": session.WorkerID, "reason": reason})
			writeWorkerLifecycleLogs(session.WorkerID, "worker_shutdown", message)
			adminHub.BroadcastJSON(map[string]any{
				"type":      "worker_shutdown",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})

		case socket.MsgWorkerCrash:
			goroutine, _ := msg.Payload["goroutine"].(string)
			panicMsg, _ := msg.Payload["panic"].(string)
			logger.ErrorCtx(ctx, "worker", "crash detected", logger.F{"worker_id": session.WorkerID, "goroutine": goroutine, "panic": panicMsg})
			crashMsg := fmt.Sprintf("worker crashed: %s (goroutine: %s)", panicMsg, goroutine)
			writeWorkerLifecycleLogs(session.WorkerID, "worker_crash", crashMsg)
			adminHub.BroadcastJSON(map[string]any{
				"type":      "worker_crash",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			webhooks.Fire("worker.crash", map[string]any{
				"worker_id": session.WorkerID,
				"goroutine": goroutine,
				"panic":     panicMsg,
			})
			workerCrashName := fmt.Sprintf("Worker %d", session.WorkerID)
			if w, wErr := query.GetWorkerByID(db.DB, session.WorkerID); wErr == nil {
				workerCrashName = w.Name
			}
			if mailer.ShouldAlert("worker.crash", fmt.Sprintf("%d", session.WorkerID)) {
				mailer.Notify(mailer.WorkerCrashedEmail(session.WorkerID, workerCrashName, goroutine, panicMsg, time.Now()))
			}

		case socket.MsgListVolumesResponse:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "list_volumes_response",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})

		case socket.MsgListNetworksResponse:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "list_networks_response",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})

		case socket.MsgExecOutput:
			// A shell's output is the shell: only sessions that may run one
			// get it (APL-1232), so a viewer or a token without
			// containers:exec can't watch someone else's.
			adminHub.BroadcastJSONWhere(map[string]any{
				"type":      "exec_output",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			}, mayExec)

		// ── Database management responses ─────────────────────────────────
		case socket.MsgDbStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-status", func() { handleDbStatus(ctx, session.WorkerID, msg.Payload) })

		case socket.MsgDbHealthStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_health_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-health", func() {
				instanceID := payloadInt(msg.Payload, socket.PayloadDbInstanceID)
				hs, _ := msg.Payload["health_status"].(string)
				if instanceID == 0 || hs == "" {
					return
				}
				message, _ := msg.Payload["message"].(string)
				dbLifecycle.SetHealth(instanceID, structs.DatabaseHealth(hs), message)
			})

		case socket.MsgDbMirrorStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_mirror_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-mirror", func() { handleMirrorStatus(ctx, msg.Payload) })

		case socket.MsgDbSync:
			// Full per-worker report of observed database containers. This is
			// the level-triggered input the reconciler diffs against desired
			// state, so a lost db_status can no longer strand an instance.
			safeGo("db-sync", func() {
				if orphans := handleDbSync(ctx, session.WorkerID, msg.Payload); orphans != nil {
					scanner.UpdateWorkerDatabaseOrphans(session.WorkerID, *orphans)
				}
			})

		case socket.MsgDbSnapshotProgress:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_snapshot_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-snapshot", func() {
				// snapshot_id arrives as a JSON number; payloadInt also tolerates
				// the string form older runners sent.
				snapshotID := payloadInt(msg.Payload, socket.PayloadSnapshotID)
				status, _ := msg.Payload[socket.PayloadStatus].(string)
				if status == "" {
					return
				}

				// A scheduled snapshot has no row yet — the runner's own cron
				// started it, so nothing created one. Adopt it by
				// (database_instance_id, filename), which is why the runner
				// computes the filename before it can fail.
				if snapshotID == 0 {
					instanceID := payloadInt(msg.Payload, socket.PayloadDbInstanceID)
					filename, _ := msg.Payload[socket.PayloadFilename].(string)
					if instanceID == 0 || filename == "" {
						logger.WarnCtx(ctx, "database", "snapshot status with neither snapshot_id nor (instance,filename) — dropping", logger.F{
							"worker_id": session.WorkerID,
							"status":    status,
						})
						return
					}
					snapshot, err := ensureScheduledSnapshotRow(instanceID, filename)
					if err != nil {
						logger.ErrorCtx(ctx, "database", "failed to adopt scheduled snapshot", logger.F{
							"database_instance_id": instanceID, "filename": filename, "error": err,
						})
						return
					}
					snapshotID = snapshot.ID
				}
				var sizeBytes *int64
				if sb, ok := msg.Payload["size_bytes"].(float64); ok && sb > 0 {
					v := int64(sb)
					sizeBytes = &v
				}
				var errMsg *string
				if em, ok := msg.Payload["error_message"].(string); ok && em != "" {
					errMsg = &em
				}
				if err := query.UpdateSnapshotStatus(db.DB, snapshotID, status, sizeBytes, errMsg); err != nil {
					logger.ErrorCtx(ctx, "database", "failed to update snapshot status", logger.F{
						"snapshot_id": snapshotID, "status": status, "error": err,
					})
					return
				}
				instanceID := payloadInt(msg.Payload, socket.PayloadDbInstanceID)
				if instanceID != 0 && status == "failed" {
					detail := "snapshot failed"
					if errMsg != nil {
						detail = *errMsg
					}
					dbLifecycle.RecordEvent(instanceID, structs.DBEventFailed, "snapshot "+detail, "worker")
				}

				// A completed snapshot is the moment retention becomes
				// meaningful: there is a new copy, so the oldest may go. It is
				// also proof the schedule is alive again.
				// Close the scheduled run this snapshot belongs to, if any. A run
				// left open blocks every later slot via skip-on-overrun.
				if status == "completed" || status == "failed" {
					closeRunForSnapshot(ctx, snapshotID, status == "completed")
				}

				if status == "completed" {
					recordPrimaryReplicaAndMirror(ctx, snapshotID, sizeBytes, wh.Hub)
				}

				if instanceID != 0 && status == "completed" {
					dbLifecycle.ClearWarning(instanceID, structs.DBErrCodeBackupStale)
					// A delete that was waiting on this snapshot can now proceed.
					// Retention is skipped in that case: the instance is on its
					// way out, and expiring an old copy while destroying the
					// database would be exactly the wrong moment.
					if !finaliseDeleteAfterSnapshot(ctx, instanceID, wh.Hub) {
						applySnapshotRetention(ctx, instanceID, wh.Hub)
					}
				}
			})

		case socket.MsgDbRestoreStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_restore_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-restore", func() {
				instanceID := payloadInt(msg.Payload, socket.PayloadDbInstanceID)
				status, _ := msg.Payload["status"].(string)
				if instanceID == 0 || status == "" {
					return
				}
				message, _ := msg.Payload["error_message"].(string)
				if message == "" {
					message = "restore " + status
				}
				kind := structs.DBEventTransition
				if status == "failed" {
					kind = structs.DBEventFailed
				}
				dbLifecycle.RecordEvent(instanceID, kind, message, "worker")
			})

		case socket.MsgDbDeleteSnapshotResult:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_delete_snapshot_result",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-delete-snapshot", func() {
				snapshotID := payloadInt(msg.Payload, "snapshot_id")
				status, _ := msg.Payload["status"].(string)
				if snapshotID == 0 {
					return
				}
				// The row is soft-deleted optimistically when the command is
				// issued; a failure here means the remote file outlived it.
				if status == "failed" || status == "error" {
					detail, _ := msg.Payload["message"].(string)
					// Not retried: the row is already gone, so nothing will ask
					// again and the remote file is orphaned. That makes it an error.
					logger.ErrorCtx(ctx, "database", "worker failed to delete snapshot file", logger.F{
						"snapshot_id": snapshotID, "worker_id": session.WorkerID, "detail": detail,
					})
				}
			})

		case socket.MsgDbScheduleStatus:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "db_schedule_status",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
			safeGo("db-schedule-status", func() {
				instanceID := payloadInt(msg.Payload, socket.PayloadDbInstanceID)
				status, _ := msg.Payload["status"].(string)
				if instanceID == 0 {
					return
				}
				message, _ := msg.Payload["message"].(string)
				if message == "" {
					message = "snapshot schedule " + status
				}
				kind := structs.DBEventTransition
				if status == "failed" || status == "error" {
					kind = structs.DBEventFailed
				}
				dbLifecycle.RecordEvent(instanceID, kind, message, "worker")
			})

		case socket.MsgBackupDestTestResult:
			adminHub.BroadcastJSON(map[string]any{
				"type":      "backup_dest_test_result",
				"worker_id": session.WorkerID,
				"payload":   msg.Payload,
			})
		}
	}
}

// execRefusal says why a session may not relay a container shell, or "" when
// it may. Exec is effectively RCE: editor+ only (the role captured from the
// user at connect), and an API token with explicit scopes also needs
// containers:exec, whatever else it holds (APL-1232). Nil-scope tokens and
// people keep the role check alone.
func execRefusal(s *socket.AdminSession) string {
	if s.Role != "admin" && s.Role != "editor" {
		return "role"
	}
	if s.APIToken && !middleware.TokenScopeAllows(s.Scopes, middleware.ScopeContainersExec) {
		return "scope_missing"
	}
	return ""
}

func mayExec(s *socket.AdminSession) bool { return execRefusal(s) == "" }

// refuseExec drops an exec message the session may not send, with a warn log
// (exec.denied for a missing scope). An exec_start refused for its scope gets
// an exec_output error back for its command_id, which the web terminal shows.
func refuseExec(session *socket.AdminSession, msg socket.IncomingMessage, workerID int) bool {
	switch execRefusal(session) {
	case "":
		return false
	case "role":
		logger.WarnCtx(context.Background(), "socket", "rejected exec relay for insufficient role", logger.F{"session_id": session.ID, "role": session.Role, "type": msg.Type})
	default:
		logger.EventCtx(context.Background(), logger.LevelWarn, "exec.denied", "socket", "exec relay denied",
			logger.F{"code": "scope_missing", "needed": middleware.ScopeContainersExec, "session_id": session.ID, "type": msg.Type})
		if msg.Type == socket.MsgExecStart {
			session.SendJSON(map[string]any{
				"type":      "exec_output",
				"worker_id": workerID,
				"payload": map[string]any{
					"command_id": msg.CommandID, "code": "scope_missing", "needed": middleware.ScopeContainersExec,
					"error": "api token lacks the " + middleware.ScopeContainersExec + " scope",
				},
			})
		}
	}
	return true
}

// configureAdminHandler sets up authentication and message handling
// for the admin WebSocket handler.
func configureAdminHandler(ah *socket.AdminHandler, workerHub *socket.WorkerHub) {
	ah.AuthFunc = func(r *http.Request) (*structs.User, bool) {
		user, ok := middleware.GetUserFromContext(r.Context())
		if !ok || user == nil {
			return nil, false
		}
		// Pending users must never get the admin stream or the exec relay.
		if user.Role == "pending" {
			return nil, false
		}
		return user, true
	}
	ah.TokenScopesFunc = func(r *http.Request) (string, bool) {
		return middleware.GetAPITokenScopesFromContext(r.Context())
	}

	ah.OnMessage = func(session *socket.AdminSession, msg socket.IncomingMessage) {
		switch msg.Type {
		case socket.MsgSubscribe:
			if topics, ok := msg.Payload["topics"].([]any); ok {
				strs := make([]string, 0, len(topics))
				for _, t := range topics {
					if s, ok := t.(string); ok {
						strs = append(strs, s)
					}
				}
				session.Subscribe(strs)
			}

		case socket.MsgUnsubscribe:
			if topics, ok := msg.Payload["topics"].([]any); ok {
				strs := make([]string, 0, len(topics))
				for _, t := range topics {
					if s, ok := t.(string); ok {
						strs = append(strs, s)
					}
				}
				session.Unsubscribe(strs)
			} else {
				session.Unsubscribe(nil)
			}

		case socket.MsgExecStart, socket.MsgExecInput, socket.MsgExecResize, socket.MsgExecClose:
			workerIDFloat, _ := msg.Payload["worker_id"].(float64)
			workerID := int(workerIDFloat)
			if refuseExec(session, msg, workerID) {
				return
			}
			if workerID == 0 {
				return
			}
			// The browser's command_id is passed through unchanged: the exec
			// session is keyed by it end to end. NewCommand only mints one when
			// the browser sent none.
			cmd := socket.NewCommand(msg.Context(context.Background()), msg.Type, msg.Payload)
			if msg.CommandID != "" {
				cmd.CommandID = msg.CommandID
			}
			if err := workerHub.SendJSONToWorker(workerID, cmd); err != nil {
				logger.WarnCtx(context.Background(), "socket", "exec relay to worker failed", logger.F{"worker_id": workerID, "type": msg.Type, "error": err})
			}
		}
	}
}
