package socket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/gorilla/websocket"
)

// MaxHostSessions caps connected lattice-host agents (APL-923). Hosts are
// physical servers, so this is generous.
const MaxHostSessions = 100

// ErrHostNotConnected is returned when a command targets a host with no
// connection.
var ErrHostNotConnected = errors.New("host is not connected")

// HostSession is one connected lattice-host agent. The worker session's
// shape, keyed by server id.
type HostSession struct {
	ServerID    int
	Conn        *websocket.Conn
	ConnectedAt time.Time
	RemoteIP    string
	Send        chan []byte

	lastSeen atomic.Int64 // unix nanos

	// Replaced is set when a newer connection from the same host took this
	// session's place: its disconnect must not mark the server offline.
	Replaced atomic.Bool

	cancel         context.CancelFunc
	once           sync.Once
	done           chan struct{}
	DisconnectOnce sync.Once

	causeMu sync.Mutex
	cause   error
}

// LastSeenAt is when the host last sent a frame.
func (s *HostSession) LastSeenAt() time.Time { return time.Unix(0, s.lastSeen.Load()).UTC() }

func (s *HostSession) touch() { s.lastSeen.Store(time.Now().UnixNano()) }

func (s *HostSession) Close() {
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.done != nil {
			close(s.done)
		}
		if s.Conn != nil {
			_ = s.Conn.Close()
		}
	})
}

func (s *HostSession) setCloseCause(err error) {
	s.causeMu.Lock()
	defer s.causeMu.Unlock()
	if s.cause == nil {
		s.cause = err
	}
}

func (s *HostSession) closeCause() error {
	s.causeMu.Lock()
	defer s.causeMu.Unlock()
	return s.cause
}

// HostHub holds connected lattice-host sessions, separate from WorkerHub.
type HostHub struct {
	mu       sync.RWMutex
	sessions map[int]*HostSession
}

func NewHostHub() *HostHub { return &HostHub{sessions: make(map[int]*HostSession)} }

// Register adds session, replacing (and closing) an older one for the same
// server.
func (h *HostHub) Register(session *HostSession) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if old, ok := h.sessions[session.ServerID]; ok {
		old.Replaced.Store(true)
		old.setCloseCause(errors.New("replaced by a new connection from the same host"))
		old.Close()
	} else if len(h.sessions) >= MaxHostSessions {
		return ErrMaxConnections
	}
	h.sessions[session.ServerID] = session
	return nil
}

func (h *HostHub) removeIfMatch(session *HostSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[session.ServerID]; ok && s == session {
		delete(h.sessions, session.ServerID)
	}
}

// Disconnect closes serverID's session, if any (server deleted, token revoked).
func (h *HostHub) Disconnect(serverID int, reason string) {
	h.mu.Lock()
	s, ok := h.sessions[serverID]
	if ok {
		delete(h.sessions, serverID)
	}
	h.mu.Unlock()
	if ok {
		s.setCloseCause(errors.New(reason))
		_ = s.Conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason), time.Now().Add(writeWait))
		s.Close()
	}
}

func (h *HostHub) Get(serverID int) (*HostSession, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s, ok := h.sessions[serverID]
	return s, ok
}

func (h *HostHub) IsConnected(serverID int) bool {
	_, ok := h.Get(serverID)
	return ok
}

func (h *HostHub) Count() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.sessions)
}

// SendJSONToHost queues v for serverID.
func (h *HostHub) SendJSONToHost(serverID int, v any) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Panic("socket.send_to_host", rec, logger.F{"server_id": serverID})
			err = fmt.Errorf("%w: %d", ErrHostNotConnected, serverID)
		}
	}()
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	s, ok := h.Get(serverID)
	if !ok {
		return fmt.Errorf("%w: %d", ErrHostNotConnected, serverID)
	}
	select {
	case s.Send <- b:
		return nil
	case <-s.done:
		return fmt.Errorf("%w: %d", ErrHostNotConnected, serverID)
	default:
		return fmt.Errorf("%w: %d", ErrSendQueueFull, serverID)
	}
}

