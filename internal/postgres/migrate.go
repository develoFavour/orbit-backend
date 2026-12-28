package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationsLockKey serialises migration runs when several processes start at
// the same time. It is an arbitrary but fixed string hashed by PostgreSQL.
const migrationsLockKey = "orbit:schema_migrations"

type migration struct {
	version  string
	name     string
	sql      string
	checksum string
}

// Migrate applies every *.sql migration in fsys that has not been applied yet,
// in filename order (NNNN_description.sql), and returns the versions it applied.
//
// It is safe to call on every boot: already-applied migrations are skipped,
// a PostgreSQL advisory lock prevents two processes from racing, each migration
// runs in its own transaction, and an edited applied file is rejected because
// its checksum no longer matches the recorded one.
func Migrate(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, logger *slog.Logger) ([]string, error) {
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return nil, err
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection for migrations: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1))`, migrationsLockKey); err != nil {
		return nil, fmt.Errorf("lock migrations: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, migrationsLockKey); err != nil {
			logger.Warn("failed to release migrations lock", "error", err.Error())
		}
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS public.schema_migrations (
			version    text PRIMARY KEY,
			name       text NOT NULL,
			checksum   text NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
		return nil, fmt.Errorf("ensure schema_migrations table: %w", err)
	}

	applied, err := appliedMigrations(ctx, conn)
	if err != nil {
		return nil, err
	}

	var newlyApplied []string
	for _, m := range migrations {
		if recorded, ok := applied[m.version]; ok {
			if !matchesChecksum(recorded, []byte(m.sql)) {
				return nil, fmt.Errorf(
					"migration %s was modified after it was applied (recorded checksum %s, file checksum %s); add a new migration instead",
					m.name, recorded, m.checksum,
				)
			}
			continue
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("begin migration %s: %w", m.name, err)
		}
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			_ = tx.Rollback(ctx)
			return nil, fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO public.schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
			m.version, m.name, m.checksum,
		); err != nil {
			_ = tx.Rollback(ctx)
			return nil, fmt.Errorf("record migration %s: %w", m.name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit migration %s: %w", m.name, err)
		}

		logger.Info("applied migration", "version", m.version, "name", m.name)
		newlyApplied = append(newlyApplied, m.version)
	}

	return newlyApplied, nil
}

func appliedMigrations(ctx context.Context, conn *pgxpool.Conn) (map[string]string, error) {
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM public.schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()

	applied := make(map[string]string)
	for rows.Next() {
		var version, checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return nil, fmt.Errorf("scan schema_migrations: %w", err)
		}
		applied[version] = checksum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	return applied, nil
}

func checksum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// matchesChecksum accepts the canonical LF checksum and the legacy checksum of
// the CRLF form. Older builds hashed whatever line endings the checkout had.
func matchesChecksum(recorded string, normalized []byte) bool {
	if recorded == checksum(normalized) {
		return true
	}
	crlf := bytes.ReplaceAll(normalized, []byte("\n"), []byte("\r\n"))
	return recorded == checksum(crlf)
}

func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}

	var migrations []migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}

		content, err := fs.ReadFile(fsys, path.Join(".", entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		// Normalise line endings before hashing and executing. A Windows checkout
		// with autocrlf must not change the checksum of an already-applied file.
		content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))

		name := strings.TrimSuffix(entry.Name(), ".sql")
		version, _, found := strings.Cut(name, "_")
		if !found || len(version) != 4 {
			return nil, fmt.Errorf("migration %q must be named NNNN_description.sql", entry.Name())
		}

		migrations = append(migrations, migration{
			version:  version,
			name:     name,
			sql:      string(content),
			checksum: checksum(content),
		})
	}

	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].version < migrations[j].version
	})

	for i := 1; i < len(migrations); i++ {
		if migrations[i].version == migrations[i-1].version {
			return nil, fmt.Errorf("duplicate migration version %s (%s and %s)",
				migrations[i].version, migrations[i-1].name, migrations[i].name)
		}
	}

	return migrations, nil
}
