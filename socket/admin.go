package socket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/websocket"
)

// AdminSession represents a connected admin frontend client.
type AdminSession struct {
	ID          string
	Conn        *websocket.Conn
	Send        chan []byte
	ConnectedAt time.Time

	// Role is the RBAC role of the authenticated user for this session
	// ("admin", "editor", "viewer"). Used to gate privileged relays (exec).
	Role string

	// APIToken is set when a long-lived API token (not a person's session)
	// authenticated the socket, and Scopes holds that token's scopes ("" for
	// a nil-scope, unrestricted token). Captured at connect, like Role: the
	// exec relay needs containers:exec on a scoped token (APL-1232).
	APIToken bool
	Scopes   string

	cancel context.CancelFunc
	once   sync.Once
	// done is closed exactly once in Close(). Senders select on it so they
	// never block on (or send to) a session that is shutting down. Send is
	// never closed — closing it would panic any concurrent broadcaster.
	done chan struct{}

	// Topic-based filtering: if non-empty, only messages matching a
	// subscribed topic are delivered. Empty means "receive everything".
	mu            sync.Mutex
	subscriptions map[string]bool
}

// Subscribe registers interest in a topic (e.g. "worker:3", "stack:5").
func (s *AdminSession) Subscribe(topics []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subscriptions == nil {
		s.subscriptions = make(map[string]bool)
	}
	for _, t := range topics {
		s.subscriptions[t] = true
	}
}

// Unsubscribe removes interest in topics. Pass nil to clear all.
func (s *AdminSession) Unsubscribe(topics []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if topics == nil {
		s.subscriptions = nil
		return
	}
	for _, t := range topics {
		delete(s.subscriptions, t)
	}
}

// matchesTopic returns true if the session should receive a message with the
// given topics. Returns true if session has no subscriptions (receive-all).
func (s *AdminSession) matchesTopic(topics []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.subscriptions) == 0 {
		return true
	}
	for _, t := range topics {
		if s.subscriptions[t] {
			return true
		}
	}
	return false
}

// SendJSON queues v for this session only, without blocking; it reports
// whether it was queued (false when the session is closing or its queue is
// full).
func (s *AdminSession) SendJSON(v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	select {
	case <-s.done: // closing: never queue, even with room
		return false
	default:
	}
	select {
	case s.Send <- b:
		return true
	case <-s.done:
		return false
	default:
		return false
	}
}

func (s *AdminSession) Close() {
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.done != nil {
			close(s.done)
		}
		_ = s.Conn.Close()
	})
}

const MaxAdminSessions = 50

// AdminHub broadcasts events to connected admin frontend clients.
type AdminHub struct {
	mu       sync.RWMutex
	sessions map[string]*AdminSession
	counter  int
}

func NewAdminHub() *AdminHub {
	return &AdminHub{
		sessions: make(map[string]*AdminSession),
	}
}

func (h *AdminHub) Register(session *AdminSession) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) >= MaxAdminSessions {
		logger.WarnCtx(context.Background(), "socket", "admin connection rejected, max sessions reached", logger.F{"max": MaxAdminSessions})
		return fmt.Errorf("maximum admin connections reached (%d)", MaxAdminSessions)
	}
	h.sessions[session.ID] = session
	return nil
}

func (h *AdminHub) Unregister(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[id]; ok {
		delete(h.sessions, id)
		s.Close()
	}
}

func (h *AdminHub) removeIfMatch(session *AdminSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[session.ID]; ok && s == session {
		delete(h.sessions, session.ID)
	}
}

// Broadcast sends a message to all connected admin clients.
func (h *AdminHub) Broadcast(payload []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, session := range h.sessions {
		select {
		case session.Send <- payload:
		case <-session.done:
			// session is shutting down — skip it
		default:
			logger.WarnCtx(context.Background(), "socket", "admin broadcast queue full", logger.F{"session_id": session.ID, "message_type": messageType(payload)})
		}
	}
}

