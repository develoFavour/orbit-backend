package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// BuildInfo is stamped into the demo binary at build time.
type BuildInfo struct {
	Version string
	Commit  string
}

// Edge is the only public-facing service of the demo container. It exposes
// operational endpoints, the SSE telemetry stub and the burst trigger, and
// proxies readiness checks to the four loopback services.
type Edge struct {
	cfg     Config
	logger  *slog.Logger
	hub     *Hub
	build   BuildInfo
	beats   *HeartbeatRecorder
	started time.Time

	client *http.Client
}

// NewEdge creates the demo API edge.
func NewEdge(cfg Config, logger *slog.Logger, hub *Hub, build BuildInfo, beats *HeartbeatRecorder) *Edge {
	if build.Version == "" {
		build.Version = "dev"
	}
	if build.Commit == "" {
		build.Commit = "none"
	}
	return &Edge{
		cfg:     cfg,
		logger:  logger,
		hub:     hub,
		build:   build,
		beats:   beats,
		started: time.Now(),
		client:  &http.Client{Timeout: 2 * time.Second},
	}
}

// Handler returns the edge HTTP handler.
func (e *Edge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", e.handleHealthz)
	mux.HandleFunc("/healthz", methodNotAllowed("GET, HEAD"))
	mux.HandleFunc("GET /readyz", e.handleReadyz)
	mux.HandleFunc("/readyz", methodNotAllowed("GET, HEAD"))
	mux.HandleFunc("GET /{$}", e.handleRoot)
	mux.HandleFunc("GET /demo/info", e.handleInfo)
	mux.HandleFunc("GET /demo/stats", e.handleStats)
	mux.HandleFunc("/demo/stats", methodNotAllowed("GET, HEAD"))
	mux.HandleFunc("GET /demo/events", e.handleEvents)
	mux.HandleFunc("POST /demo/burst", e.handleBurst)
	mux.HandleFunc("/", e.handleNotFound)

	return e.accessLog(mux)
}

// handleHealthz is the liveness check. It must not touch the database or any
// network dependency: Render restarts the container if its health check fails,
// and an Aiven hiccup must not cause a restart loop.
func (e *Edge) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "orbit-demo"})
}

// handleReadyz checks the four loopback services (Core additionally checks
// PostgreSQL). The uptime monitor calls this endpoint, so it also counts as
// real Postgres activity.
func (e *Edge) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	targets := []struct {
		name string
		url  string
	}{
		{"core", "http://" + e.cfg.CoreAddr + "/readyz"},
		{"ingest", "http://" + e.cfg.IngestAddr + "/healthz"},
		{"projector", "http://" + e.cfg.ProjectorAddr + "/healthz"},
		{"worker", "http://" + e.cfg.WorkerAddr + "/healthz"},
	}

	type result struct {
		name string
		err  error
	}
	results := make(chan result, len(targets))
	for _, t := range targets {
		go func(name, url string) {
			results <- result{name: name, err: e.probe(ctx, url)}
		}(t.name, t.url)
	}

	checks := make(map[string]string, len(targets))
	status := "ok"
	code := http.StatusOK
	for range targets {
		res := <-results
		if res.err != nil {
			checks[res.name] = "down"
			status = "unavailable"
			code = http.StatusServiceUnavailable
			e.logger.WarnContext(ctx, "readiness probe failed", "check", res.name, "error", res.err.Error())
		} else {
			checks[res.name] = "up"
		}
	}

	writeJSON(w, code, map[string]any{"status": status, "checks": checks})
}

func (e *Edge) probe(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func (e *Edge) handleRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"service":   "orbit-demo",
		"version":   e.build.Version,
		"commit":    e.build.Commit,
		"note":      "Phase 1 deployment-spike skeleton: five ORBIT services in one container",
		"endpoints": "/healthz, /readyz, /demo/info, /demo/stats, /demo/events (SSE), POST /demo/burst",
	})
}

