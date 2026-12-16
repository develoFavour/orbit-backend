package demo

import (
	"encoding/base64"
	"encoding/json"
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

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"ORBIT_DATABASE_URL": "postgres://u:p@host:5432/db?sslmode=require",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.EdgeAddr != "0.0.0.0:10000" {
		t.Errorf("EdgeAddr = %q, want 0.0.0.0:10000 (Render PORT default)", cfg.EdgeAddr)
	}
	if cfg.CoreAddr != "127.0.0.1:18081" || cfg.IngestAddr != "127.0.0.1:18082" ||
		cfg.ProjectorAddr != "127.0.0.1:18083" || cfg.WorkerAddr != "127.0.0.1:18084" {
		t.Errorf("unexpected loopback defaults: %+v", cfg)
	}
	if cfg.DBMaxConns != 6 {
		t.Errorf("DBMaxConns = %d, want 6", cfg.DBMaxConns)
	}
	if cfg.SimRatePerSecond != 1 || cfg.BurstRatePerSecond != 100 {
		t.Errorf("rates = %v/%v, want 1/100", cfg.SimRatePerSecond, cfg.BurstRatePerSecond)
	}
	if cfg.BurstWindow != 30*time.Second {
		t.Errorf("BurstWindow = %v, want 30s", cfg.BurstWindow)
	}
	if cfg.HeartbeatInterval != 30*time.Second || cfg.SSEHeartbeat != 15*time.Second {
		t.Errorf("heartbeats = %v/%v, want 30s/15s", cfg.HeartbeatInterval, cfg.SSEHeartbeat)
	}
	if cfg.Environment != "production" || cfg.LogLevel != "info" {
		t.Errorf("env/log = %q/%q, want production/info", cfg.Environment, cfg.LogLevel)
	}
	if cfg.KafkaTLS != true || cfg.KafkaTopic != "orbit.heartbeat" || cfg.KafkaSASLMechanism != "scram-sha-256" {
		t.Errorf("unexpected kafka defaults: %+v", cfg)
	}
	if cfg.ValkeyURL != "" || len(cfg.KafkaBrokers) != 0 {
		t.Errorf("optional services should be unconfigured by default")
	}
}

