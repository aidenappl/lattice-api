package socket

import (
	"context"
	"encoding/json"
	"time"

	monitor "github.com/aidenappl/go-monitor"
)

// Worker -> Orchestrator message types
const (
	MsgHeartbeat             = "heartbeat"
	MsgContainerStatus       = "container_status"
	MsgContainerHealthStatus = "container_health_status"
	MsgContainerSync         = "container_sync"
	MsgContainerInventory    = "container_inventory"
	MsgDeploymentProgress    = "deployment_progress"
	MsgDeploymentStatus      = "deployment_status"
	MsgContainerLogs         = "container_logs"
	MsgRegistration          = "registration"
	MsgWorkerActionStatus    = "worker_action_status"
	MsgWorkerShutdown        = "worker_shutdown"
	MsgWorkerCrash           = "worker_crash"
	// MsgWorkerUpdates is lattice-runner's apt report (APL-925), unsolicited
	// every 6 h and 30 s after start.
	MsgWorkerUpdates = "worker_updates"
	MsgLifecycleLog  = "lifecycle_log"
	// MsgTokenRotated answers token_rotate: payload {request_id, ok, error?}
	// (APL-930). On ok it is the last message on the old socket.
	MsgTokenRotated = "token_rotated"
)

// Orchestrator -> Worker message types
const (
	MsgDeploy         = "deploy"
	MsgStart          = "start"
	MsgStop           = "stop"
	MsgKill           = "kill"
	MsgRestart        = "restart"
	MsgPause          = "pause"
	MsgUnpause        = "unpause"
	MsgRemove         = "remove"
	MsgRecreate       = "recreate"
	MsgPullImage      = "pull_image"
	MsgConnected      = "connected"
	MsgRebootOS       = "reboot_os"
	MsgUpgradeRunner  = "upgrade_runner"
	MsgStopAll        = "stop_all"
	MsgStartAll       = "start_all"
	MsgListVolumes    = "list_volumes"
	MsgCreateVolume   = "create_volume"
	MsgRemoveVolume   = "remove_volume"
	MsgListNetworks   = "list_networks"
	MsgCreateNetwork  = "create_network"
	MsgRemoveNetwork  = "remove_network"
	MsgForceRemove    = "force_remove"
	MsgDeploymentPing = "deployment_ping"
	// MsgTokenRotate replaces the runner's worker token: payload {token},
	// request_id on the envelope. Only for runners whose registration lists
	// the token_rotate capability (APL-930).
	MsgTokenRotate = "token_rotate"
)

// Worker -> Orchestrator response types for volume/network queries
const (
	MsgListVolumesResponse  = "list_volumes_response"
	MsgListNetworksResponse = "list_networks_response"
)

// Exec message types
const (
	MsgExecStart  = "exec_start"
	MsgExecInput  = "exec_input"
	MsgExecResize = "exec_resize"
	MsgExecClose  = "exec_close"
	MsgExecOutput = "exec_output"
)

// Database management: Orchestrator -> Worker
const (
	MsgDbCreate         = "db_create"
	MsgDbStart          = "db_start"
	MsgDbStop           = "db_stop"
	MsgDbRestart        = "db_restart"
	MsgDbRemove         = "db_remove"
	MsgDbSnapshot       = "db_snapshot"
	MsgDbRestore        = "db_restore"
	MsgDbUpdateSchedule = "db_update_schedule"
	MsgDbDeleteSnapshot = "db_delete_snapshot_file"
	// MsgDbMirrorSnapshot copies an existing snapshot to a second destination.
	MsgDbMirrorSnapshot = "db_mirror_snapshot"
	MsgBackupDestTest   = "backup_dest_test"
	// MsgDbSyncRequest asks a worker to report every database container it can
	// see. The reply (MsgDbSync) is the observed state the reconciler diffs
	// desired state against.
	MsgDbSyncRequest = "db_sync_request"
)

// Database management: Worker -> Orchestrator
const (
	MsgDbStatus               = "db_status"
	MsgDbHealthStatus         = "db_health_status"
	MsgDbSnapshotProgress     = "db_snapshot_status"
	MsgDbRestoreStatus        = "db_restore_status"
	MsgDbDeleteSnapshotResult = "db_delete_snapshot_result"
	MsgDbScheduleStatus       = "db_schedule_status"
	MsgDbMirrorStatus         = "db_mirror_status"
	MsgDbSync                 = "db_sync"
	MsgBackupDestTestResult   = "backup_dest_test_result"
)

// DbReplyTypes is every worker -> orchestrator message the database subsystem
// can produce. TestDbReplyTypesHaveHandlers asserts each one is dispatched.
//
// This list exists because db_delete_snapshot_result shipped with no constant
// and no handler, so snapshot deletions were silently discarded for months.
// Adding a reply type without wiring it now fails the build's test run.
var DbReplyTypes = []string{
	MsgDbStatus,
	MsgDbHealthStatus,
	MsgDbSnapshotProgress,
	MsgDbRestoreStatus,
	MsgDbDeleteSnapshotResult,
	MsgDbScheduleStatus,
	MsgDbMirrorStatus,
	MsgDbSync,
	MsgBackupDestTestResult,
}

