// Command core runs the ORBIT Core service.
//
// Startup order: load config -> build logger -> connect to PostgreSQL ->
// apply pending migrations (optional) -> listen for HTTP -> graceful shutdown.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/develoFavour/orbit-backend/internal/config"
	"github.com/develoFavour/orbit-backend/internal/core"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/collab"
	"github.com/develoFavour/orbit-backend/internal/core/delivery"
	"github.com/develoFavour/orbit-backend/internal/core/fleet"
	"github.com/develoFavour/orbit-backend/internal/core/identity"
	"github.com/develoFavour/orbit-backend/internal/core/money"
	"github.com/develoFavour/orbit-backend/internal/logging"
	"github.com/develoFavour/orbit-backend/internal/mail"
	"github.com/develoFavour/orbit-backend/internal/postgres"
	"github.com/develoFavour/orbit-backend/internal/ratelimit"
	"github.com/develoFavour/orbit-backend/migrations"
)

// Set at build time: -ldflags "-X main.version=... -X main.commit=..."
var (
	version = "dev"
	commit  = "none"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "orbit-core: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := logging.New(os.Stdout, cfg.Env, cfg.LogLevel).With("service", "orbit-core")
	logger.Info("starting",
		"version", version,
		"commit", commit,
		"env", cfg.Env,
		"http_addr", cfg.HTTPAddr,
	)

	// Stop on Ctrl+C or a container stop signal.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := postgres.Connect(ctx, cfg.DatabaseURL, cfg.DBMaxConns, logger)
	if err != nil {
		return err
	}
	defer pool.Close()

	if cfg.RunMigrations {
		applied, err := postgres.Migrate(ctx, pool, migrations.FS, logger)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		logger.Info("migrations up to date", "applied_now", len(applied))
	}

	if cfg.BootstrapAdminEmail != "" {
		created, err := identity.BootstrapPlatformAdmin(ctx, pool, cfg.BootstrapAdminEmail, cfg.BootstrapAdminPassword)
		if err != nil {
			return fmt.Errorf("bootstrap platform administrator: %w", err)
		}
		if created {
			logger.Info("bootstrapped platform administrator", "email", cfg.BootstrapAdminEmail)
		}
	}

	var mailer mail.Mailer
	if cfg.BrevoAPIKey != "" {
		mailer = mail.NewBrevo(cfg.BrevoAPIKey, cfg.EmailFromAddress, cfg.EmailFromName, nil)
		logger.Info("transactional email through Brevo", "from_address", cfg.EmailFromAddress)
	} else {
		mailer = &mail.LogMailer{Logger: logger}
		logger.Warn("ORBIT_BREVO_API_KEY is not set; verification emails are logged, not sent")
	}

	authSvc := &auth.Service{Pool: pool}
	identitySvc := identity.NewService(pool, authSvc,
		identity.WithMailer(mailer),
		identity.WithAppURL(cfg.AppURL),
		identity.WithTermsVersion(cfg.TermsVersion),
		identity.WithLogger(logger),
		identity.WithSignupLimiter(ratelimit.New(5, 10*time.Minute)),
		identity.WithVerifyLimiter(ratelimit.New(30, time.Minute)),
		identity.WithResendLimiter(ratelimit.New(5, 15*time.Minute)),
	)
	fleetSvc := fleet.NewService(pool, authSvc)
	deliverySvc := delivery.NewService(pool, authSvc)
	collabSvc := collab.NewService(pool, authSvc)
	moneySvc := money.NewService(pool, authSvc)
	server := core.NewServer(logger, pool, core.BuildInfo{Version: version, Commit: commit},
		core.WithIdentity(identitySvc),
		core.WithFleet(fleetSvc),
		core.WithDeliveries(deliverySvc),
		core.WithCollab(collabSvc),
		core.WithMoney(moneySvc))
	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Expire abandoned unverified signups hourly (and once at startup) so
	// their slugs become available again. The sweep is best effort; a
	// failure is logged and retried on the next tick.
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			n, err := identitySvc.ExpirePendingSignups(ctx)
			switch {
			case err != nil && ctx.Err() == nil:
				logger.Warn("pending signup cleanup failed", "error", err.Error())
			case n > 0:
				logger.Info("expired pending signups", "count", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.HTTPAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	logger.Info("shutting down", "timeout", cfg.ShutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Warn("graceful shutdown incomplete", "error", err.Error())
		_ = httpServer.Close()
	}

	// Run scheduled cleanups while logging continues until the process exits.
	slog.SetDefault(logger)
	logger.Info("stopped cleanly")
	return nil
}
