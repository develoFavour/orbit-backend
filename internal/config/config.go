// Package config loads runtime configuration from the environment.
//
// Every setting has a safe default except DatabaseURL: a service with no
// database cannot do anything useful, so startup fails fast with a clear
// message instead of retrying forever.
package config

import (
	"fmt"
	"log/slog"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultEnv             = "development"
	defaultHTTPAddr        = ":8080"
	defaultLogLevel        = slog.LevelInfo
	defaultRunMigrations   = true
	defaultShutdownTimeout = 10 * time.Second
	defaultDBMaxConns      = int32(10)
	maxDBMaxConns          = int32(100)
	defaultAppURL          = "http://localhost:3000"
	defaultEmailFromName   = "ORBIT"
	defaultTermsVersion    = "v1"
)

// Config is the resolved configuration for one service process.
type Config struct {
	// Env is the deployment environment: "development", "test" or "production".
	// It changes log format (human-readable text in development, JSON otherwise).
	Env string

	// HTTPAddr is the listen address for the HTTP API edge, e.g. ":8080".
	HTTPAddr string

	// DatabaseURL is the PostgreSQL connection string.
	DatabaseURL string

	// LogLevel is the minimum level written to the log.
	LogLevel slog.Level

	// RunMigrations makes the process apply pending SQL migrations at startup.
	RunMigrations bool

	// ShutdownTimeout bounds how long graceful shutdown waits for in-flight work.
	ShutdownTimeout time.Duration

	// DBMaxConns caps the PostgreSQL connection pool for this process.
	// Aiven's free PostgreSQL allows 20 connections in total, and the demo
	// container runs several services (ADR-0003), so the default stays at 10.
	DBMaxConns int32

	// BootstrapAdminEmail and BootstrapAdminPassword, when both set, create the
	// first platform administrator at startup if that email does not exist yet.
	// They are never logged. Leaving them empty is valid (e.g. tests).
	BootstrapAdminEmail    string
	BootstrapAdminPassword string

	// AppURL is the public frontend base URL used to build email links such as
	// a verification link. It has no trailing slash.
	AppURL string

	// BrevoAPIKey, EmailFromAddress and EmailFromName configure transactional
	// email delivery through Brevo. In development an empty API key selects a
	// log-only mailer; in production all three (plus AppURL) are required.
	BrevoAPIKey      string
	EmailFromAddress string
	EmailFromName    string

	// TermsVersion is recorded when a self-service signup accepts the terms.
	TermsVersion string
}

// Load reads configuration from the process environment, after loading a
// local .env file if one sits in the current working directory.
func Load() (Config, error) {
	if err := LoadDotEnv(); err != nil {
		return Config{}, fmt.Errorf("load .env: %w", err)
	}
	return load(os.LookupEnv)
}