// BroadcastJSON marshals v and broadcasts to all admin clients.
func (h *AdminHub) BroadcastJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		logger.ErrorCtx(context.Background(), "socket", "failed to marshal admin broadcast", logger.F{"error": err})
		return
	}
	h.Broadcast(b)
}

// BroadcastJSONWhere marshals v and sends it to every session keep accepts
// (exec output goes only to sessions that may run a shell, APL-1232).
func (h *AdminHub) BroadcastJSONWhere(v any, keep func(*AdminSession) bool) {
	b, err := json.Marshal(v)
	if err != nil {
		logger.ErrorCtx(context.Background(), "socket", "failed to marshal admin broadcast", logger.F{"error": err})
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, session := range h.sessions {
		if !keep(session) {
			continue
		}
		select {
		case session.Send <- b:
		case <-session.done:
		default:
			logger.WarnCtx(context.Background(), "socket", "admin broadcast queue full", logger.F{"session_id": session.ID, "message_type": messageType(b)})
		}
	}
}

// BroadcastFiltered sends a message only to sessions subscribed to at least
// one of the given topics. Sessions with no subscriptions receive everything.
func (h *AdminHub) BroadcastFiltered(payload []byte, topics []string) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, session := range h.sessions {
		if !session.matchesTopic(topics) {
			continue
		}
		select {
		case session.Send <- payload:
		case <-session.done:
			// session is shutting down — skip it
		default:
			logger.WarnCtx(context.Background(), "socket", "admin broadcast queue full", logger.F{"session_id": session.ID, "message_type": messageType(payload)})
		}
	}
}

// BroadcastFilteredJSON marshals v and sends to sessions matching the topics.
func (h *AdminHub) BroadcastFilteredJSON(v any, topics []string) {
	b, err := json.Marshal(v)
	if err != nil {
		logger.ErrorCtx(context.Background(), "socket", "failed to marshal admin broadcast", logger.F{"error": err})
		return
	}
	h.BroadcastFiltered(b, topics)
}

// AdminHandler handles WebSocket connections from admin frontend clients.
type AdminHandler struct {
	Hub       *AdminHub
	Upgrader  websocket.Upgrader
	OnMessage func(session *AdminSession, msg IncomingMessage)

	// AuthFunc validates the request and returns the authenticated user.
	// If nil, all connections are rejected.
	AuthFunc func(r *http.Request) (*structs.User, bool)

	// TokenScopesFunc, when set, reports whether an API token authenticated
	// the request and its scopes; ServeHTTP records them on the session.
	TokenScopesFunc func(r *http.Request) (scopes string, isToken bool)
}

func NewAdminHandler(hub *AdminHub) *AdminHandler {
	if hub == nil {
		hub = NewAdminHub()
	}

	return &AdminHandler{
		Hub: hub,
		Upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     CheckAllowedOrigin,
		},
	}
}

func (h *AdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.AuthFunc == nil {
		responder.SendError(w, http.StatusInternalServerError, "auth not configured", errors.New("admin websocket AuthFunc is not set"))
		return
	}

	user, ok := h.AuthFunc(r)
	if !ok || user == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := h.Upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.ErrorCtx(r.Context(), "socket", "admin upgrade failed", logger.F{"error": err})
		return
	}

	h.Hub.mu.Lock()
	h.Hub.counter++
	id := fmt.Sprintf("admin-%d", h.Hub.counter)
	h.Hub.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())

	session := &AdminSession{
		ID:          id,
		Conn:        conn,
		Send:        make(chan []byte, sendBufferSize),
		ConnectedAt: time.Now().UTC(),
		Role:        user.Role,
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	if h.TokenScopesFunc != nil {
		session.Scopes, session.APIToken = h.TokenScopesFunc(r)
	}

	if err := h.Hub.Register(session); err != nil {
		logger.WarnCtx(r.Context(), "socket", "admin connection rejected", logger.F{"session_id": id, "error": err})
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "max connections reached"),
			time.Now().Add(writeWait),
		)
		conn.Close()
		cancel()
		return
	}

	logger.DebugCtx(r.Context(), "socket", "admin connected", logger.F{"session_id": id, "user_id": user.ID, "role": user.Role})

	go h.writePump(ctx, session)
	go h.readPump(ctx, session)

	go func() {
		<-ctx.Done()
		h.Hub.removeIfMatch(session)
		logger.DebugCtx(context.Background(), "socket", "admin disconnected", logger.F{
			"session_id":    id,
			"connected_for": time.Since(session.ConnectedAt).Round(time.Second).String(),
		})
	}()
}

