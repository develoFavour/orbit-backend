package demo

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testEdge(t *testing.T, hub *Hub, cfg Config) *Edge {
	t.Helper()
	if cfg.SimRatePerSecond == 0 {
		cfg.SimRatePerSecond = 1
	}
	if cfg.BurstRatePerSecond == 0 {
		cfg.BurstRatePerSecond = 100
	}
	if cfg.BurstWindow == 0 {
		cfg.BurstWindow = time.Minute
	}
	if cfg.SSEHeartbeat == 0 {
		cfg.SSEHeartbeat = time.Hour
	}
	if hub == nil {
		hub = NewHub(cfg.SimRatePerSecond, cfg.BurstRatePerSecond, cfg.BurstWindow)
	}
	beats := NewHeartbeatRecorder("valkey", "kafka")
	return NewEdge(cfg, quietLogger(), hub, BuildInfo{Version: "test", Commit: "abc123"}, beats)
}

func doEdge(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestEdgeHealthzNeedsNoDependencies(t *testing.T) {
	edge := testEdge(t, nil, Config{}) // every loopback address is unset/unreachable

	rec := doEdge(t, edge.Handler(), http.MethodGet, "/healthz")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); !strings.Contains(got, `"status":"ok"`) || !strings.Contains(got, `"service":"orbit-demo"`) {
		t.Errorf("unexpected body: %s", got)
	}
}

func TestEdgeReadyzReportsEveryService(t *testing.T) {
	status := http.StatusOK
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			w.WriteHeader(status)
			return
		}
		http.NotFound(w, r)
	}))
	defer probe.Close()
	addr := strings.TrimPrefix(probe.URL, "http://")

	edge := testEdge(t, nil, Config{
		CoreAddr: addr, IngestAddr: addr, ProjectorAddr: addr, WorkerAddr: addr,
	})
	h := edge.Handler()

	rec := doEdge(t, h, http.MethodGet, "/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode readyz: %v", err)
	}
	if body.Status != "ok" {
		t.Errorf("status = %q, want ok", body.Status)
	}
	for _, name := range []string{"core", "ingest", "projector", "worker"} {
		if body.Checks[name] != "up" {
			t.Errorf("check %s = %q, want up", name, body.Checks[name])
		}
	}

	// A dependency that stops answering 200 makes the demo not ready.
	status = http.StatusServiceUnavailable
	rec = doEdge(t, h, http.MethodGet, "/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status with failing dependency = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"status":"unavailable"`) {
		t.Errorf("unexpected body: %s", rec.Body.String())
	}
}

func TestEdgeBurstTriggerIsSingleFlight(t *testing.T) {
	edge := testEdge(t, nil, Config{BurstWindow: time.Minute})
	h := edge.Handler()

	first := doEdge(t, h, http.MethodPost, "/demo/burst")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first burst status = %d, want 202; body=%s", first.Code, first.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode burst response: %v", err)
	}
	if body["status"] != "burst_started" {
		t.Errorf("status = %v, want burst_started", body["status"])
	}

	second := doEdge(t, h, http.MethodPost, "/demo/burst")
	if second.Code != http.StatusConflict {
		t.Fatalf("second burst status = %d, want 409", second.Code)
	}
	if !strings.Contains(second.Body.String(), `"code":"BURST_ACTIVE"`) {
		t.Errorf("unexpected conflict body: %s", second.Body.String())
	}
}

func readSSEEvent(t *testing.T, r *bufio.Reader) (event, data string) {
	t.Helper()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE line: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event != "" || data != "" {
				return event, data
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func TestEdgeSSEStreamsHelloBroadcastAndHeartbeat(t *testing.T) {
	hub := NewHub(1, 100, time.Minute)
	edge := testEdge(t, hub, Config{SSEHeartbeat: 40 * time.Millisecond})
	srv := httptest.NewServer(edge.Handler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/demo/events", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", cc)
	}

	reader := bufio.NewReader(resp.Body)
	event, data := readSSEEvent(t, reader)
	if event != "hello" || !strings.Contains(data, `"service":"orbit-demo"`) {
		t.Fatalf("first event = %q / %q, want hello", event, data)
	}

	// A broadcast reaches the open stream.
	hub.Broadcast(Event{Kind: "position", Data: []byte(`{"seq":42}`)})
	event, data = readSSEEvent(t, reader)
	if event != "position" || data != `{"seq":42}` {
		t.Fatalf("next event = %q / %q, want position / {\"seq\":42}", event, data)
	}

	// The heartbeat keeps the stream alive through proxies.
	event, _ = readSSEEvent(t, reader)
	if event != "heartbeat" {
		t.Fatalf("expected heartbeat event, got %q", event)
	}
}

func TestEdgeInfoAndErrors(t *testing.T) {
	edge := testEdge(t, nil, Config{})
	h := edge.Handler()

	info := doEdge(t, h, http.MethodGet, "/demo/info")
	if info.Code != http.StatusOK {
		t.Fatalf("/demo/info status = %d", info.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(info.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	for _, key := range []string{"service", "version", "commit", "config", "hub", "heartbeats"} {
		if _, ok := body[key]; !ok {
			t.Errorf("/demo/info missing %q", key)
		}
	}
	beats, ok := body["heartbeats"].([]any)
	if !ok || len(beats) != 2 {
		t.Errorf("heartbeats = %v, want valkey and kafka entries", body["heartbeats"])
	}

	notFound := doEdge(t, h, http.MethodGet, "/nope")
	if notFound.Code != http.StatusNotFound || !strings.Contains(notFound.Body.String(), `"code":"NOT_FOUND"`) {
		t.Errorf("unexpected 404: %d %s", notFound.Code, notFound.Body.String())
	}

	wrongMethod := doEdge(t, h, http.MethodPost, "/healthz")
	if wrongMethod.Code != http.StatusMethodNotAllowed || wrongMethod.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("unexpected 405: %d Allow=%q", wrongMethod.Code, wrongMethod.Header().Get("Allow"))
	}
}

func TestEdgeStats(t *testing.T) {
	edge := testEdge(t, nil, Config{})
	h := edge.Handler()

	rec := doEdge(t, h, http.MethodGet, "/demo/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("/demo/stats status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	for _, key := range []string{"rss_bytes", "cpu_seconds", "goroutines", "heap_alloc_bytes", "heap_sys_bytes", "uptime_seconds"} {
		if _, ok := body[key]; !ok {
			t.Errorf("/demo/stats missing %q", key)
		}
	}
	if g, _ := body["goroutines"].(float64); g < 1 {
		t.Errorf("goroutines = %v, want >= 1", body["goroutines"])
	}

	wrongMethod := doEdge(t, h, http.MethodPost, "/demo/stats")
	if wrongMethod.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /demo/stats status = %d, want 405", wrongMethod.Code)
	}
}

func TestValkeyHeartbeatRejectsMalformedURL(t *testing.T) {
	rec := NewHeartbeatRecorder("valkey", "kafka")
	if _, err := StartValkeyHeartbeat(context.Background(), "not-a-redis-url", time.Minute, quietLogger(), rec); err == nil {
		t.Fatal("expected error for malformed Valkey URL")
	}
}

func TestKafkaHeartbeatSkipsWhenUnconfigured(t *testing.T) {
	rec := NewHeartbeatRecorder("valkey", "kafka")
	closeFn, err := StartKafkaHeartbeat(context.Background(), Config{}, quietLogger(), rec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	closeFn()

	statuses := rec.Snapshot()
	for _, s := range statuses {
		if s.Configured {
			t.Errorf("%s should not be configured", s.Name)
		}
	}
}
