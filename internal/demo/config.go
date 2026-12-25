// Package demo holds the public-demo composition (ADR-0003): one process that
// runs the five ORBIT services in a single Render free container, with the API
// edge as the only public port.
//
// This is the Phase 1 deployment-spike skeleton: Core is the real Core
// skeleton, the other three services are health-only stand-ins, and the edge
// serves /healthz, /readyz, a telemetry SSE stub and a bounded burst trigger
// so the free-tier limits (CPU, memory, egress, SSE through the proxy,
// connection budget, idle policy) can be measured before Phase 2 domain work.
package demo

import (
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/develoFavour/orbit-backend/internal/config"
)

const (
	defaultPublicPort        = "10000"
	defaultCoreAddr          = "127.0.0.1:18081"
	defaultIngestAddr        = "127.0.0.1:18082"
	defaultProjectorAddr     = "127.0.0.1:18083"
	defaultWorkerAddr        = "127.0.0.1:18084"
	defaultDBMaxConns        = int32(6)
	defaultSimRate           = 1.0
	defaultBurstRate         = 100.0
	defaultBurstSeconds      = 30 * time.Second
	defaultHeartbeatInterval = 30 * time.Second
	defaultSSEHeartbeat      = 15 * time.Second
	defaultShutdownTimeout   = 10 * time.Second
	defaultKafkaTopic        = "orbit.heartbeat"
	defaultKafkaMechanism    = "scram-sha-256"
)

// Service addrs. Everything except EdgeAddr listens on loopback only.
type Config struct {
	EdgeAddr      string
	CoreAddr      string
	IngestAddr    string
	ProjectorAddr string
	WorkerAddr    string

	Environment string
	LogLevel    string

	DatabaseURL string
	DBMaxConns  int32

	// Optional Aiven data services. Empty means "not configured" and the
	// heartbeat for that service is simply skipped.
	ValkeyURL          string
	KafkaBrokers       []string
	KafkaTLS           bool
	KafkaSASLUser      string
	KafkaSASLPassword  string
	KafkaSASLMechanism string
	KafkaCACertPEM     []byte
	KafkaTopic         string
	HeartbeatInterval  time.Duration
	SSEHeartbeat       time.Duration
	SimRatePerSecond   float64
	BurstRatePerSecond float64
	BurstWindow        time.Duration
	ShutdownTimeout    time.Duration
}

// LoadConfig reads the demo configuration from the process environment, after
// loading a local .env file if one sits in the current working directory.
func LoadConfig() (Config, error) {
	if err := config.LoadDotEnv(); err != nil {
		return Config{}, fmt.Errorf("load .env: %w", err)
	}
	return loadConfig(os.LookupEnv)
}