// CloseAll sends every host a close frame and closes it (shutdown).
func (h *HostHub) CloseAll(code int, reason string) {
	h.mu.Lock()
	sessions := make([]*HostSession, 0, len(h.sessions))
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

// HostHandler serves GET /ws/host. Same keepalive as /ws/worker (ping 25 s,
// pong 60 s), 1 MB read limit.
type HostHandler struct {
	Hub          *HostHub
	Upgrader     websocket.Upgrader
	AuthFunc     func(r *http.Request) (int, bool)
	ClientIP     func(r *http.Request) string
	OnConnect    func(session *HostSession)
	OnDisconnect func(session *HostSession, err error)
	OnMessage    func(session *HostSession, msg IncomingMessage)
}

func NewHostHandler(hub *HostHub) *HostHandler {
	if hub == nil {
		hub = NewHostHub()
	}
	return &HostHandler{
		Hub: hub,
		Upgrader: websocket.Upgrader{
			ReadBufferSize:  16 * 1024,
			WriteBufferSize: 4096,
			CheckOrigin:     CheckAllowedOrigin,
		},
	}
}

func (h *HostHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.AuthFunc == nil {
		responder.SendError(w, http.StatusInternalServerError, "auth not configured", errors.New("host websocket AuthFunc is not set"))
		return
	}
	serverID, ok := h.AuthFunc(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := h.Upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.ErrorCtx(r.Context(), "socket", "host upgrade failed", logger.F{"server_id": serverID, "error": err})
		return
	}
	conn.SetReadLimit(HostMaxMessageSize)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(pongWait)) })

	ctx, cancel := context.WithCancel(context.Background())
	remoteIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		remoteIP = host
	}
	if h.ClientIP != nil {
		remoteIP = h.ClientIP(r)
	}
	session := &HostSession{
		ServerID:    serverID,
		Conn:        conn,
		ConnectedAt: time.Now().UTC(),
		RemoteIP:    remoteIP,
		Send:        make(chan []byte, sendBufferSize),
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	session.touch()

	if err := h.Hub.Register(session); err != nil {
		logger.WarnCtx(r.Context(), "socket", "host connection rejected", logger.F{"server_id": serverID, "error": err})
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "max connections reached"), time.Now().Add(writeWait))
		conn.Close()
		cancel()
		return
	}

	h.call("on_connect", session, func() {
		if h.OnConnect != nil {
			h.OnConnect(session)
		}
	})
	hello := Envelope{Type: MsgConnected, Payload: map[string]any{"server_time": time.Now().UTC().Format(time.RFC3339)}}
	if err := h.Hub.SendJSONToHost(serverID, hello); err != nil {
		logger.WarnCtx(r.Context(), "socket", "host hello not queued", logger.F{"server_id": serverID, "error": err})
	}

	go h.writePump(ctx, session)
	go h.readPump(ctx, session)
	go func() {
		<-ctx.Done()
		session.DisconnectOnce.Do(func() {
			h.call("on_disconnect", session, func() {
				if h.OnDisconnect != nil {
					h.OnDisconnect(session, session.closeCause())
				}
			})
		})
		h.Hub.removeIfMatch(session)
	}()
}

// call runs a callback with its panic contained to that call.
func (h *HostHandler) call(name string, s *HostSession, fn func()) {
	defer logger.Recover("socket.host."+name, logger.F{"server_id": s.ServerID})
	fn()
}

func (h *HostHandler) writePump(ctx context.Context, s *HostSession) {
	defer logger.Recover("socket.host.write_pump", logger.F{"server_id": s.ServerID})
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	defer s.Close()
	for {
		select {
		case <-ctx.Done():
			_ = s.Conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "closing"), time.Now().Add(writeWait))
			return
		case msg := <-s.Send:
			_ = s.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := s.Conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				s.setCloseCause(fmt.Errorf("write: %w", err))
				return
			}
		case <-ticker.C:
			_ = s.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := s.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				s.setCloseCause(fmt.Errorf("ping: %w", err))
				return
			}
		}
	}
}

func (h *HostHandler) readPump(ctx context.Context, s *HostSession) {
	defer logger.Recover("socket.host.read_pump", logger.F{"server_id": s.ServerID})
	defer s.Close()
	for {
		if ctx.Err() != nil {
			return
		}
		mt, payload, err := s.Conn.ReadMessage()
		if err != nil {
			s.setCloseCause(fmt.Errorf("read: %w", err))
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				logger.WarnCtx(ctx, "socket", "host read error", logger.F{"server_id": s.ServerID, "error": err})
			}
			return
		}
		if mt != websocket.TextMessage && mt != websocket.BinaryMessage {
			continue
		}
		s.touch()
		_ = s.Conn.SetReadDeadline(time.Now().Add(pongWait))
		var msg IncomingMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			logger.WarnCtx(ctx, "socket", "invalid JSON from host", logger.F{"server_id": s.ServerID, "error": err})
			continue
		}
		msg.Raw = json.RawMessage(payload)
		if h.OnMessage != nil {
			h.call("on_message", s, func() { h.OnMessage(s, msg) })
		}
	}
}
