package socket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/gorilla/websocket"
)

// AllowedOrigins holds the configured allowed origins for WebSocket connections.
// Must be set before handlers are used.
var AllowedOrigins []string

// CheckAllowedOrigin validates that the request's Origin header matches one of the allowed origins.
// If no origins are configured, all origins are rejected. If the request has no Origin header,
// it is allowed (same-origin or non-browser clients).
func CheckAllowedOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// No origin header means same-origin or non-browser client — allow.
		return true
	}

	originURL, err := url.Parse(origin)
	if err != nil {
		return false
	}

	for _, allowed := range AllowedOrigins {
		allowedURL, err := url.Parse(allowed)
		if err != nil {
			continue
		}
		if originURL.Scheme == allowedURL.Scheme && originURL.Host == allowedURL.Host {
			return true
		}
	}
	return false
}

const (
	writeWait = 10 * time.Second
	// pingPeriod must stay well under the edge proxy's proxy_read_timeout (NPM's
	// nginx default, 60s, on lattice-api.appleby.cloud): an idle upgraded
	// connection with no frame inside it is cut by the proxy. It was 72s.
	pingPeriod = 25 * time.Second
	// pongWait tolerates one lost pong before the read deadline expires.
	pongWait       = 60 * time.Second
	maxMessageSize = 64 * 1024
	sendBufferSize = 128
)

// WorkerHandler handles WebSocket connections from workers.
type WorkerHandler struct {
	Hub          *WorkerHub
	Upgrader     websocket.Upgrader
	OnConnect    func(session *WorkerSession)
	OnDisconnect func(session *WorkerSession, err error)
	OnMessage    func(session *WorkerSession, msg IncomingMessage)

	// AuthFunc validates the worker token and returns the worker ID.
	// If nil, all connections are rejected.
	AuthFunc func(r *http.Request) (int, bool)
	// AuthTokenFunc, when set, is used instead of AuthFunc and also returns
	// the worker token's id (WorkerSession.TokenID).
	AuthTokenFunc func(r *http.Request) (workerID, tokenID int, ok bool)

	// ClientIP resolves the address a connection came from, for
	// WorkerSession.RemoteIP. If nil, it is the TCP peer's host.
	ClientIP func(r *http.Request) string
}

// peerIP is the host part of the request's TCP peer address.
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func NewWorkerHandler(hub *WorkerHub) *WorkerHandler {
	if hub == nil {
		hub = NewWorkerHub()
	}

	return &WorkerHandler{
		Hub: hub,
		Upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     CheckAllowedOrigin,
		},
	}
}

func (h *WorkerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.AuthFunc == nil && h.AuthTokenFunc == nil {
		responder.SendError(w, http.StatusInternalServerError, "auth not configured", errors.New("worker websocket AuthFunc is not set"))
		return
	}

	var workerID, tokenID int
	var ok bool
	if h.AuthTokenFunc != nil {
		workerID, tokenID, ok = h.AuthTokenFunc(r)
	} else {
		workerID, ok = h.AuthFunc(r)
	}
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := h.Upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.ErrorCtx(r.Context(), "socket", "upgrade failed", logger.F{"worker_id": workerID, "error": err})
		return
	}

	conn.SetReadLimit(maxMessageSize)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))

	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())

	remoteIP := peerIP(r)
	if h.ClientIP != nil {
		remoteIP = h.ClientIP(r)
	}

	session := &WorkerSession{
		WorkerID:    workerID,
		TokenID:     tokenID,
		Conn:        conn,
		LastSeenAt:  time.Now().UTC(),
		ConnectedAt: time.Now().UTC(),
		Send:        make(chan []byte, sendBufferSize),
		RemoteIP:    remoteIP,
		cancel:      cancel,
		done:        make(chan struct{}),
	}

	if err := h.Hub.Register(session); err != nil {
		logger.WarnCtx(r.Context(), "socket", "worker connection rejected", logger.F{"worker_id": workerID, "error": err})
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "max connections reached"),
			time.Now().Add(writeWait),
		)
		conn.Close()
		cancel()
		return
	}

	h.notifyConnect(session)

	// Send connected acknowledgment
	hello := Envelope{
		Type:     MsgConnected,
		WorkerID: fmt.Sprintf("%d", workerID),
		Payload: map[string]any{
			"server_time": time.Now().UTC().Format(time.RFC3339),
		},
	}
	if err := h.Hub.SendJSONToWorker(workerID, hello); err != nil {
		logger.WarnCtx(r.Context(), "socket", "failed to queue connected message", logger.F{"worker_id": workerID, "error": err})
	}

	go h.writePump(ctx, session)
	go h.readPump(ctx, session)

	go func() {
		<-ctx.Done()
		session.DisconnectOnce.Do(func() { h.notifyDisconnect(session) })
		h.Hub.removeIfMatch(session)
	}()
}

