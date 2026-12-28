package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/migrations"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testPool connects to the database named by ORBIT_TEST_DATABASE_URL and
// resets the parts of it the migration tests touch. It is only ever pointed at
// a dedicated test database (CI's orbit_test, or a local scratch database).
func testPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()

	dsn := os.Getenv("ORBIT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORBIT_TEST_DATABASE_URL not set; skipping PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	pool, err := Connect(ctx, dsn, 4, quietLogger())
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	reset(t, ctx, pool)
	return pool, ctx
}

func reset(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	stmts := []string{
		`DROP SCHEMA IF EXISTS core CASCADE`,
		`DROP SCHEMA IF EXISTS alpha CASCADE`,
		`DROP SCHEMA IF EXISTS beta CASCADE`,
		`DROP SCHEMA IF EXISTS gamma CASCADE`,
		`DROP SCHEMA IF EXISTS concurrent_test CASCADE`,
		`DROP TABLE IF EXISTS public.schema_migrations`,
	}
	for _, stmt := range stmts {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("reset test database (%s): %v", stmt, err)
		}
	}
}

func TestMigrateAppliesEmbeddedMigrationsOnce(t *testing.T) {
	pool, ctx := testPool(t)
	logger := quietLogger()

	applied, err := Migrate(ctx, pool, migrations.FS, logger)
	if err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if len(applied) == 0 {
		t.Fatal("first migrate applied nothing; expected at least 0001_init")
	}

	var coreSchemaExists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'core')`,
	).Scan(&coreSchemaExists); err != nil {
		t.Fatalf("check core schema: %v", err)
	}
	if !coreSchemaExists {
		t.Error("core schema was not created by 0001_init")
	}

	appliedAgain, err := Migrate(ctx, pool, migrations.FS, logger)
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if len(appliedAgain) != 0 {
		t.Errorf("second migrate applied %v, want nothing", appliedAgain)
	}
}

func TestMigrateRejectsModifiedAppliedMigration(t *testing.T) {
	pool, ctx := testPool(t)
	logger := quietLogger()

	first := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte(`CREATE SCHEMA alpha;`)},
	}
	if _, err := Migrate(ctx, pool, first, logger); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	edited := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte(`CREATE SCHEMA alpha; -- quietly edited`)},
	}
	_, err := Migrate(ctx, pool, edited, logger)
	if err == nil {
		t.Fatal("expected error when an applied migration changes")
	}
	if !strings.Contains(err.Error(), "modified after it was applied") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestMigrateRollsBackFailedMigration(t *testing.T) {
	pool, ctx := testPool(t)
	logger := quietLogger()

	broken := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte(`CREATE SCHEMA alpha;`)},
		"0002_beta.sql":  {Data: []byte(`CREATE SCHEMA beta; CREATE TABLE broken (`)},
	}
	if _, err := Migrate(ctx, pool, broken, logger); err == nil {
		t.Fatal("expected error from invalid SQL in 0002")
	}

	// 0001 must be recorded, 0002 must not, and 0002's partial effect (beta) must be gone.
	var versions []string
	rows, err := pool.Query(ctx, `SELECT version FROM public.schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		versions = append(versions, v)
	}
	rows.Close()
	if len(versions) != 1 || versions[0] != "0001" {
		t.Fatalf("recorded versions = %v, want [0001]", versions)
	}

	var betaExists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'beta')`,
	).Scan(&betaExists); err != nil {
		t.Fatalf("check beta schema: %v", err)
	}
	if betaExists {
		t.Error("beta schema survived a failed migration; the transaction was not rolled back")
	}

	// Fixing 0002 and running again should apply only 0002.
	fixed := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte(`CREATE SCHEMA alpha;`)},
		"0002_beta.sql":  {Data: []byte(`CREATE SCHEMA beta;`)},
	}
	applied, err := Migrate(ctx, pool, fixed, logger)
	if err != nil {
		t.Fatalf("migrate after fix: %v", err)
	}
	if len(applied) != 1 || applied[0] != "0002" {
		t.Errorf("applied after fix = %v, want [0002]", applied)
	}
}

func TestMigrateConcurrentRunnersApplyOnce(t *testing.T) {
	pool, ctx := testPool(t)
	logger := quietLogger()

	fsys := fstest.MapFS{
		"0001_concurrent.sql": {Data: []byte(`SELECT pg_sleep(0.2); CREATE SCHEMA concurrent_test;`)},
	}

	var wg sync.WaitGroup
	results := make([][]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = Migrate(ctx, pool, fsys, logger)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("runner %d failed: %v", i, err)
		}
	}
	if total := len(results[0]) + len(results[1]); total != 1 {
		t.Errorf("applied total = %d (%v + %v), want exactly 1", total, results[0], results[1])
	}
}

func TestMigrateAcceptsLineEndingChangeOnAppliedMigration(t *testing.T) {
	pool, ctx := testPool(t)
	logger := quietLogger()

	lf := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte("CREATE SCHEMA alpha;\n")},
	}
	if _, err := Migrate(ctx, pool, lf, logger); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	crlf := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte("CREATE SCHEMA alpha;\r\n")},
	}
	applied, err := Migrate(ctx, pool, crlf, logger)
	if err != nil {
		t.Fatalf("migrate after CRLF checkout: %v", err)
	}
	if len(applied) != 0 {
		t.Errorf("applied = %v, want nothing", applied)
	}
}

func TestMigrateAcceptsLegacyCRLFRecordedChecksum(t *testing.T) {
	pool, ctx := testPool(t)
	logger := quietLogger()

	fsys := fstest.MapFS{
		"0001_alpha.sql": {Data: []byte("CREATE SCHEMA alpha;\n")},
	}
	if _, err := Migrate(ctx, pool, fsys, logger); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	// Simulate a database written by an older build that hashed CRLF bytes.
	legacy := sha256.Sum256([]byte("CREATE SCHEMA alpha;\r\n"))
	if _, err := pool.Exec(ctx,
		`UPDATE public.schema_migrations SET checksum = $1 WHERE version = '0001'`,
		hex.EncodeToString(legacy[:]),
	); err != nil {
		t.Fatalf("rewrite recorded checksum: %v", err)
	}

	applied, err := Migrate(ctx, pool, fsys, logger)
	if err != nil {
		t.Fatalf("migrate with legacy CRLF checksum: %v", err)
	}
	if len(applied) != 0 {
		t.Errorf("applied = %v, want nothing", applied)
	}
}

func TestLoadMigrationsNormalizesLineEndings(t *testing.T) {
	lf, err := loadMigrations(fstest.MapFS{
		"0001_alpha.sql": {Data: []byte("SELECT 1;\nSELECT 2;\n")},
	})
	if err != nil {
		t.Fatalf("load LF migration: %v", err)
	}
	crlf, err := loadMigrations(fstest.MapFS{
		"0001_alpha.sql": {Data: []byte("SELECT 1;\r\nSELECT 2;\r\n")},
	})
	if err != nil {
		t.Fatalf("load CRLF migration: %v", err)
	}
	if lf[0].checksum != crlf[0].checksum {
		t.Errorf("checksum differs by line ending: lf=%s crlf=%s", lf[0].checksum, crlf[0].checksum)
	}
	if strings.Contains(crlf[0].sql, "\r") {
		t.Error("migration SQL still contains carriage returns")
	}
}

func TestLoadMigrationsSortsByVersionAndValidatesNames(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_beta.sql":  {Data: []byte(`SELECT 2;`)},
		"0001_alpha.sql": {Data: []byte(`SELECT 1;`)},
		"README.md":      {Data: []byte(`not a migration`)},
	}
	got, err := loadMigrations(fsys)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 || got[0].version != "0001" || got[1].version != "0002" {
		t.Errorf("unexpected migrations: %+v", got)
	}

	if _, err := loadMigrations(fstest.MapFS{"init.sql": {Data: []byte(`SELECT 1;`)}}); err == nil {
		t.Error("expected error for migration named without NNNN_ prefix")
	}
	if _, err := loadMigrations(fstest.MapFS{
		"0001_one.sql": {Data: []byte(`SELECT 1;`)},
		"0001_two.sql": {Data: []byte(`SELECT 2;`)},
	}); err == nil {
		t.Error("expected error for duplicate version")
	}
}
