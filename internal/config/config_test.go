package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"ORBIT_DATABASE_URL": "postgres://orbit:orbit@localhost:5432/orbit?sslmode=disable",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Env != "development" {
		t.Errorf("Env = %q, want development", cfg.Env)
	}
	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want info", cfg.LogLevel)
	}
	if !cfg.RunMigrations {
		t.Error("RunMigrations = false, want true")
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Errorf("ShutdownTimeout = %v, want 10s", cfg.ShutdownTimeout)
	}
	if cfg.DBMaxConns != 10 {
		t.Errorf("DBMaxConns = %d, want 10", cfg.DBMaxConns)
	}
	if cfg.BootstrapAdminEmail != "" || cfg.BootstrapAdminPassword != "" {
		t.Errorf("bootstrap admin defaults should be empty, got %q / %q", cfg.BootstrapAdminEmail, cfg.BootstrapAdminPassword)
	}
	if cfg.AppURL != defaultAppURL {
		t.Errorf("AppURL = %q, want %q", cfg.AppURL, defaultAppURL)
	}
	if cfg.BrevoAPIKey != "" || cfg.EmailFromAddress != "" {
		t.Errorf("Brevo defaults should be empty, got %q / %q", cfg.BrevoAPIKey, cfg.EmailFromAddress)
	}
	if cfg.EmailFromName != defaultEmailFromName {
		t.Errorf("EmailFromName = %q, want %q", cfg.EmailFromName, defaultEmailFromName)
	}
	if cfg.TermsVersion != defaultTermsVersion {
		t.Errorf("TermsVersion = %q, want %q", cfg.TermsVersion, defaultTermsVersion)
	}
}

func TestLoadBootstrapAdminPair(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"ORBIT_DATABASE_URL":             "postgres://orbit:orbit@localhost:5432/orbit",
		"ORBIT_BOOTSTRAP_ADMIN_EMAIL":    " admin@example.com ",
		"ORBIT_BOOTSTRAP_ADMIN_PASSWORD": "change-this-to-something-long",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BootstrapAdminEmail != "admin@example.com" {
		t.Errorf("BootstrapAdminEmail = %q", cfg.BootstrapAdminEmail)
	}
	if cfg.BootstrapAdminPassword != "change-this-to-something-long" {
		t.Errorf("BootstrapAdminPassword was not preserved")
	}

	for _, k := range []string{"ORBIT_BOOTSTRAP_ADMIN_EMAIL", "ORBIT_BOOTSTRAP_ADMIN_PASSWORD"} {
		vars := map[string]string{
			"ORBIT_DATABASE_URL": "postgres://orbit:orbit@localhost:5432/orbit",
		}
		vars[k] = "only-one-set"
		if _, err := load(env(vars)); err == nil || !strings.Contains(err.Error(), "ORBIT_BOOTSTRAP_ADMIN_EMAIL") {
			t.Errorf("only %s set: error = %v, want an error naming both variables", k, err)
		}
	}
}