func TestLoadConfigRenderPortAndEdgeOverride(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"ORBIT_DATABASE_URL": "postgres://u:p@h/d",
		"PORT":               "10000",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.EdgeAddr != "0.0.0.0:10000" {
		t.Errorf("EdgeAddr = %q", cfg.EdgeAddr)
	}

	cfg, err = loadConfig(env(map[string]string{
		"ORBIT_DATABASE_URL":   "postgres://u:p@h/d",
		"PORT":                 "10000",
		"ORBIT_DEMO_EDGE_ADDR": "127.0.0.1:18080",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.EdgeAddr != "127.0.0.1:18080" {
		t.Errorf("EdgeAddr = %q, want explicit override", cfg.EdgeAddr)
	}
}

func TestLoadConfigMissingDatabaseURL(t *testing.T) {
	if _, err := loadConfig(env(map[string]string{})); err == nil || !strings.Contains(err.Error(), "ORBIT_DATABASE_URL") {
		t.Fatalf("expected error naming ORBIT_DATABASE_URL, got %v", err)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"ORBIT_DATABASE_URL":            "postgres://u:p@h/d",
		"ORBIT_ENV":                     "development",
		"ORBIT_LOG_LEVEL":               "debug",
		"ORBIT_DB_MAX_CONNS":            "4",
		"ORBIT_VALKEY_URL":              "rediss://default:secret@valkey.example:12345",
		"ORBIT_KAFKA_BROKERS":           "a.example:1234, b.example:5678",
		"ORBIT_KAFKA_TLS":               "false",
		"ORBIT_KAFKA_SASL_USER":         "orbit",
		"ORBIT_KAFKA_SASL_PASSWORD":     "s3cret",
		"ORBIT_KAFKA_SASL_MECHANISM":    "SCRAM-SHA-512",
		"ORBIT_KAFKA_CA_CERT_BASE64":    base64.StdEncoding.EncodeToString([]byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")),
		"ORBIT_KAFKA_TOPIC":             "orbit.heartbeat",
		"ORBIT_DEMO_HEARTBEAT_INTERVAL": "45s",
		"ORBIT_DEMO_SSE_HEARTBEAT":      "5s",
		"ORBIT_DEMO_SIM_RATE":           "2",
		"ORBIT_DEMO_BURST_RATE":         "50",
		"ORBIT_DEMO_BURST_SECONDS":      "15",
		"ORBIT_SHUTDOWN_TIMEOUT":        "20s",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.DBMaxConns != 4 || cfg.KafkaTLS != false || cfg.KafkaSASLMechanism != "scram-sha-512" {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if !strings.Contains(string(cfg.KafkaCACertPEM), "BEGIN CERTIFICATE") {
		t.Errorf("KafkaCACertPEM = %q", cfg.KafkaCACertPEM)
	}
	if len(cfg.KafkaBrokers) != 2 || cfg.KafkaBrokers[1] != "b.example:5678" {
		t.Errorf("KafkaBrokers = %v", cfg.KafkaBrokers)
	}
	if cfg.HeartbeatInterval != 45*time.Second || cfg.SSEHeartbeat != 5*time.Second {
		t.Errorf("heartbeats = %v/%v", cfg.HeartbeatInterval, cfg.SSEHeartbeat)
	}
	if cfg.SimRatePerSecond != 2 || cfg.BurstRatePerSecond != 50 {
		t.Errorf("rates = %v/%v", cfg.SimRatePerSecond, cfg.BurstRatePerSecond)
	}
	if cfg.BurstWindow != 15*time.Second || cfg.ShutdownTimeout != 20*time.Second {
		t.Errorf("windows = %v/%v", cfg.BurstWindow, cfg.ShutdownTimeout)
	}
}

func TestLoadConfigRejectsInvalidValues(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"ORBIT_DATABASE_URL": "postgres://u:p@h/d"}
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
		{"zero max conns", base(map[string]string{"ORBIT_DB_MAX_CONNS": "0"}), "ORBIT_DB_MAX_CONNS"},
		{"too many max conns", base(map[string]string{"ORBIT_DB_MAX_CONNS": "21"}), "ORBIT_DB_MAX_CONNS"},
		{"bad tls bool", base(map[string]string{"ORBIT_KAFKA_TLS": "sometimes"}), "ORBIT_KAFKA_TLS"},
		{"bad sasl mechanism", base(map[string]string{"ORBIT_KAFKA_SASL_MECHANISM": "plain"}), "ORBIT_KAFKA_SASL_MECHANISM"},
		{"bad ca base64", base(map[string]string{"ORBIT_KAFKA_CA_CERT_BASE64": "not-base64!"}), "ORBIT_KAFKA_CA_CERT_BASE64"},
		{"ca not pem", base(map[string]string{"ORBIT_KAFKA_CA_CERT_BASE64": base64.StdEncoding.EncodeToString([]byte("hello"))}), "ORBIT_KAFKA_CA_CERT_BASE64"},
		{"zero sim rate", base(map[string]string{"ORBIT_DEMO_SIM_RATE": "0"}), "ORBIT_DEMO_SIM_RATE"},
		{"huge burst rate", base(map[string]string{"ORBIT_DEMO_BURST_RATE": "5000"}), "ORBIT_DEMO_BURST_RATE"},
		{"bad burst seconds", base(map[string]string{"ORBIT_DEMO_BURST_SECONDS": "soon"}), "ORBIT_DEMO_BURST_SECONDS"},
		{"negative heartbeat", base(map[string]string{"ORBIT_DEMO_HEARTBEAT_INTERVAL": "-5s"}), "ORBIT_DEMO_HEARTBEAT_INTERVAL"},
		{"bad shutdown timeout", base(map[string]string{"ORBIT_SHUTDOWN_TIMEOUT": "never"}), "ORBIT_SHUTDOWN_TIMEOUT"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(env(tc.env))
			if err == nil {
				t.Fatalf("expected error mentioning %s, got nil", tc.wantVar)
			}
			if !strings.Contains(err.Error(), tc.wantVar) {
				t.Errorf("error %q should name %s", err, tc.wantVar)
			}
		})
	}
}

func TestSafeSummaryHidesSecrets(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"ORBIT_DATABASE_URL":        "postgres://u:dbpassword@h/d",
		"ORBIT_VALKEY_URL":          "rediss://default:valkeypassword@valkey.example:12345",
		"ORBIT_KAFKA_BROKERS":       "kafka.example:1234",
		"ORBIT_KAFKA_SASL_USER":     "orbit",
		"ORBIT_KAFKA_SASL_PASSWORD": "kafkapassword",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	payload, err := json.Marshal(cfg.SafeSummary())
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	text := string(payload)
	for _, secret := range []string{"dbpassword", "valkeypassword", "kafkapassword", "u:p"} {
		if strings.Contains(text, secret) {
			t.Errorf("SafeSummary leaked %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, `"valkey_configured":true`) || !strings.Contains(text, `"kafka_brokers":1`) {
		t.Errorf("summary should report configured optional services: %s", text)
	}
}