func load(lookup func(string) (string, bool)) (Config, error) {
	cfg := Config{
		Env:             defaultEnv,
		HTTPAddr:        defaultHTTPAddr,
		LogLevel:        defaultLogLevel,
		RunMigrations:   defaultRunMigrations,
		ShutdownTimeout: defaultShutdownTimeout,
		DBMaxConns:      defaultDBMaxConns,
	}

	if v, ok := lookup("ORBIT_ENV"); ok && v != "" {
		cfg.Env = v
	}

	if v, ok := lookup("ORBIT_HTTP_ADDR"); ok && v != "" {
		cfg.HTTPAddr = v
	}

	v, ok := lookup("ORBIT_DATABASE_URL")
	if !ok || strings.TrimSpace(v) == "" {
		return Config{}, fmt.Errorf("ORBIT_DATABASE_URL is required")
	}
	cfg.DatabaseURL = strings.TrimSpace(v)

	if v, ok := lookup("ORBIT_LOG_LEVEL"); ok && v != "" {
		level, err := parseLevel(v)
		if err != nil {
			return Config{}, err
		}
		cfg.LogLevel = level
	}

	if v, ok := lookup("ORBIT_RUN_MIGRATIONS"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("ORBIT_RUN_MIGRATIONS must be a boolean (true/false), got %q", v)
		}
		cfg.RunMigrations = b
	}

	if v, ok := lookup("ORBIT_SHUTDOWN_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("ORBIT_SHUTDOWN_TIMEOUT must be a positive duration such as 10s, got %q", v)
		}
		cfg.ShutdownTimeout = d
	}

	if v, ok := lookup("ORBIT_DB_MAX_CONNS"); ok && v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 1 || n > int64(maxDBMaxConns) {
			return Config{}, fmt.Errorf("ORBIT_DB_MAX_CONNS must be a whole number between 1 and %d, got %q", maxDBMaxConns, v)
		}
		cfg.DBMaxConns = int32(n)
	}

	cfg.BootstrapAdminEmail = strings.TrimSpace(lookupOr(lookup, "ORBIT_BOOTSTRAP_ADMIN_EMAIL"))
	cfg.BootstrapAdminPassword = lookupOr(lookup, "ORBIT_BOOTSTRAP_ADMIN_PASSWORD")
	if (cfg.BootstrapAdminEmail == "") != (cfg.BootstrapAdminPassword == "") {
		return Config{}, fmt.Errorf("ORBIT_BOOTSTRAP_ADMIN_EMAIL and ORBIT_BOOTSTRAP_ADMIN_PASSWORD must be set together")
	}

	cfg.AppURL = strings.TrimSpace(lookupOr(lookup, "ORBIT_APP_URL"))
	appURLSet := cfg.AppURL != ""
	if !appURLSet {
		cfg.AppURL = defaultAppURL
	}
	cfg.AppURL = strings.TrimRight(cfg.AppURL, "/")
	if err := validateAppURL(cfg.AppURL); err != nil {
		return Config{}, err
	}

	cfg.BrevoAPIKey = strings.TrimSpace(lookupOr(lookup, "ORBIT_BREVO_API_KEY"))
	cfg.EmailFromAddress = strings.TrimSpace(lookupOr(lookup, "ORBIT_EMAIL_FROM_ADDRESS"))
	cfg.EmailFromName = strings.TrimSpace(lookupOr(lookup, "ORBIT_EMAIL_FROM_NAME"))
	if cfg.EmailFromName == "" {
		cfg.EmailFromName = defaultEmailFromName
	}
	if (cfg.BrevoAPIKey == "") != (cfg.EmailFromAddress == "") {
		return Config{}, fmt.Errorf("ORBIT_BREVO_API_KEY and ORBIT_EMAIL_FROM_ADDRESS must be set together")
	}
	if cfg.EmailFromAddress != "" {
		addr, err := mail.ParseAddress(cfg.EmailFromAddress)
		if err != nil || addr.Address != cfg.EmailFromAddress {
			return Config{}, fmt.Errorf("ORBIT_EMAIL_FROM_ADDRESS must be a plain email address, got %q", cfg.EmailFromAddress)
		}
	}

	cfg.TermsVersion = strings.TrimSpace(lookupOr(lookup, "ORBIT_TERMS_VERSION"))
	if cfg.TermsVersion == "" {
		cfg.TermsVersion = defaultTermsVersion
	}

	if cfg.Env == "production" {
		if cfg.BrevoAPIKey == "" {
			return Config{}, fmt.Errorf("ORBIT_BREVO_API_KEY is required in production")
		}
		if !appURLSet {
			return Config{}, fmt.Errorf("ORBIT_APP_URL is required in production")
		}
	}

	return cfg, nil
}

func validateAppURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("ORBIT_APP_URL must be an absolute http(s) URL, got %q", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("ORBIT_APP_URL must not contain a query string or fragment, got %q", raw)
	}
	return nil
}

func lookupOr(lookup func(string) (string, bool), key string) string {
	v, _ := lookup(key)
	return v
}

func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("ORBIT_LOG_LEVEL must be one of debug, info, warn, error, got %q", s)
	}
}
