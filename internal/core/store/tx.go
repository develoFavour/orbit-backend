// Package store runs a unit of work in one PostgreSQL transaction with the
// row-level-security settings already applied.
//
// Every tenant-scoped transaction sets app.tenant_id from the caller's
// authenticated principal (ADR-0004, Q-02). Platform-administrator operations
// set app.platform_admin instead. Both values are transaction-local
// (set_config(..., true)), so a pooled connection never carries a stale tenant
// id into the next request.
package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Tx is the subset of pgx.Tx that domain code needs.
type Tx = pgx.Tx

// WithTenant runs fn in a transaction scoped to one tenant.
func WithTenant(ctx context.Context, pool *pgxpool.Pool, tenantID string, fn func(pgx.Tx) error) error {
	return withSettings(ctx, pool, map[string]string{
		"app.tenant_id":      tenantID,
		"app.platform_admin": "false",
	}, fn)
}

// WithPlatform runs fn in a transaction carrying platform-administrator
// privileges. Used only by onboarding and suspension.
func WithPlatform(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return withSettings(ctx, pool, map[string]string{
		"app.tenant_id":      "",
		"app.platform_admin": "true",
	}, fn)
}

// WithSystem runs fn with no tenant and no platform flag. Tables without RLS
// (tenants, platform_admins) remain readable; tenant-owned rows are invisible,
// which is exactly what a read that has not authenticated yet should see.
func WithSystem(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return withSettings(ctx, pool, map[string]string{
		"app.tenant_id":      "",
		"app.platform_admin": "false",
	}, fn)
}

func withSettings(ctx context.Context, pool *pgxpool.Pool, settings map[string]string, fn func(pgx.Tx) error) (err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()

	for key, value := range settings {
		if _, err = tx.Exec(ctx, `SELECT set_config($1, $2, true)`, key, value); err != nil {
			return fmt.Errorf("set %s: %w", key, err)
		}
	}

	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}
