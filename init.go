package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/aidenappl/lattice-api/automations"
	"github.com/aidenappl/lattice-api/bootstrap"
	"github.com/aidenappl/lattice-api/crypto"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/env"
	"github.com/aidenappl/lattice-api/healthscan"
	"github.com/aidenappl/lattice-api/hostdisk"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/mailer"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/migrate"
	"github.com/aidenappl/lattice-api/partitions"
	"github.com/aidenappl/lattice-api/retention"
	"github.com/aidenappl/lattice-api/routers"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/sso"
	"github.com/aidenappl/lattice-api/telemetry"
	"github.com/aidenappl/lattice-api/unifi"
	"github.com/aidenappl/lattice-api/versions"
	"github.com/aidenappl/lattice-api/watcher"
)

// appContext holds all runtime dependencies created during initialization.
// It is passed to route registration and server startup.
type appContext struct {
	workerHub     *socket.WorkerHub
	adminHub      *socket.AdminHub
	scanner       *healthscan.Scanner
	workerHandler *socket.WorkerHandler
	adminHandler  *socket.AdminHandler
	hostHub       *socket.HostHub
	hostHandler   *socket.HostHandler
	serverHandler *routers.ServerHandler

	deployHandler          *routers.DeployHandler
	containerActionHandler *routers.ContainerActionHandler
	workerActionHandler    *routers.WorkerActionHandler
	volumeHandler          *routers.VolumeHandler
	networkHandler         *routers.NetworkHandler
	databaseHandler        *routers.DatabaseHandler
	automationHandler      *routers.AutomationHandler
}