func loadConfig(lookup func(string) (string, bool)) (Config, error) {
	get := func(key, def string) string {
		v, ok := lookup(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		return strings.TrimSpace(v)
	}

	cfg := Config{
		EdgeAddr:           get("ORBIT_DEMO_EDGE_ADDR", "0.0.0.0:"+get("PORT", defaultPublicPort)),
		CoreAddr:           get("ORBIT_DEMO_CORE_ADDR", defaultCoreAddr),
		IngestAddr:         get("ORBIT_DEMO_INGEST_ADDR", defaultIngestAddr),
		ProjectorAddr:      get("ORBIT_DEMO_PROJECTOR_ADDR", defaultProjectorAddr),
		WorkerAddr:         get("ORBIT_DEMO_WORKER_ADDR", defaultWorkerAddr),
		Environment:        get("ORBIT_ENV", "production"),
		LogLevel:           get("ORBIT_LOG_LEVEL", "info"),
		DBMaxConns:         defaultDBMaxConns,
		KafkaTLS:           true,
		KafkaSASLMechanism: defaultKafkaMechanism,
		KafkaTopic:         defaultKafkaTopic,
		HeartbeatInterval:  defaultHeartbeatInterval,
		SSEHeartbeat:       defaultSSEHeartbeat,
		SimRatePerSecond:   defaultSimRate,
		BurstRatePerSecond: defaultBurstRate,
		BurstWindow:        defaultBurstSeconds,
		ShutdownTimeout:    defaultShutdownTimeout,
	}

	databaseURL, ok := lookup("ORBIT_DATABASE_URL")
	if !ok || strings.TrimSpace(databaseURL) == "" {
		return Config{}, fmt.Errorf("ORBIT_DATABASE_URL is required")
	}
	cfg.DatabaseURL = strings.TrimSpace(databaseURL)

	switch strings.ToLower(cfg.LogLevel) {
	case "debug", "info", "warn", "warning", "error":
	default:
		return Config{}, fmt.Errorf("ORBIT_LOG_LEVEL must be one of debug, info, warn, error, got %q", cfg.LogLevel)
	}

	if v, ok := lookup("ORBIT_DB_MAX_CONNS"); ok && v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 1 || n > 20 {
			return Config{}, fmt.Errorf("ORBIT_DB_MAX_CONNS must be between 1 and 20, got %q", v)
		}
		cfg.DBMaxConns = int32(n)
	}

	cfg.ValkeyURL = get("ORBIT_VALKEY_URL", "")

	if brokers := get("ORBIT_KAFKA_BROKERS", ""); brokers != "" {
		for _, b := range strings.Split(brokers, ",") {
			if b = strings.TrimSpace(b); b != "" {
				cfg.KafkaBrokers = append(cfg.KafkaBrokers, b)
			}
		}
	}
	if v, ok := lookup("ORBIT_KAFKA_TLS"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("ORBIT_KAFKA_TLS must be true or false, got %q", v)
		}
		cfg.KafkaTLS = b
	}
	cfg.KafkaSASLUser = get("ORBIT_KAFKA_SASL_USER", "")
	cfg.KafkaSASLPassword = get("ORBIT_KAFKA_SASL_PASSWORD", "")
	cfg.KafkaSASLMechanism = strings.ToLower(get("ORBIT_KAFKA_SASL_MECHANISM", defaultKafkaMechanism))
	switch cfg.KafkaSASLMechanism {
	case "scram-sha-256", "scram-sha-512":
	default:
		return Config{}, fmt.Errorf("ORBIT_KAFKA_SASL_MECHANISM must be scram-sha-256 or scram-sha-512, got %q", cfg.KafkaSASLMechanism)
	}
	if raw := get("ORBIT_KAFKA_CA_CERT_BASE64", ""); raw != "" {
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || !strings.Contains(string(decoded), "BEGIN CERTIFICATE") {
			return Config{}, fmt.Errorf("ORBIT_KAFKA_CA_CERT_BASE64 must be a base64-encoded PEM certificate")
		}
		cfg.KafkaCACertPEM = decoded
	}
	cfg.KafkaTopic = get("ORBIT_KAFKA_TOPIC", defaultKafkaTopic)

	var err error
	if cfg.HeartbeatInterval, err = parsePositiveFloatDuration("ORBIT_DEMO_HEARTBEAT_INTERVAL", get("ORBIT_DEMO_HEARTBEAT_INTERVAL", ""), defaultHeartbeatInterval); err != nil {
		return Config{}, err
	}
	if cfg.SSEHeartbeat, err = parsePositiveFloatDuration("ORBIT_DEMO_SSE_HEARTBEAT", get("ORBIT_DEMO_SSE_HEARTBEAT", ""), defaultSSEHeartbeat); err != nil {
		return Config{}, err
	}
	if cfg.SimRatePerSecond, err = parsePositiveRate("ORBIT_DEMO_SIM_RATE", get("ORBIT_DEMO_SIM_RATE", ""), defaultSimRate); err != nil {
		return Config{}, err
	}
	if cfg.BurstRatePerSecond, err = parsePositiveRate("ORBIT_DEMO_BURST_RATE", get("ORBIT_DEMO_BURST_RATE", ""), defaultBurstRate); err != nil {
		return Config{}, err
	}
	if cfg.BurstWindow, err = parsePositiveFloatDuration("ORBIT_DEMO_BURST_SECONDS", get("ORBIT_DEMO_BURST_SECONDS", ""), defaultBurstSeconds); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = parsePositiveFloatDuration("ORBIT_SHUTDOWN_TIMEOUT", get("ORBIT_SHUTDOWN_TIMEOUT", ""), defaultShutdownTimeout); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func parsePositiveRate(name, raw string, def float64) (float64, error) {
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || v > 1000 {
		return 0, fmt.Errorf("%s must be a number greater than 0 and at most 1000, got %q", name, raw)
	}
	return v, nil
}

func parsePositiveFloatDuration(name, raw string, def time.Duration) (time.Duration, error) {
	if raw == "" {
		return def, nil
	}
	// Bare numbers are seconds, which suits {ORBIT_DEMO_BURST_SECONDS}.
	if secs, err := strconv.ParseFloat(raw, 64); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("%s must be positive, got %q", name, raw)
		}
		return time.Duration(secs * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as 30s, got %q", name, raw)
	}
	return d, nil
}

// SafeSummary is a secret-free description of the configuration for logs and
// /demo/info. URLs and passwords never appear in it.
func (c Config) SafeSummary() map[string]any {
	return map[string]any{
		"edge_addr":             c.EdgeAddr,
		"core_addr":             c.CoreAddr,
		"ingest_addr":           c.IngestAddr,
		"projector_addr":        c.ProjectorAddr,
		"worker_addr":           c.WorkerAddr,
		"db_max_conns":          c.DBMaxConns,
		"valkey_configured":     c.ValkeyURL != "",
		"kafka_brokers":         len(c.KafkaBrokers),
		"kafka_custom_ca":       len(c.KafkaCACertPEM) > 0,
		"kafka_topic":           c.KafkaTopic,
		"heartbeat_interval":    c.HeartbeatInterval.String(),
		"sse_heartbeat":         c.SSEHeartbeat.String(),
		"sim_rate_per_second":   c.SimRatePerSecond,
		"burst_rate_per_second": c.BurstRatePerSecond,
		"burst_window_seconds":  c.BurstWindow.Seconds(),
	}
}
