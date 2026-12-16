package demo

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

// HeartbeatStatus describes the health of one optional data-service heartbeat.
type HeartbeatStatus struct {
	Name        string `json:"name"`
	Configured  bool   `json:"configured"`
	Successes   uint64 `json:"successes"`
	Failures    uint64 `json:"failures"`
	LastSuccess string `json:"last_success,omitempty"`
	LastError   string `json:"last_error,omitempty"`
}

// HeartbeatRecorder keeps the last heartbeat outcome per data service so
// /demo/info can report it without leaking connection secrets.
type HeartbeatRecorder struct {
	mu     sync.Mutex
	order  []string
	status map[string]*HeartbeatStatus
}

// NewHeartbeatRecorder creates a recorder with the given services marked as
// not configured until a heartbeat starts.
func NewHeartbeatRecorder(names ...string) *HeartbeatRecorder {
	r := &HeartbeatRecorder{status: make(map[string]*HeartbeatStatus)}
	for _, name := range names {
		r.order = append(r.order, name)
		r.status[name] = &HeartbeatStatus{Name: name}
	}
	return r
}

func (r *HeartbeatRecorder) setConfigured(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status[name].Configured = true
}

func (r *HeartbeatRecorder) recordSuccess(name string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status[name]
	s.Successes++
	s.LastSuccess = at.UTC().Format(time.RFC3339)
}

func (r *HeartbeatRecorder) recordFailure(name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status[name]
	s.Failures++
	s.LastError = err.Error()
}

// Snapshot returns a copy of every service's heartbeat status.
func (r *HeartbeatRecorder) Snapshot() []HeartbeatStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]HeartbeatStatus, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, *r.status[name])
	}
	return out
}

// StartValkeyHeartbeat pings Aiven Valkey and refreshes a short-lived key every
// interval. It returns a close function and an error only for a malformed URL;
// connection failures are logged and recorded, never fatal to the demo.
// An empty rawURL starts nothing.
func StartValkeyHeartbeat(ctx context.Context, rawURL string, interval time.Duration, logger *slog.Logger, rec *HeartbeatRecorder) (func(), error) {
	if rawURL == "" {
		return func() {}, nil
	}

	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse ORBIT_VALKEY_URL: %w", err)
	}
	client := redis.NewClient(opts)
	rec.setConfigured("valkey")

	go func() {
		beat := func() {
			beatCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()

			ttl := 2 * interval
			value := time.Now().UTC().Format(time.RFC3339Nano)
			if err := client.Set(beatCtx, "orbit:demo:heartbeat", value, ttl).Err(); err != nil {
				rec.recordFailure("valkey", err)
				logger.Warn("valkey heartbeat failed", "error", err.Error())
				return
			}
			rec.recordSuccess("valkey", time.Now())
			logger.Debug("valkey heartbeat ok")
		}

		beat()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				beat()
			}
		}
	}()

	return func() { _ = client.Close() }, nil
}

// StartKafkaHeartbeat produces one small heartbeat message per interval to
// keep the free Aiven Kafka service active. Empty brokers starts nothing.
func StartKafkaHeartbeat(ctx context.Context, cfg Config, logger *slog.Logger, rec *HeartbeatRecorder) (func(), error) {
	if len(cfg.KafkaBrokers) == 0 {
		return func() {}, nil
	}

	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBrokers...),
		kgo.ClientID("orbit-demo"),
		kgo.AllowAutoTopicCreation(),
	}
	if cfg.KafkaTLS {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if len(cfg.KafkaCACertPEM) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(cfg.KafkaCACertPEM) {
				return nil, fmt.Errorf("ORBIT_KAFKA_CA_CERT_BASE64 contains no usable certificates")
			}
			tlsCfg.RootCAs = pool
		}
		opts = append(opts, kgo.DialTLSConfig(tlsCfg))
	}
	if cfg.KafkaSASLUser != "" {
		auth := scram.Auth{User: cfg.KafkaSASLUser, Pass: cfg.KafkaSASLPassword}
		var mech sasl.Mechanism
		if cfg.KafkaSASLMechanism == "scram-sha-512" {
			mech = auth.AsSha512Mechanism()
		} else {
			mech = auth.AsSha256Mechanism()
		}
		opts = append(opts, kgo.SASL(mech))
	}

	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create kafka client: %w", err)
	}
	rec.setConfigured("kafka")

	go func() {
		beat := func() {
			beatCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()

			payload := []byte(fmt.Sprintf(`{"ts":%q,"service":"orbit-demo"}`, time.Now().UTC().Format(time.RFC3339Nano)))
			res := client.ProduceSync(beatCtx, &kgo.Record{
				Topic: cfg.KafkaTopic,
				Key:   []byte("heartbeat"),
				Value: payload,
			})
			if err := res.FirstErr(); err != nil {
				rec.recordFailure("kafka", err)
				logger.Warn("kafka heartbeat failed", "topic", cfg.KafkaTopic, "error", err.Error())
				return
			}
			rec.recordSuccess("kafka", time.Now())
			logger.Debug("kafka heartbeat produced", "topic", cfg.KafkaTopic)
		}

		beat()
		ticker := time.NewTicker(cfg.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				beat()
			}
		}
	}()

	return client.Close, nil
}
