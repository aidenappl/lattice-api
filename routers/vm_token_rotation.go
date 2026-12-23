package routers

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	monitor "github.com/aidenappl/go-monitor"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/aidenappl/lattice-api/tools"
)

// Seed-token rotation (APL-930 follow-up). A VM's runner joins on the worker
// token baked into its seed ISO. Right after the join, a runner advertising
// the token_rotate capability is sent a freshly minted worker token; it
// persists it, answers token_rotated, closes and redials with it. Only once
// a connection authenticates with the new token is the seed token revoked.
// No reply or reconnect within TokenRotateTimeout: one retry with the same
// token, then vm.token_rotate_failed (P3) and the seed token stays valid.
// Neither token is ever logged.

const (
	// CapTokenRotate is the runner capability (registration.capabilities).
	CapTokenRotate = "token_rotate"
	// TokenRotateTimeout is how long one attempt waits for the reconnect.
	TokenRotateTimeout = 2 * time.Minute
	// tokenRotateAttempts: the first send and one retry.
	tokenRotateAttempts = 2
)

// vms.token_rotation values.
const (
	TOKEN_ROTATION_PENDING     = "pending"
	TOKEN_ROTATION_ROTATED     = "rotated"
	TOKEN_ROTATION_UNSUPPORTED = "unsupported"
	TOKEN_ROTATION_FAILED      = "failed"
)

// RotationStore is the persistence a rotation needs; tests pass a fake.
type RotationStore interface {
	// MintWorkerToken creates an active worker token and returns its id and
	// plaintext (the plaintext is never stored).
	MintWorkerToken(workerID int, name string) (tokenID int, token string, err error)
	RevokeWorkerToken(tokenID int) error
	// SetVMTokenRotation records the state; rotatedAt and tokenID only when
	// non-nil.
	SetVMTokenRotation(vmID int, state string, rotatedAt *time.Time, tokenID *int) error
	// RotatingVM finds a VM on the worker whose unfinished rotation minted
	// tokenID (after an API restart, or a reconnect after the failure).
	RotatingVM(workerID, tokenID int) (vmID int, seedTokenID *int, err error)
}

// TokenRotator runs seed-token rotations.
type TokenRotator struct {
	// Send queues a message to a connected worker.
	Send  func(workerID int, v any) error
	Store RotationStore
	Now   func() time.Time
	// Emit records an event (tests capture it; nil logs it).
	Emit    func(ctx context.Context, level logger.Level, event, msg string, fields logger.F)
	Timeout time.Duration

	mu      sync.Mutex
	pending map[int]*rotation // by worker id
}

type rotation struct {
	vmID, workerID int
	seedTokenID    int
	newTokenID     int
	token          string // memory only, for the retry
	requestIDs     []string
	attempts       int
	deadline       time.Time
	acked          bool
	lastError      string
}

func (t *TokenRotator) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

func (t *TokenRotator) emit(ctx context.Context, level logger.Level, event, msg string, f logger.F) {
	if t.Emit != nil {
		t.Emit(ctx, level, event, msg, f)
		return
	}
	logger.EventCtx(ctx, level, event, "vm", msg, f)
}

func (t *TokenRotator) timeout() time.Duration {
	if t.Timeout > 0 {
		return t.Timeout
	}
	return TokenRotateTimeout
}

// HasCapability reports whether a registration's capabilities (a JSON array;
// missing means none) include c.
func HasCapability(caps []string, c string) bool { return slices.Contains(caps, c) }

