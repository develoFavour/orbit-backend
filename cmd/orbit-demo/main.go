// Command orbit-demo runs all five ORBIT services for the public demo tier
// (ADR-0003): the API edge listens on the public port, the other four services
// listen on loopback only, and one shutdown handler drains everything.
//
// Phase 1: this is the deployment-spike skeleton. Core is the real Core
// skeleton; ingest, projector and worker are health-only stand-ins; the edge
// adds an SSE telemetry stub and a bounded burst trigger.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/develoFavour/orbit-backend/internal/core"
	"github.com/develoFavour/orbit-backend/internal/demo"
	"github.com/develoFavour/orbit-backend/internal/logging"
	"github.com/develoFavour/orbit-backend/internal/postgres"
	"github.com/develoFavour/orbit-backend/migrations"
)

// Set at build time: -ldflags "-X main.version=... -X main.commit=..."
var (
	version = "dev"
	commit  = "none"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "orbit-demo: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := demo.LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if v := strings.TrimSpace(os.Getenv("RENDER_GIT_COMMIT")); v != "" && (commit == "" || commit == "none" || commit == "unknown") {
		commit = v
	}

	logger := logging.New(os.Stdout, cfg.Environment, parseLevel(cfg.LogLevel)).With("service", "orbit-demo")
	logger.Info("starting",
		"version", version,
		"commit", commit,
		"env", cfg.Environment,
		"config", cfg.SafeSummary(),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 1. Migrations run at container start, before any service opens a
	// listener. Render's pre-deploy command is paid-only (ADR-0003). The
	// migrator gets its own single-connection pool and closes it afterwards.
	migratePool, err := postgres.Connect(ctx, cfg.DatabaseURL, 1, logger)
	if err != nil {
		return err
	}
	applied, err := postgres.Migrate(ctx, migratePool, migrations.FS, logger)
	migratePool.Close()
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	logger.Info("migrations up to date", "applied_now", len(applied))

	// 2. Optional Aiven heartbeats (Valkey, Kafka). A bad optional service
	// must not stop the demo from starting; failures are logged and visible
	// in /demo/info.
	beats := demo.NewHeartbeatRecorder("valkey", "kafka")

	closeValkey, err := demo.StartValkeyHeartbeat(ctx, cfg.ValkeyURL, cfg.HeartbeatInterval, logger, beats)
	if err != nil {
		logger.Warn("valkey heartbeat not started", "error", err.Error())
	} else {
		defer closeValkey()
	}

	closeKafka, err := demo.StartKafkaHeartbeat(ctx, cfg, logger, beats)
	if err != nil {
		logger.Warn("kafka heartbeat not started", "error", err.Error())
	} else {
		defer closeKafka()
	}

	// 3. Core keeps the main database pool (budget: 6 connections by default).
	corePool, err := postgres.Connect(ctx, cfg.DatabaseURL, cfg.DBMaxConns, logger)
	if err != nil {
		return err
	}
	defer corePool.Close()

	// 4. Simulated telemetry hub: baseline rate plus a bounded burst.
	hub := demo.NewHub(cfg.SimRatePerSecond, cfg.BurstRatePerSecond, cfg.BurstWindow)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	go hub.RunBaseline(runCtx)
	go hub.RunBurst(runCtx)

	// 5. Five services, one process. Only the edge is public.
	coreServer := core.NewServer(logger.With("component", "core"), corePool, core.BuildInfo{Version: version, Commit: commit})
	edge := demo.NewEdge(cfg, logger.With("component", "edge"), hub, demo.BuildInfo{Version: version, Commit: commit}, beats)

	servers := []*http.Server{
		newServer(cfg.CoreAddr, coreServer.Handler(), true),
		newServer(cfg.IngestAddr, demo.NewStandInHandler("orbit-ingest"), true),
		newServer(cfg.ProjectorAddr, demo.NewStandInHandler("orbit-projector"), true),
		newServer(cfg.WorkerAddr, demo.NewStandInHandler("orbit-worker"), true),
		// The edge serves SSE, so it must have no write timeout.
		newServer(cfg.EdgeAddr, edge.Handler(), false),
	}

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func(s *http.Server) {
			logger.Info("listening", "addr", s.Addr)
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("listen %s: %w", s.Addr, err)
			}
		}(srv)
	}

	var serveErr error
	select {
	case serveErr = <-errCh:
		logger.Error("server failed", "error", serveErr.Error())
	case <-ctx.Done():
	}

	// 6. One shutdown handler drains all five services together.
	logger.Info("shutting down", "timeout", cfg.ShutdownTimeout.String())
	cancelRun()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			if err := s.Shutdown(shutdownCtx); err != nil {
				_ = s.Close()
			}
		}(srv)
	}
	wg.Wait()

	if serveErr != nil {
		return serveErr
	}
	logger.Info("stopped cleanly")
	return nil
}

func newServer(addr string, handler http.Handler, boundedTimeouts bool) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       75 * time.Second,
	}
	if boundedTimeouts {
		srv.ReadTimeout = 15 * time.Second
		srv.WriteTimeout = 30 * time.Second
	}
	return srv
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