// Payload keys that correlate a database command with its replies. Every
// db_* command carries all three and every reply echoes them back.
const (
	// PayloadDbInstanceID ties a reply to the row it should update. Its absence
	// from runner replies is why no managed database could ever leave "pending".
	PayloadDbInstanceID = "database_instance_id"
	// PayloadRequestID is unique per attempt.
	PayloadRequestID = "request_id"
	// PayloadIdempotencyKey is stable across retries of the same logical
	// operation, so a redelivered command after a reconnect is a no-op.
	PayloadIdempotencyKey = "idempotency_key"
	// PayloadPhase distinguishes a fast receipt acknowledgement from the
	// terminal outcome: "ack", "completed" or "failed".
	PayloadPhase = "phase"
)

// Payload keys carried by db_* commands.
//
// These are constants because the subsystem's defining failure mode was a
// sender and a receiver disagreeing on a key name, silently: the API sent
// `backup_destination`/`filename`/`snapshot_id`, the runner read
// `backup_dest`/`remote_path`/`restore_id`, and every mismatch produced an
// empty value rather than an error. Ten defects of that shape shipped. A name
// used in two places must be defined in one.
//
// TestDbCommandPayloadContract pins the exact key set of every command built
// from these; changing a value without changing the runner is a test failure,
// not a silent no-op.
const (
	PayloadContainerName     = "container_name"
	PayloadVolumeName        = "volume_name"
	PayloadRemoveVolume      = "remove_volume"
	PayloadEngine            = "engine"
	PayloadEngineVersion     = "engine_version"
	PayloadDatabaseName      = "database_name"
	PayloadUsername          = "username"
	PayloadPassword          = "password"
	PayloadRootPassword      = "root_password"
	PayloadPort              = "port"
	PayloadCPULimit          = "cpu_limit"
	PayloadMemoryLimit       = "memory_limit"
	PayloadAdoptVolume       = "adopt_existing_volume"
	PayloadBinlogRetention   = "binlog_retention_seconds"
	PayloadCron              = "cron"
	PayloadRetentionCount    = "retention_count"
	PayloadSnapshotID        = "snapshot_id"
	PayloadFilename          = "filename"
	PayloadBackupDestination = "backup_destination"
	PayloadSourceDestination = "source_destination"
	PayloadTargetDestination = "target_destination"
	PayloadDestType          = "type"
	PayloadDestConfig        = "config"
	PayloadScheduled         = "scheduled"
	PayloadStatus            = "status"
	PayloadSizeBytes         = "size_bytes"
	PayloadErrorMessage      = "error_message"
)

// Reply phases for PayloadPhase.
const (
	PhaseAck       = "ack"
	PhaseCompleted = "completed"
	PhaseFailed    = "failed"
)

// Admin client -> API message types
const (
	MsgSubscribe   = "subscribe"
	MsgUnsubscribe = "unsubscribe"
)

// Envelope is the standard message sent orchestrator -> worker.
//
// Every command is built with NewCommand, which gives it a CommandID and the
// request_id / trace_id of the work that caused it. The runner echoes all three
// on every reply that relates to the command, so a deploy started from the
// browser is one trace across lattice-web, the API and the runner. The fields
// are additive: an older runner ignores them.
type Envelope struct {
	Type      string         `json:"type"`
	CommandID string         `json:"command_id,omitempty"`
	RequestID string         `json:"request_id,omitempty"`
	TraceID   string         `json:"trace_id,omitempty"`
	WorkerID  string         `json:"worker_id,omitempty"`
	IssuedAt  *time.Time     `json:"issued_at,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// NewCommand builds an orchestrator -> worker command. CommandID is always a
// fresh monitor request id; RequestID and TraceID come from ctx (the HTTP
// request, or the background job that issued the command) and are left empty
// when ctx carries none, or carries one Monitor would reject.
func NewCommand(ctx context.Context, msgType string, payload map[string]any) Envelope {
	env := Envelope{
		Type:      msgType,
		CommandID: monitor.NewRequestID(),
		Payload:   payload,
	}
	if ctx == nil {
		return env
	}
	if id := monitor.RequestID(ctx); id != "" && monitor.ValidCorrelationID(id) {
		env.RequestID = id
	}
	if id := monitor.TraceID(ctx); id != "" && monitor.ValidCorrelationID(id) {
		env.TraceID = id
	}
	return env
}

// IncomingMessage is a message from worker -> orchestrator.
//
// Replies to a command echo its CommandID, RequestID and TraceID. Unsolicited
// messages (heartbeat, container_sync, metrics, logs) carry none, and older
// runners never set them, so every consumer must tolerate their absence.
type IncomingMessage struct {
	Type      string          `json:"type"`
	CommandID string          `json:"command_id,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	TraceID   string          `json:"trace_id,omitempty"`
	WorkerID  string          `json:"worker_id,omitempty"`
	Status    string          `json:"status,omitempty"`
	Payload   map[string]any  `json:"payload,omitempty"`
	Raw       json.RawMessage `json:"-"`
}

// Context returns a context carrying the ids of the command this message
// replies to, so its handler's log events join the originating request's
// trace. RequestID falls back to CommandID when a runner echoed only that.
// Ids Monitor would reject are dropped. A message with no ids yields parent
// unchanged.
func (m IncomingMessage) Context(parent context.Context) context.Context {
	if parent == nil {
		parent = context.Background()
	}
	ctx := parent
	requestID := m.RequestID
	if requestID == "" || !monitor.ValidCorrelationID(requestID) {
		requestID = m.CommandID
	}
	if requestID != "" && monitor.ValidCorrelationID(requestID) {
		ctx = monitor.WithRequestID(ctx, requestID)
	}
	if m.TraceID != "" && monitor.ValidCorrelationID(m.TraceID) {
		ctx = monitor.WithTraceID(ctx, m.TraceID)
	}
	return ctx
}
