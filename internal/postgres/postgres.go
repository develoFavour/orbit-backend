// Package postgres owns the connection pool and the schema migration runner.
package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	connectAttempts = 15
	pingTimeout     = 3 * time.Second
	maxRetryBackoff = 2 * time.Second
)

// Connect opens a PostgreSQL pool and waits for the database to accept pings.
//
// Waiting matters because PostgreSQL may still be starting (a fresh Compose
// container) or waking up (a free hosted instance). Every retry is logged.
func Connect(ctx context.Context, dsn string, maxConns int32, logger *slog.Logger) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}

	// These caps keep this process inside the connection budget. Aiven's free
	// PostgreSQL allows 20 connections in total across every service.
	poolCfg.MaxConns = maxConns
	poolCfg.MinConns = 1
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}

	var pingErr error
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		pingErr = pool.Ping(pingCtx)
		cancel()
		if pingErr == nil {
			logger.Info("connected to postgres", "max_conns", maxConns)
			return pool, nil
		}

		backoff := time.Duration(attempt) * 250 * time.Millisecond
		if backoff > maxRetryBackoff {
			backoff = maxRetryBackoff
		}
		logger.Warn("postgres not ready, retrying",
			"attempt", attempt,
			"of", connectAttempts,
			"retry_in", backoff.String(),
			"error", pingErr.Error(),
		)

		select {
		case <-ctx.Done():
			pool.Close()
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}

	pool.Close()
	return nil, fmt.Errorf("connect to postgres after %d attempts: %w", connectAttempts, pingErr)
}