// initApp bootstraps all services, creates WebSocket hubs and handler structs,
// and returns an appContext ready for route registration.
func initApp() *appContext {
	logger.Init(env.LogLevel, env.LogFormat)
	// Before anything that can fail: every later failure, the boot panics
	// included (see telemetry.CrashGuard), is then reported. It never blocks or
	// fails — Monitor is a Lattice stack and may well not be up yet.
	telemetry.Init(Version)
	// Watches delivery from inside the process: a stalled shipper cannot report
	// its own stall through Monitor (see telemetry.STALL_AFTER).
	go telemetry.RunWatchdog(context.Background())
	logger.InfoCtx(context.Background(), "server", "Lattice API starting", logger.F{"version": Version})

	routers.InstallScript = installRunnerScript
	routers.InstallHostScript = installHostScript
	routers.APIVersion = Version
	routers.ContainerRecordsChanged = containerNameCache.InvalidateAll

	env.ValidateSecurityDefaults()
	routers.WarnIfComposeDirReadOnly(context.Background())
	versions.Start()

	db.Init()

	// Schema migrations run before anything is served, so a deploy is
	// self-contained: a migration file only exists inside the image that carries
	// it, and the code depending on a new column ships in that same image.
	//
	// A failure here is loud but NOT fatal, and that is a deliberate departure
	// from forta-api's runner, which this was ported from. The argument for fatal
	// is that a rolling recreate aborts the deploy and the previous container
	// keeps serving. lattice-api does not get that: it updates *itself* through
	// the control plane it is, so a failed migration is not an aborted deploy —
	// it is a crashloop that takes the control plane, its dashboard and its own
	// rollback path offline together. That is exactly what happened on v1.3.25,
	// from nothing worse than a bookkeeping table with the wrong shape.
	//
	// So: degrade rather than disappear. The API starts on the old schema, the
	// failure is unmissable in the logs, and `migrate` — where a failure aborts a
	// deliberate action and nothing is serving — stays fatal.
	if err := db.RunMigrations(); err != nil {
		logger.ErrorCtx(context.Background(), "database", "SCHEMA MIGRATIONS FAILED — starting on the existing schema; "+
			"features depending on new columns will not work until this is resolved", logger.F{
			"error": err.Error(),
			"fix":   "run `lattice-api migrate` against this database and read the error",
		})
	}

	// A log table migration 027 left unpartitioned (too large to rewrite on
	// boot) is reported at every start until an operator partitions it.
	partitions.CheckStartup(db.DB)

	crypto.Init()
	retention.Start(db.DB)
	watcher.Start()
	hostdisk.Start(hostdisk.Config{ComposeDir: env.DockerComposeDir, DBContainer: env.ControlPlaneDBContainer, DB: db.DB})
	mailer.StartEviction()
	containerNameCache.StartEviction()
	containerLogs.Start()
	startLogRateSweeper()

	if err := db.PingDB(db.DB); err != nil {
		telemetry.Fatal("service.startup.db_unreachable", "failed to ping db: ", err)
	}

	if err := bootstrap.EnsureAdminUser(db.DB); err != nil {
		telemetry.Fatal("service.startup.bootstrap_failed", "failed to bootstrap admin: ", err)
	}

	routers.BackfillNetworksFromCompose(db.DB)

	if sso.IsConfigured() {
		logger.InfoCtx(context.Background(), "sso", "configured")
	} else {
		logger.InfoCtx(context.Background(), "sso", "not configured (local auth only)")
	}

	// WebSocket hubs
	workerHub := socket.NewWorkerHub()
	adminHub := socket.NewAdminHub()

	// Health scanner
	scanner := healthscan.New(db.DB, adminHub, workerHub)
	scanner.Start()
	routers.HealthScanner = scanner

	// Worker WebSocket handler
	workerHandler := socket.NewWorkerHandler(workerHub)
	workerHandler.AuthFunc = func(r *http.Request) (int, bool) {
		return middleware.WorkerTokenAuth(r)
	}
	// The token id tells a seed-token rotation which token a reconnect used.
	workerHandler.AuthTokenFunc = middleware.WorkerTokenAuthWithID
	// Behind the proxy, the TCP peer is the proxy; this resolves the worker's
	// own address for worker.connected / worker.disconnected.
	workerHandler.ClientIP = middleware.ClientIP
	configureWorkerHandler(workerHandler, adminHub, scanner)

	// Admin WebSocket handler
	adminHandler := socket.NewAdminHandler(adminHub)
	configureAdminHandler(adminHandler, workerHub)

	// Database lifecycle owner and reconciler. The lifecycle owner must exist
	// before any worker message is dispatched, since every database status
	// write goes through it.
	dbLifecycle = &databaseLifecycle{adminHub: adminHub}
	dbReconciler = newDatabaseReconciler(workerHub)
	dbReconciler.Start()

	// The control plane owns *when* a scheduled snapshot happens. The runner's
	// in-memory cron is no longer given any jobs — see PushDbSchedule — because
	// two schedulers for one instance means two backups per slot.
	databaseHandler := &routers.DatabaseHandler{
		WorkerHub: workerHub,
		AdminHub:  adminHub,
		Lifecycle: dbLifecycle,
	}
	dbScheduler = newDatabaseScheduler(workerHub, databaseHandler)
	dbScheduler.Start()

	containerActionHandler := &routers.ContainerActionHandler{
		WorkerHub: workerHub,
	}

	// Automations recreate containers through the same handler the Recreate
	// button uses, and their schedule triggers run on the scheduler above —
	// one scheduler, not two.
	automationExecutor := automations.NewExecutor(automations.DBStore{}, containerActionHandler)
	dbScheduler.StartAutomations(automationExecutor)

	// Servers (APL-923): lattice-host agents on /ws/host. Inert until a host
	// enrols.
	hostHub := socket.NewHostHub()
	serverHandler := &routers.ServerHandler{HostHub: hostHub, AdminHub: adminHub, Live: routers.NewServerLiveSamples(),
		Agg: routers.NewMetricsAggregator()}
	// APL-925: stores metrics, rolls them up and emits server alert
	// conditions to Monitor (service lattice-host) once a minute. Idle until a
	// server enrols or a worker reports updates.
	(&routers.ServerAlertLoop{Handler: serverHandler, Sink: &routers.MonitorSink{
		URL: env.MonitorIngestURL, APIKey: env.MonitorAPIKey, Env: env.MonitorEnv,
	}}).Start(context.Background())
	// APL-930: VM provisioning on servers with hyperv writable. Inert until
	// someone plans a VM.
	unifiClient, uerr := unifi.New(env.UnifiURL, env.UnifiAPIKey, env.UnifiSite, env.UnifiIPRange,
		unifi.TLSOptions{CAFile: env.UnifiCAFile, Fingerprint: env.UnifiTLSFingerprint})
	if uerr != nil {
		logger.Error("vm", "UniFi disabled: bad configuration", logger.F{"error": uerr})
		unifiClient = nil
	} else if unifiClient != nil {
		logger.Info("vm", "UniFi enabled", logger.F{"url": env.UnifiURL, "site": unifiClient.Site, "tls": unifiClient.TLSMode})
	}
	vmService := &routers.VMService{HostHub: hostHub, AdminHub: adminHub, Unifi: unifiClient,
		OrchestratorURL: env.VMOrchestratorURL, SSHKeys: splitKeys(env.VMSSHAuthorizedKeys),
		// APL-1369: adopt reads a VM's disks and NIC MACs from host_metrics.
		Live: serverHandler.Live}
	// APL-929: API-token scopes, quotas, host share, kill switch (default
	// off), rate limit and circuit breaker for agent-created VMs.
	agentControls := &routers.AgentControls{}
	vmService.Guard = agentControls.Guard
	routers.AgentGuardControls = agentControls
	serverHandler.VMs = vmService
	routers.VMs = vmService
	// APL-930: rotate a VM's seed token once its runner joins.
	vmService.Rotator = routers.NewTokenRotator(workerHub)
	vmService.Rotator.Run(context.Background())
	vmService.Run(context.Background())
	// APL-931: patch and rearm runs. A restart interrupts any that were
	// running (maintenance stays on, P1 event).
	// move_stateless runs deploy moved stacks through the same handler the
	// deploy route uses.
	deployHandler := &routers.DeployHandler{WorkerHub: workerHub, AdminHub: adminHub}
	serverHandler.Ops = &routers.ServerOps{HostHub: hostHub, WorkerHub: workerHub, VMs: vmService, Deploy: deployHandler}
	serverHandler.Ops.Recover(context.Background())
	serverHandler.Releases = &routers.ReleaseResolver{}
	serverHandler.Tracked = &routers.TrackedOps{Hosts: hostHub, Releases: serverHandler.Releases}
	serverHandler.Tracked.Run(context.Background())
	hostHandler := socket.NewHostHandler(hostHub)
	hostHandler.AuthFunc = middleware.HostTokenAuth
	hostHandler.ClientIP = middleware.ClientIP
	configureHostHandler(hostHandler, adminHub, serverHandler)

	return &appContext{
		hostHub:       hostHub,
		hostHandler:   hostHandler,
		serverHandler: serverHandler,
		workerHub:     workerHub,
		adminHub:      adminHub,
		scanner:       scanner,
		workerHandler: workerHandler,
		adminHandler:  adminHandler,

		deployHandler:          deployHandler,
		containerActionHandler: containerActionHandler,
		workerActionHandler: &routers.WorkerActionHandler{
			WorkerHub: workerHub,
		},
		volumeHandler: &routers.VolumeHandler{
			WorkerHub: workerHub,
		},
		networkHandler: &routers.NetworkHandler{
			WorkerHub: workerHub,
		},
		databaseHandler: databaseHandler,
		automationHandler: &routers.AutomationHandler{
			Executor: automationExecutor,
		},
	}
}