func (e *Edge) handleInfo(w http.ResponseWriter, _ *http.Request) {
	body := map[string]any{
		"service":    "orbit-demo",
		"version":    e.build.Version,
		"commit":     e.build.Commit,
		"config":     e.cfg.SafeSummary(),
		"hub":        e.hub.Stats(),
		"heartbeats": e.beats.Snapshot(),
	}
	writeJSON(w, http.StatusOK, body)
}

func (e *Edge) handleBurst(w http.ResponseWriter, _ *http.Request) {
	until, err := e.hub.TriggerBurst()
	if errors.Is(err, ErrBurstActive) {
		w.Header().Set("Retry-After", fmt.Sprintf("%.0f", time.Until(until).Seconds()))
		writeError(w, http.StatusConflict, "BURST_ACTIVE", "a burst is already running until "+until.UTC().Format(time.RFC3339))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "could not start burst")
		return
	}
	e.logger.Info("burst triggered", "until", until.UTC().Format(time.RFC3339), "rate_per_second", e.cfg.BurstRatePerSecond)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":           "burst_started",
		"until":            until.UTC().Format(time.RFC3339),
		"rate_per_second":  e.cfg.BurstRatePerSecond,
		"window_seconds":   e.cfg.BurstWindow.Seconds(),
		"baseline_rate":    e.cfg.SimRatePerSecond,
		"keep_stream_open": "GET /demo/events to receive the burst as SSE",
	})
}

// handleEvents is the SSE stub: one hello event, simulated positions at the
// configured rate (plus any burst), and a heartbeat so proxies keep the
// connection open.
func (e *Edge) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "streaming is not supported")
		return
	}

	ch, unsubscribe := e.hub.Subscribe(64)
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	start := time.Now()
	written := 0
	events := 0
	defer func() {
		e.logger.Info("sse stream closed",
			"duration_s", time.Since(start).Seconds(),
			"bytes_written", written,
			"events", events,
		)
	}()

	writeEvent := func(kind string, data []byte) error {
		var buf bytes.Buffer
		if kind != "" {
			fmt.Fprintf(&buf, "event: %s\n", kind)
		}
		fmt.Fprintf(&buf, "data: %s\n\n", data)
		n, err := w.Write(buf.Bytes())
		written += n
		flusher.Flush()
		return err
	}

	hello, _ := json.Marshal(map[string]any{
		"service":              "orbit-demo",
		"time":                 time.Now().UTC().Format(time.RFC3339),
		"baseline_rate":        e.cfg.SimRatePerSecond,
		"burst_rate":           e.cfg.BurstRatePerSecond,
		"burst_window_seconds": e.cfg.BurstWindow.Seconds(),
	})
	if err := writeEvent("hello", hello); err != nil {
		return
	}

	heartbeat := time.NewTicker(e.cfg.SSEHeartbeat)
	defer heartbeat.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			if err := writeEvent(ev.Kind, ev.Data); err != nil {
				return
			}
			events++
		case now := <-heartbeat.C:
			payload, _ := json.Marshal(map[string]any{"time": now.UTC().Format(time.RFC3339)})
			if err := writeEvent("heartbeat", payload); err != nil {
				return
			}
			events++
		}
	}
}

func (e *Edge) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "NOT_FOUND", "no such route: "+r.Method+" "+r.URL.Path)
}

func methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED",
			"method "+r.Method+" is not allowed on "+r.URL.Path)
	}
}

type errorResponse struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	var body errorResponse
	body.Error.Code = code
	body.Error.Message = message
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		http.Error(w, `{"error":{"code":"INTERNAL","message":"failed to encode response"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// accessLog writes one structured line per request, except for SSE streams,
// which log once when they close.
func (e *Edge) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", rec.bytes,
			"duration_ms", float64(time.Since(start).Microseconds()) / 1000.0,
		}
		if status >= 500 {
			e.logger.Error("request", attrs...)
		} else if status >= 400 {
			e.logger.Warn("request", attrs...)
		} else {
			e.logger.Info("request", attrs...)
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
		r.ResponseWriter.WriteHeader(code)
	}
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}
