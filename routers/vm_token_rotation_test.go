package routers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

const seedToken = 41

type rotStoreCall struct {
	state     string
	rotatedAt *time.Time
	tokenID   *int
}

// fakeRotationStore: tokens by id (active or not) and the VM states written.
type fakeRotationStore struct {
	nextID   int
	minted   map[int]string
	revoked  []int
	states   []rotStoreCall
	rotating map[[2]int]int // (worker, token) -> vm id
	mintErr  error
}

func newFakeRotationStore() *fakeRotationStore {
	return &fakeRotationStore{nextID: 100, minted: map[int]string{}, rotating: map[[2]int]int{}}
}

func (f *fakeRotationStore) MintWorkerToken(workerID int, _ string) (int, string, error) {
	if f.mintErr != nil {
		return 0, "", f.mintErr
	}
	f.nextID++
	tok := fmt.Sprintf("%096x", f.nextID) // 96 hex characters, like tools.GenerateToken
	f.minted[f.nextID] = tok
	return f.nextID, tok, nil
}
func (f *fakeRotationStore) RevokeWorkerToken(id int) error {
	f.revoked = append(f.revoked, id)
	return nil
}
func (f *fakeRotationStore) SetVMTokenRotation(vmID int, state string, at *time.Time, tokenID *int) error {
	f.states = append(f.states, rotStoreCall{state, at, tokenID})
	if tokenID != nil {
		f.rotating[[2]int{7, *tokenID}] = vmID
	}
	// Like the query: only pending or failed rotations are found.
	if state != "pending" && state != "failed" {
		for k, v := range f.rotating {
			if v == vmID {
				delete(f.rotating, k)
			}
		}
	}
	return nil
}
func (f *fakeRotationStore) RotatingVM(workerID, tokenID int) (int, *int, error) {
	if vm, ok := f.rotating[[2]int{workerID, tokenID}]; ok {
		s := seedToken
		return vm, &s, nil
	}
	return 0, nil, query.ErrNotFound
}
func (f *fakeRotationStore) lastState() string {
	if len(f.states) == 0 {
		return ""
	}
	return f.states[len(f.states)-1].state
}

type rotEvent struct {
	name   string
	fields logger.F
}

// rotHarness: a fake socket (sent envelopes per worker), clock and store.
type rotHarness struct {
	r      *TokenRotator
	store  *fakeRotationStore
	sent   []socket.Envelope
	events []rotEvent
	clock  time.Time
	down   bool
}

