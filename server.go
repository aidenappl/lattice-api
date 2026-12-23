package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aidenappl/lattice-api/env"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/telemetry"
	"github.com/gorilla/mux"
	"github.com/rs/cors"
)

// startServer configures CORS, creates the HTTP server, and blocks until
// a SIGINT/SIGTERM triggers graceful shutdown.
func startServer(r *mux.Router, closeSockets func()) {
	// Only trust the localhost dev origin outside production — in production it
	// would let a page on the developer's machine make credentialed cross-origin
	// requests against the live API. Production origins come from ALLOWED_ORIGINS.
	var allowedOrigins []string
	if env.Environment != "production" {
		allowedOrigins = append(allowedOrigins, "http://localhost:3000")
	}
	if env.AllowedOrigins != "" {
		allowedOrigins = append(allowedOrigins, strings.Split(env.AllowedOrigins, ",")...)
	}

	socket.AllowedOrigins = allowedOrigins

	corsMiddleware := cors.New(cors.Options{
		AllowedOrigins:   allowedOrigins,
		AllowCredentials: true,
		AllowedHeaders: []string{
			"X-Requested-With",
			"Content-Type",
			"Origin",
			"Authorization",
			"Accept",
			"Cookie",
			"X-CSRF-Token",
			"X-Request-ID",
			"X-Trace-ID",
			"traceparent",
		},
		AllowedMethods: corsAllowedMethods,
		// Readable by lattice-web, which puts it on its own Monitor events so a
		// browser failure and the API request behind it share one id.
		ExposedHeaders: []string{"X-Request-ID", "X-Trace-ID"},
		// Let browsers cache the preflight. Every lattice-web request is
		// cross-origin with credentials and custom headers, so without this
		// each one paid an extra OPTIONS round trip (400–1300 ms observed).
		MaxAge: 600,
	})

	server := &http.Server{
		Addr:         ":" + env.Port,
		Handler:      corsMiddleware.Handler(r),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		if env.TLSCert != "" && env.TLSKey != "" {
			logger.InfoCtx(context.Background(), "server", "listening", logger.F{"port": env.Port, "tls": true})
			if err := server.ListenAndServeTLS(env.TLSCert, env.TLSKey); err != nil && err != http.ErrServerClosed {
				telemetry.Fatal("service.listen_failed", "server error: ", err)
			}
		} else {
			logger.InfoCtx(context.Background(), "server", "listening", logger.F{"port": env.Port, "tls": false})
			if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				telemetry.Fatal("service.listen_failed", "server error: ", err)
			}
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit

	logger.InfoCtx(context.Background(), "server", "shutting down...", logger.F{"signal": sig.String()})
	// 7s rather than 10: Docker's default stop timeout is 10s, and the telemetry
	// flush below needs what is left of it. WebSockets are hijacked and are not
	// waited on either way.
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	// Hijacked WebSockets are invisible to server.Shutdown. Close them with a
	// 1001 first, so runners and browsers reconnect cleanly instead of seeing a
	// reset when the process exits.
	if closeSockets != nil {
		closeSockets()
	}
	if err := server.Shutdown(ctx); err != nil {
		logger.ErrorCtx(context.Background(), "server", "graceful shutdown incomplete", logger.F{"error": err})
	}
	// Write queued container log lines before the process exits.
	containerLogs.Close(ctx)
	logger.InfoCtx(context.Background(), "server", "stopped")
	telemetry.Shutdown(sig.String())
}

// corsAllowedMethods must cover every method a route uses: a browser sends a
// preflight for anything but GET/HEAD/POST, and a method missing here gets no
// Access-Control-Allow-Origin, which lattice-web only sees as a "network
// error" (PATCH /admin/servers/{id} did, APL-930). TestCORSAllowsEveryRouteMethod
// checks main.go against this list.
var corsAllowedMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