func TestLoadMissingDatabaseURL(t *testing.T) {
	_, err := load(env(map[string]string{}))
	if err == nil {
		t.Fatal("expected error when ORBIT_DATABASE_URL is unset")
	}
	if !strings.Contains(err.Error(), "ORBIT_DATABASE_URL") {
		t.Errorf("error %q should name the missing variable", err)
	}

	_, err = load(env(map[string]string{"ORBIT_DATABASE_URL": "   "}))
	if err == nil {
		t.Fatal("expected error when ORBIT_DATABASE_URL is blank")
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"ORBIT_ENV":                "production",
		"ORBIT_HTTP_ADDR":          ":9090",
		"ORBIT_DATABASE_URL":       "postgres://orbit:orbit@db:5432/orbit",
		"ORBIT_LOG_LEVEL":          "DEBUG",
		"ORBIT_RUN_MIGRATIONS":     "false",
		"ORBIT_SHUTDOWN_TIMEOUT":   "30s",
		"ORBIT_DB_MAX_CONNS":       "4",
		"ORBIT_APP_URL":            "https://app.orbit.test/",
		"ORBIT_BREVO_API_KEY":      "brevo-test-key",
		"ORBIT_EMAIL_FROM_ADDRESS": "no-reply@orbit.test",
		"ORBIT_EMAIL_FROM_NAME":    "ORBIT Test",
		"ORBIT_TERMS_VERSION":      "2026-12",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Env != "production" {
		t.Errorf("Env = %q", cfg.Env)
	}
	if cfg.HTTPAddr != ":9090" {
		t.Errorf("HTTPAddr = %q", cfg.HTTPAddr)
	}
	if cfg.DatabaseURL != "postgres://orbit:orbit@db:5432/orbit" {
		t.Errorf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want debug", cfg.LogLevel)
	}
	if cfg.RunMigrations {
		t.Error("RunMigrations = true, want false")
	}
	if cfg.ShutdownTimeout != 30*time.Second {
		t.Errorf("ShutdownTimeout = %v", cfg.ShutdownTimeout)
	}
	if cfg.DBMaxConns != 4 {
		t.Errorf("DBMaxConns = %d, want 4", cfg.DBMaxConns)
	}
	if cfg.AppURL != "https://app.orbit.test" {
		t.Errorf("AppURL = %q, want trailing slash removed", cfg.AppURL)
	}
	if cfg.BrevoAPIKey != "brevo-test-key" {
		t.Errorf("BrevoAPIKey not loaded")
	}
	if cfg.EmailFromAddress != "no-reply@orbit.test" || cfg.EmailFromName != "ORBIT Test" {
		t.Errorf("email settings = %q / %q", cfg.EmailFromAddress, cfg.EmailFromName)
	}
	if cfg.TermsVersion != "2026-12" {
		t.Errorf("TermsVersion = %q, want 2026-12", cfg.TermsVersion)
	}
}

func TestLoadOnboardingEmailValidation(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{
			"ORBIT_DATABASE_URL": "postgres://orbit:orbit@localhost:5432/orbit",
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	cases := []struct {
		name    string
		env     map[string]string
		wantVar string
	}{
		{"production requires brevo key", base(map[string]string{
			"ORBIT_ENV":                "production",
			"ORBIT_APP_URL":            "https://app.orbit.test",
			"ORBIT_EMAIL_FROM_ADDRESS": "no-reply@orbit.test",
		}), "ORBIT_BREVO_API_KEY"},
		{"production requires app url", base(map[string]string{
			"ORBIT_ENV":                "production",
			"ORBIT_BREVO_API_KEY":      "key",
			"ORBIT_EMAIL_FROM_ADDRESS": "no-reply@orbit.test",
		}), "ORBIT_APP_URL"},
		{"key without from", base(map[string]string{"ORBIT_BREVO_API_KEY": "key"}), "ORBIT_EMAIL_FROM_ADDRESS"},
		{"from without key", base(map[string]string{"ORBIT_EMAIL_FROM_ADDRESS": "no-reply@orbit.test"}), "ORBIT_BREVO_API_KEY"},
		{"bad from address", base(map[string]string{
			"ORBIT_BREVO_API_KEY":      "key",
			"ORBIT_EMAIL_FROM_ADDRESS": "not-an-address",
		}), "ORBIT_EMAIL_FROM_ADDRESS"},
		{"bad app url", base(map[string]string{"ORBIT_APP_URL": "localhost:3000"}), "ORBIT_APP_URL"},
		{"app url with query", base(map[string]string{"ORBIT_APP_URL": "https://app.orbit.test/?x=1"}), "ORBIT_APP_URL"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(env(tc.env))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantVar) {
				t.Errorf("error %q should name %s", err, tc.wantVar)
			}
		})
	}
}

func TestLoadInvalidValues(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{
			"ORBIT_DATABASE_URL": "postgres://orbit:orbit@localhost:5432/orbit",
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	cases := []struct {
		name    string
		env     map[string]string
		wantVar string
	}{
		{"bad log level", base(map[string]string{"ORBIT_LOG_LEVEL": "loud"}), "ORBIT_LOG_LEVEL"},
		{"bad migrations bool", base(map[string]string{"ORBIT_RUN_MIGRATIONS": "yes-please"}), "ORBIT_RUN_MIGRATIONS"},
		{"bad shutdown timeout", base(map[string]string{"ORBIT_SHUTDOWN_TIMEOUT": "soon"}), "ORBIT_SHUTDOWN_TIMEOUT"},
		{"zero shutdown timeout", base(map[string]string{"ORBIT_SHUTDOWN_TIMEOUT": "0s"}), "ORBIT_SHUTDOWN_TIMEOUT"},
		{"bad max conns", base(map[string]string{"ORBIT_DB_MAX_CONNS": "lots"}), "ORBIT_DB_MAX_CONNS"},
		{"zero max conns", base(map[string]string{"ORBIT_DB_MAX_CONNS": "0"}), "ORBIT_DB_MAX_CONNS"},
		{"too many max conns", base(map[string]string{"ORBIT_DB_MAX_CONNS": "101"}), "ORBIT_DB_MAX_CONNS"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(env(tc.env))
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantVar) {
				t.Errorf("error %q should name %s", err, tc.wantVar)
			}
		})
	}
}
