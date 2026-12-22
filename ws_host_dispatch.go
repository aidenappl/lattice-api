package main

import (
	"context"
	"errors"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/routers"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// configureHostHandler wires lattice-host connection events (APL-923):
// status, Monitor events, admin broadcasts and message ingest.
func configureHostHandler(hh *socket.HostHandler, adminHub *socket.AdminHub, sh *routers.ServerHandler) {
	hh.OnConnect = func(s *socket.HostSession) {
		ctx := context.Background()
		fields := logger.F{"server_id": s.ServerID, "remote_ip": s.RemoteIP}
		if srv, err := query.GetServerByID(db.DB, s.ServerID); err == nil {
			fields["server_name"] = srv.Name
			fields["hostname"] = srv.Hostname
		}
		if err := query.SetServerStatus(db.DB, s.ServerID, structs.SERVER_STATUS_ONLINE); err != nil {
			logger.WarnCtx(ctx, "server", "failed to mark server online", logger.F{"server_id": s.ServerID, "error": err})
		}
		logger.EventCtx(ctx, logger.LevelInfo, "server.connected", "server", "server connected", fields)
		adminHub.BroadcastJSON(map[string]any{"type": "server_connected", "server_id": s.ServerID})
	}

	hh.OnDisconnect = func(s *socket.HostSession, cause error) {
		ctx := context.Background()
		// A newer connection from the same host replaced this one: the server
		// is still online.
		if s.Replaced.Load() {
			return
		}
		if err := query.SetServerStatus(db.DB, s.ServerID, structs.SERVER_STATUS_OFFLINE); err != nil {
			logger.WarnCtx(ctx, "server", "failed to mark server offline", logger.F{"server_id": s.ServerID, "error": err})
		}
		sh.Live.Delete(s.ServerID)
		fields := logger.F{"server_id": s.ServerID, "connected_for_s": int(s.LastSeenAt().Sub(s.ConnectedAt).Seconds())}
		if cause != nil {
			fields["cause"] = cause.Error()
		}
		logger.EventCtx(ctx, logger.LevelWarn, "server.disconnected", "server", "server disconnected", fields)
		adminHub.BroadcastJSON(map[string]any{"type": "server_disconnected", "server_id": s.ServerID})
	}

	hh.OnMessage = func(s *socket.HostSession, msg socket.IncomingMessage) {
		ctx := msg.Context(context.Background())
		if err := sh.HandleHostMessage(ctx, s.ServerID, msg); err != nil {
			level := logger.LevelError
			if errors.Is(err, query.ErrNotFound) {
				level = logger.LevelWarn
			}
			logger.EventCtx(ctx, level, "server.ingest_failed", "server", "host message ingest failed",
				logger.F{"server_id": s.ServerID, "type": msg.Type, "error": err})
		}
	}
}