// logAdminWriteErr records a failed write to an admin client. A write to a
// connection already closed is the normal end of a browser tab; anything else
// is worth a warning.
func logAdminWriteErr(ctx context.Context, session *AdminSession, op string, err error) {
	fields := logger.F{"session_id": session.ID, "op": op, "error": err}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, websocket.ErrCloseSent) {
		logger.DebugCtx(ctx, "socket", "admin write failed", fields)
		return
	}
	logger.WarnCtx(ctx, "socket", "admin write failed", fields)
}

func (h *AdminHandler) writePump(ctx context.Context, session *AdminSession) {
	defer logger.Recover("socket.admin.write_pump", logger.F{"session_id": session.ID})
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	defer session.Close()

	for {
		select {
		case <-ctx.Done():
			return

		case msg, ok := <-session.Send:
			_ = session.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				return
			}
			if err := session.Conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				logAdminWriteErr(ctx, session, "message", err)
				return
			}

		case <-ticker.C:
			_ = session.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := session.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				logAdminWriteErr(ctx, session, "ping", err)
				return
			}
		}
	}
}

func (h *AdminHandler) readPump(ctx context.Context, session *AdminSession) {
	defer logger.Recover("socket.admin.read_pump", logger.F{"session_id": session.ID})
	defer session.Close()

	session.Conn.SetReadLimit(maxMessageSize)
	_ = session.Conn.SetReadDeadline(time.Now().Add(pongWait))
	session.Conn.SetPongHandler(func(string) error {
		_ = session.Conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		_, payload, err := session.Conn.ReadMessage()
		if err != nil {
			// Closing a tab, navigating away or a sleeping laptop all end here;
			// only a close code no browser sends on its own is a warning.
			fields := logger.F{"session_id": session.ID, "error": err}
			if websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived, websocket.CloseAbnormalClosure) {
				logger.WarnCtx(ctx, "socket", "admin read error", fields)
			} else {
				logger.DebugCtx(ctx, "socket", "admin read error", fields)
			}
			return
		}

		if h.OnMessage != nil {
			var msg IncomingMessage
			msg.Raw = json.RawMessage(payload)
			if err := json.Unmarshal(payload, &msg); err != nil {
				logger.WarnCtx(ctx, "socket", "invalid JSON from admin client", logger.F{"session_id": session.ID, "error": err})
				continue
			}
			h.dispatch(session, msg)
		}
	}
}

// dispatch contains a panicking OnMessage to the one message: on the read
// pump's goroutine nothing else could recover it.
func (h *AdminHandler) dispatch(session *AdminSession, msg IncomingMessage) {
	defer logger.Recover("socket.admin.on_message", logger.F{"session_id": session.ID, "message_type": msg.Type})
	h.OnMessage(session, msg)
}

// CloseAll sends every session a close frame with code and reason, then closes
// it. Used on shutdown so peers see a clean 1001 "going away" and reconnect,
// instead of a TCP reset the proxy logs as recv() failed (104). WriteControl is
// safe to call alongside the session's write pump.
func (h *AdminHub) CloseAll(code int, reason string) {
	h.mu.Lock()
	sessions := make([]*AdminSession, 0, len(h.sessions))
	for k, s := range h.sessions {
		sessions = append(sessions, s)
		delete(h.sessions, k)
	}
	h.mu.Unlock()
	msg := websocket.FormatCloseMessage(code, reason)
	for _, s := range sessions {
		_ = s.Conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(writeWait))
		s.Close()
	}
}