// ParseCapabilities reads registration.payload.capabilities.
func ParseCapabilities(payload map[string]any) []string {
	raw, _ := payload["capabilities"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Start begins a VM's rotation after its runner joined on the seed token.
func (t *TokenRotator) Start(ctx context.Context, vm *structs.VM, workerID int, caps []string) {
	f := logger.F{"vm_id": vm.ID, "worker_id": workerID, "server_id": vm.ServerID}
	if !HasCapability(caps, CapTokenRotate) {
		if vm.TokenRotation != nil && *vm.TokenRotation == TOKEN_ROTATION_UNSUPPORTED {
			return // warned already
		}
		if err := t.Store.SetVMTokenRotation(vm.ID, TOKEN_ROTATION_UNSUPPORTED, nil, nil); err != nil {
			logger.WarnCtx(ctx, "vm", "could not record token rotation state", logger.F{"vm_id": vm.ID, "error": err})
		}
		t.emit(ctx, logger.LevelWarn, "vm.token_rotate_unsupported", "the vm's runner can't rotate its seed token: upgrade lattice-runner; the seed token stays valid", f)
		return
	}
	if vm.WorkerTokenID == nil {
		t.fail(ctx, vm.ID, workerID, f, "no seed token is recorded for the vm")
		return
	}
	tokenID, token, err := t.Store.MintWorkerToken(workerID, "vm rotated (vm "+strconv.Itoa(vm.ID)+")")
	if err != nil {
		t.fail(ctx, vm.ID, workerID, f, "could not mint a worker token: "+err.Error())
		return
	}
	if err := t.Store.SetVMTokenRotation(vm.ID, TOKEN_ROTATION_PENDING, nil, &tokenID); err != nil {
		logger.WarnCtx(ctx, "vm", "could not record token rotation state", logger.F{"vm_id": vm.ID, "error": err})
	}
	r := &rotation{vmID: vm.ID, workerID: workerID, seedTokenID: *vm.WorkerTokenID, newTokenID: tokenID, token: token}
	t.mu.Lock()
	if t.pending == nil {
		t.pending = map[int]*rotation{}
	}
	t.pending[workerID] = r
	t.send(ctx, r)
	t.mu.Unlock()
}

// send makes one attempt; the caller holds t.mu.
func (t *TokenRotator) send(ctx context.Context, r *rotation) {
	r.attempts++
	r.acked = false
	r.deadline = t.now().Add(t.timeout())
	reqID := monitor.NewRequestID()
	r.requestIDs = append(r.requestIDs, reqID)
	env := socket.Envelope{Type: socket.MsgTokenRotate, CommandID: monitor.NewRequestID(), RequestID: reqID,
		Payload: map[string]any{"token": r.token, "request_id": reqID}}
	f := logger.F{"vm_id": r.vmID, "worker_id": r.workerID, "attempt": r.attempts, "request_id": reqID}
	if err := t.Send(r.workerID, env); err != nil {
		r.lastError = "send failed: " + err.Error()
		f["error"] = err.Error()
		logger.WarnCtx(ctx, "vm", "could not send token_rotate", f)
		return
	}
	logger.InfoCtx(ctx, "vm", "token_rotate sent", f)
}

// OnReply handles token_rotated {request_id, ok, error?}.
func (t *TokenRotator) OnReply(ctx context.Context, workerID int, requestID string, ok bool, errMsg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.pending[workerID]
	if r == nil || !slices.Contains(r.requestIDs, requestID) {
		return
	}
	if ok {
		// The runner is redialing with the new token: the seed is revoked
		// only when that connection authenticates.
		r.acked = true
		return
	}
	r.lastError = "runner refused: " + errMsg
	logger.WarnCtx(ctx, "vm", "runner refused token_rotate", logger.F{"vm_id": r.vmID, "worker_id": workerID, "attempt": r.attempts, "error": errMsg})
	t.next(ctx, r)
}

// OnAuthenticated is called on every worker registration with the token the
// connection authenticated with: the new token completes the rotation.
func (t *TokenRotator) OnAuthenticated(ctx context.Context, workerID, tokenID int) {
	if tokenID == 0 {
		return
	}
	t.mu.Lock()
	r := t.pending[workerID]
	if r != nil && r.newTokenID == tokenID {
		delete(t.pending, workerID)
		t.mu.Unlock()
		t.complete(ctx, r.vmID, workerID, &r.seedTokenID, r.attempts)
		return
	}
	t.mu.Unlock()
	if r != nil {
		return // still on the seed token (the old connection's registration)
	}
	vmID, seed, err := t.Store.RotatingVM(workerID, tokenID)
	if err != nil {
		if !errors.Is(err, query.ErrNotFound) {
			logger.WarnCtx(ctx, "vm", "token rotation lookup failed", logger.F{"worker_id": workerID, "error": err})
		}
		return
	}
	t.complete(ctx, vmID, workerID, seed, 0)
}

func (t *TokenRotator) complete(ctx context.Context, vmID, workerID int, seed *int, attempts int) {
	if seed != nil {
		if err := t.Store.RevokeWorkerToken(*seed); err != nil {
			// Left pending: the next authenticated registration tries again.
			logger.WarnCtx(ctx, "vm", "could not revoke the seed token", logger.F{"vm_id": vmID, "worker_id": workerID, "error": err})
			return
		}
	}
	now := t.now()
	if err := t.Store.SetVMTokenRotation(vmID, TOKEN_ROTATION_ROTATED, &now, nil); err != nil {
		logger.WarnCtx(ctx, "vm", "could not record token rotation state", logger.F{"vm_id": vmID, "error": err})
	}
	f := logger.F{"vm_id": vmID, "worker_id": workerID}
	if attempts > 0 {
		f["attempts"] = attempts
	}
	t.emit(ctx, logger.LevelInfo, "vm.token_rotated", "vm seed token rotated and revoked", f)
}

// Tick retries or fails attempts past their deadline.
func (t *TokenRotator) Tick(ctx context.Context) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.pending {
		if now.After(r.deadline) {
			if r.lastError == "" {
				if r.acked {
					r.lastError = "the runner accepted the token but did not reconnect with it"
				} else {
					r.lastError = "no token_rotated reply or reconnect"
				}
			}
			t.next(ctx, r)
		}
	}
}

// next retries once, then fails; the caller holds t.mu.
func (t *TokenRotator) next(ctx context.Context, r *rotation) {
	if r.attempts < tokenRotateAttempts {
		t.send(ctx, r)
		return
	}
	delete(t.pending, r.workerID)
	t.fail(ctx, r.vmID, r.workerID, logger.F{"vm_id": r.vmID, "worker_id": r.workerID, "attempts": r.attempts, "acked": r.acked}, r.lastError)
}

func (t *TokenRotator) fail(ctx context.Context, vmID, workerID int, f logger.F, reason string) {
	if err := t.Store.SetVMTokenRotation(vmID, TOKEN_ROTATION_FAILED, nil, nil); err != nil {
		logger.WarnCtx(ctx, "vm", "could not record token rotation state", logger.F{"vm_id": vmID, "error": err})
	}
	f["priority"] = "P3"
	f["reason"] = reason
	t.emit(ctx, logger.LevelWarn, "vm.token_rotate_failed", "vm seed token rotation failed; the seed token stays valid", f)
}

// Forget drops a worker's in-flight rotation (a new seed was minted).
func (t *TokenRotator) Forget(workerID int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pending, workerID)
}