// runMigrate applies pending schema migrations and exits, without starting the
// server or any background loop.
//
// Migrations also run on boot (see initApp), which is what makes a deploy
// self-contained. This subcommand exists for the cases where that is not enough:
// applying a change ahead of a deploy, and `migrate status` to see what a
// database actually has without changing it.
func runMigrate(args []string) {
	logger.Init(env.LogLevel, env.LogFormat)

	if len(args) > 0 && args[0] == "status" {
		statuses, err := db.MigrationsStatus()
		if err != nil {
			fmt.Printf("❌ failed to read migration status: %v\n", err)
			os.Exit(1)
		}
		pending := 0
		for _, s := range statuses {
			mark := "✅ applied"
			if !s.Applied {
				mark = "⏳ pending"
				pending++
			}
			fmt.Printf("  %s  %s\n", mark, s.Name)
		}
		fmt.Printf("\n%d migration(s), %d pending\n", len(statuses), pending)
		return
	}

	fmt.Println("Applying schema migrations...")
	if err := db.RunMigrations(); err != nil {
		fmt.Printf("❌ migration failed: %v\n", err)
		os.Exit(1)
	}
}

// runMigrateEncrypt runs the one-off plaintext->ciphertext secret migration and
// exits. It performs the minimal init the migration needs (logger, DB, crypto)
// instead of the full server boot, so it never starts watchers, hubs, or the
// HTTP listener. Requires ENCRYPTION_KEY to be set (crypto.Init panics otherwise
// in production, and RunEncrypt refuses to run if the key is inactive).
func runMigrateEncrypt(args []string) {
	dryRun := false
	for _, a := range args {
		if a == "--dry-run" || a == "-dry-run" {
			dryRun = true
		}
	}

	logger.Init(env.LogLevel, env.LogFormat)
	db.Init()
	crypto.Init()

	fmt.Printf("lattice-api migrate-encrypt (dry-run=%v)\n\n", dryRun)
	if err := migrate.RunEncrypt(dryRun); err != nil {
		log.Fatalf("migrate-encrypt failed: %v", err)
	}
	if dryRun {
		fmt.Println("\ndry-run complete — no changes written. Re-run without --dry-run to apply.")
	} else {
		fmt.Println("\nmigrate-encrypt complete — secrets encrypted at rest.")
	}
	os.Exit(0)
}

// splitKeys splits VM_SSH_AUTHORIZED_KEYS on newlines or commas.
func splitKeys(v string) []string {
	var out []string
	for _, k := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == ',' }) {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}