// The callbacks run on this package's goroutines, where nothing else can
// recover them: a panic in one would take the process — and every worker
// connection — down with it. Each is contained to the call that panicked.

func (h *WorkerHandler) notifyConnect(session *WorkerSession) {
	if h.OnConnect == nil {
		return
	}
	defer logger.Recover("socket.worker.on_connect", logger.F{"worker_id": session.WorkerID})
	h.OnConnect(session)
}

func (h *WorkerHandler) notifyDisconnect(session *WorkerSession) {
	if h.OnDisconnect == nil {
		return
	}
	defer logger.Recover("socket.worker.on_disconnect", logger.F{"worker_id": session.WorkerID})
	h.OnDisconnect(session, session.closeCause())
}

func (h *WorkerHandler) dispatch(session *WorkerSession, msg IncomingMessage) {
	defer logger.Recover("socket.worker.on_message", logger.F{"worker_id": session.WorkerID, "message_type": msg.Type})
	h.OnMessage(session, msg)
}

func (h *WorkerHandler) writePump(ctx context.Context, session *WorkerSession) {
	defer logger.Recover("socket.worker.write_pump", logger.F{"worker_id": session.WorkerID})
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	defer session.Close()

	for {
		select {
		case <-ctx.Done():
			_ = session.Conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "closing"),
				time.Now().Add(writeWait),
			)
			return

		case msg, ok := <-session.Send:
			_ = session.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = session.Conn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, "send channel closed"),
					time.Now().Add(writeWait),
				)
				return
			}

			if err := session.Conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				session.setCloseCause(fmt.Errorf("write: %w", err))
				// A write fails whenever the worker goes away mid-send — the
				// disconnect itself is logged by OnDisconnect. A write to a
				// connection already closed is part of a normal teardown.
				writeFields := logger.F{"worker_id": session.WorkerID, "error": err}
				if errors.Is(err, net.ErrClosed) || errors.Is(err, websocket.ErrCloseSent) {
					logger.InfoCtx(ctx, "socket", "write failed", writeFields)
				} else {
					logger.WarnCtx(ctx, "socket", "write failed", writeFields)
				}
				return
			}

		case <-ticker.C:
			_ = session.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := session.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				session.setCloseCause(fmt.Errorf("ping: %w", err))
				logger.WarnCtx(ctx, "socket", "ping failed", logger.F{"worker_id": session.WorkerID, "error": err})
				return
			}
		}
	}
}

func (h *WorkerHandler) readPump(ctx context.Context, session *WorkerSession) {
	defer logger.Recover("socket.worker.read_pump", logger.F{"worker_id": session.WorkerID})
	defer session.Close()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		messageType, payload, err := session.Conn.ReadMessage()
		if err != nil {
			session.setCloseCause(fmt.Errorf("read: %w", err))
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				logger.WarnCtx(ctx, "socket", "read error", logger.F{"worker_id": session.WorkerID, "error": err})
			}
			return
		}

		if messageType != websocket.TextMessage && messageType != websocket.BinaryMessage {
			continue
		}

		session.LastSeenAt = time.Now().UTC()
		_ = session.Conn.SetReadDeadline(time.Now().Add(pongWait))

		var msg IncomingMessage
		msg.Raw = json.RawMessage(payload)
		if err := json.Unmarshal(payload, &msg); err != nil {
			logger.WarnCtx(ctx, "socket", "invalid JSON from worker", logger.F{"worker_id": session.WorkerID, "error": err})
			continue
		}

		if h.OnMessage != nil {
			h.dispatch(session, msg)
		}
	}
}