// Run ticks the rotator every few seconds.
func (t *TokenRotator) Run(ctx context.Context) {
	go func() {
		defer logger.Recover("vm", nil)
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				t.Tick(ctx)
			}
		}
	}()
}

// liveRotationStore is RotationStore on the database.
type liveRotationStore struct{}

func (liveRotationStore) MintWorkerToken(workerID int, name string) (int, string, error) {
	plaintext, hash, err := tools.GenerateToken()
	if err != nil {
		return 0, "", err
	}
	wt, err := query.CreateWorkerToken(db.DB, query.CreateWorkerTokenRequest{WorkerID: workerID, Name: name, TokenHash: hash})
	if err != nil {
		return 0, "", err
	}
	return wt.ID, plaintext, nil
}

func (liveRotationStore) RevokeWorkerToken(tokenID int) error {
	return query.DeleteWorkerToken(db.DB, tokenID)
}

func (liveRotationStore) SetVMTokenRotation(vmID int, state string, rotatedAt *time.Time, tokenID *int) error {
	return query.UpdateVM(db.DB, vmID, query.VMUpdate{TokenRotation: &state, TokenRotatedAt: rotatedAt, RotatedTokenID: tokenID})
}

func (liveRotationStore) RotatingVM(workerID, tokenID int) (int, *int, error) {
	vm, err := query.GetVMRotatingToToken(db.DB, workerID, tokenID)
	if err != nil {
		return 0, nil, err
	}
	return vm.ID, vm.WorkerTokenID, nil
}

// NewTokenRotator is the live rotator over a worker hub.
func NewTokenRotator(hub *socket.WorkerHub) *TokenRotator {
	return &TokenRotator{Send: hub.SendJSONToWorker, Store: liveRotationStore{}}
}