func newRotHarness() *rotHarness {
	h := &rotHarness{store: newFakeRotationStore(), clock: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	h.r = &TokenRotator{
		Store: h.store,
		Now:   func() time.Time { return h.clock },
		Send: func(workerID int, v any) error {
			if h.down {
				return errors.New("worker not connected")
			}
			h.sent = append(h.sent, v.(socket.Envelope))
			return nil
		},
		Emit: func(_ context.Context, _ logger.Level, event, _ string, f logger.F) {
			h.events = append(h.events, rotEvent{event, f})
		},
	}
	return h
}

func (h *rotHarness) advance(d time.Duration) {
	h.clock = h.clock.Add(d)
	h.r.Tick(context.Background())
}

func (h *rotHarness) eventNames() []string {
	var out []string
	for _, e := range h.events {
		out = append(out, e.name)
	}
	return out
}

// noTokenLeaks: neither the seed's id nor any minted token appears in an
// event (tokens are never logged).
func (h *rotHarness) noTokenLeaks(t *testing.T) {
	t.Helper()
	b, _ := json.Marshal(h.events) // plain values
	for _, tok := range h.store.minted {
		if strings.Contains(string(b), tok) {
			t.Error("an event carries the token")
		}
	}
}

func joinedVM() *structs.VM {
	s := seedToken
	return &structs.VM{ID: 3, ServerID: 1, WorkerTokenID: &s}
}

var ctxBG = context.Background()

func TestTokenRotationHappyPath(t *testing.T) {
	h := newRotHarness()
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	if len(h.sent) != 1 || h.sent[0].Type != "token_rotate" || h.sent[0].RequestID == "" {
		t.Fatalf("sent %+v", h.sent)
	}
	newID := 101
	if h.sent[0].Payload["token"] != h.store.minted[newID] || len(h.store.minted[newID]) != 96 {
		t.Errorf("payload token is the minted one")
	}
	if h.store.lastState() != "pending" || *h.store.states[0].tokenID != newID {
		t.Errorf("state %+v", h.store.states)
	}
	h.r.OnReply(ctxBG, 7, h.sent[0].RequestID, true, "")
	// The old connection's registration (seed token) changes nothing.
	h.r.OnAuthenticated(ctxBG, 7, seedToken)
	if len(h.store.revoked) != 0 {
		t.Fatal("the seed is revoked only after a reconnect on the new token")
	}
	h.clock = h.clock.Add(30 * time.Second)
	h.r.OnAuthenticated(ctxBG, 7, newID)
	if !slices.Equal(h.store.revoked, []int{seedToken}) {
		t.Errorf("revoked %v, want the seed", h.store.revoked)
	}
	last := h.store.states[len(h.store.states)-1]
	if last.state != "rotated" || last.rotatedAt == nil || !last.rotatedAt.Equal(h.clock) {
		t.Errorf("state %+v", last)
	}
	if !slices.Equal(h.eventNames(), []string{"vm.token_rotated"}) {
		t.Errorf("events %v", h.eventNames())
	}
	// Done: later ticks and registrations do nothing more.
	h.advance(10 * time.Minute)
	h.r.OnAuthenticated(ctxBG, 7, newID)
	if len(h.sent) != 1 || len(h.store.revoked) != 1 || len(h.events) != 1 {
		t.Errorf("after completion: sent %d revoked %v events %v", len(h.sent), h.store.revoked, h.eventNames())
	}
	h.noTokenLeaks(t)
}

func TestTokenRotationRevokesOnlyAfterReconnect(t *testing.T) {
	h := newRotHarness()
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	h.r.OnReply(ctxBG, 7, h.sent[0].RequestID, true, "")
	h.advance(90 * time.Second)
	h.r.OnAuthenticated(ctxBG, 8, 101) // another worker: ignored
	if len(h.store.revoked) != 0 || h.store.lastState() != "pending" {
		t.Fatalf("an ok reply alone revokes nothing: %v %s", h.store.revoked, h.store.lastState())
	}
	h.r.OnAuthenticated(ctxBG, 7, 101)
	if !slices.Equal(h.store.revoked, []int{seedToken}) || h.store.lastState() != "rotated" {
		t.Errorf("revoked %v state %s", h.store.revoked, h.store.lastState())
	}
}

func TestTokenRotationUnsupportedRunner(t *testing.T) {
	for _, caps := range [][]string{nil, {}, {"something_else"}} {
		h := newRotHarness()
		vm := joinedVM()
		h.r.Start(ctxBG, vm, 7, caps)
		if len(h.sent) != 0 || len(h.store.minted) != 0 || h.store.lastState() != "unsupported" {
			t.Errorf("%v: sent %d minted %d state %s", caps, len(h.sent), len(h.store.minted), h.store.lastState())
		}
		if !slices.Equal(h.eventNames(), []string{"vm.token_rotate_unsupported"}) {
			t.Errorf("%v: events %v", caps, h.eventNames())
		}
		// Warned once: a VM already recorded unsupported is not warned again.
		u := "unsupported"
		vm.TokenRotation = &u
		h.r.Start(ctxBG, vm, 7, caps)
		if len(h.events) != 1 || len(h.store.states) != 1 {
			t.Errorf("%v: warned again: %v", caps, h.eventNames())
		}
	}
	if caps := ParseCapabilities(map[string]any{"name": "vm"}); len(caps) != 0 {
		t.Errorf("a missing capabilities field is []: %v", caps)
	}
	if caps := ParseCapabilities(map[string]any{"capabilities": []any{"token_rotate", 3}}); !slices.Equal(caps, []string{"token_rotate"}) {
		t.Errorf("parse: %v", caps)
	}
}

func TestTokenRotationTimeoutRetryThenWarn(t *testing.T) {
	h := newRotHarness()
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	h.advance(119 * time.Second)
	if len(h.sent) != 1 {
		t.Fatalf("no retry before 2 min: %d sends", len(h.sent))
	}
	h.advance(2 * time.Second)
	if len(h.sent) != 2 || h.sent[1].RequestID == h.sent[0].RequestID || h.sent[1].Payload["token"] != h.sent[0].Payload["token"] {
		t.Fatalf("one retry with the same token and a new request id: %+v", h.sent)
	}
	if len(h.store.minted) != 1 {
		t.Errorf("the retry mints nothing: %d", len(h.store.minted))
	}
	h.advance(2*time.Minute + time.Second)
	if len(h.sent) != 2 {
		t.Errorf("only one retry: %d sends", len(h.sent))
	}
	if h.store.lastState() != "failed" || len(h.store.revoked) != 0 {
		t.Errorf("state %s revoked %v: the seed stays valid", h.store.lastState(), h.store.revoked)
	}
	if len(h.events) != 1 || h.events[0].name != "vm.token_rotate_failed" || h.events[0].fields["priority"] != "P3" ||
		h.events[0].fields["attempts"] != 2 {
		t.Errorf("events %+v", h.events)
	}
	h.advance(10 * time.Minute)
	if len(h.sent) != 2 || len(h.events) != 1 {
		t.Error("nothing after the failure")
	}
	// A late reconnect on the new token still completes it (found by the
	// store, as after an API restart).
	h.r.OnAuthenticated(ctxBG, 7, 101)
	if !slices.Equal(h.store.revoked, []int{seedToken}) || h.store.lastState() != "rotated" {
		t.Errorf("late reconnect: revoked %v state %s", h.store.revoked, h.store.lastState())
	}
	h.noTokenLeaks(t)
}

func TestTokenRotationRefusedReplyRetriesAtOnce(t *testing.T) {
	h := newRotHarness()
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	h.r.OnReply(ctxBG, 7, "someone-else", false, "x") // unknown request id: ignored
	if len(h.sent) != 1 {
		t.Fatal("a reply to another request is ignored")
	}
	h.r.OnReply(ctxBG, 7, h.sent[0].RequestID, false, "env file not writable")
	if len(h.sent) != 2 {
		t.Fatalf("a refusal retries at once: %d", len(h.sent))
	}
	h.r.OnReply(ctxBG, 7, h.sent[1].RequestID, false, "env file not writable")
	if h.store.lastState() != "failed" || len(h.store.revoked) != 0 || len(h.events) != 1 ||
		!strings.Contains(h.events[0].fields["reason"].(string), "env file not writable") {
		t.Errorf("state %s events %+v", h.store.lastState(), h.events)
	}
}

func TestTokenRotationSendFailureCountsAsAnAttempt(t *testing.T) {
	h := newRotHarness()
	h.down = true
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	h.advance(TokenRotateTimeout + time.Second)
	h.advance(TokenRotateTimeout + time.Second)
	if h.store.lastState() != "failed" || len(h.events) != 1 || !strings.Contains(h.events[0].fields["reason"].(string), "send failed") {
		t.Errorf("state %s events %+v", h.store.lastState(), h.events)
	}
}

func TestTokenRotationWithoutSeedOrMintFails(t *testing.T) {
	h := newRotHarness()
	vm := joinedVM()
	vm.WorkerTokenID = nil
	h.r.Start(ctxBG, vm, 7, []string{"token_rotate"})
	h.store.mintErr = errors.New("db down")
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	if len(h.sent) != 0 || !slices.Equal(h.eventNames(), []string{"vm.token_rotate_failed", "vm.token_rotate_failed"}) {
		t.Errorf("sent %d events %v", len(h.sent), h.eventNames())
	}
}

func TestTokenRotationForget(t *testing.T) {
	h := newRotHarness()
	h.r.Start(ctxBG, joinedVM(), 7, []string{"token_rotate"})
	h.r.Forget(7)
	h.advance(10 * time.Minute)
	if len(h.sent) != 1 || len(h.events) != 0 {
		t.Errorf("a forgotten rotation neither retries nor fails: %d %v", len(h.sent), h.eventNames())
	}
}
