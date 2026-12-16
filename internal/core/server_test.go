package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakePinger struct {
	err error
}

func (f fakePinger) Ping(context.Context) error { return f.err }

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func do(t *testing.T, h http.Handler, method, target string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON (%q): %v", rec.Body.String(), err)
	}
	return body
}

func TestHealthz(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{Version: "1.2.3", Commit: "abc123"}).Handler()

	rec := do(t, h, http.MethodGet, "/healthz", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if got := decode(t, rec)["status"]; got != "ok" {
		t.Errorf("status field = %v, want ok", got)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("X-Request-Id header missing")
	}
}

func TestHealthzDoesNotDependOnDatabase(t *testing.T) {
	// Liveness must succeed even when the database is unreachable.
	h := NewServer(discardLogger(), fakePinger{err: errors.New("db down")}, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodGet, "/healthz", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even with failing database", rec.Code)
	}
}

func TestReadyzUp(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodGet, "/readyz", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := decode(t, rec)
	if body["status"] != "ok" {
		t.Errorf("status field = %v, want ok", body["status"])
	}
	checks, ok := body["checks"].(map[string]any)
	if !ok || checks["postgres"] != "up" {
		t.Errorf("checks = %v, want postgres up", body["checks"])
	}
}

func TestReadyzDatabaseDown(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{err: errors.New("connection refused")}, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodGet, "/readyz", nil)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	body := decode(t, rec)
	if body["status"] != "unavailable" {
		t.Errorf("status field = %v, want unavailable", body["status"])
	}
	checks, ok := body["checks"].(map[string]any)
	if !ok || checks["postgres"] != "down" {
		t.Errorf("checks = %v, want postgres down", body["checks"])
	}
}

func TestReadyzWithoutDatabase(t *testing.T) {
	h := NewServer(discardLogger(), nil, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodGet, "/readyz", nil)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestRootReportsBuildInfo(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{Version: "1.2.3", Commit: "abc123"}).Handler()

	rec := do(t, h, http.MethodGet, "/", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := decode(t, rec)
	if body["service"] != "orbit-core" || body["version"] != "1.2.3" || body["commit"] != "abc123" {
		t.Errorf("unexpected root body: %v", body)
	}
}

func TestUnknownRouteReturnsJSON404(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodGet, "/nope", nil)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	body := decode(t, rec)
	errObj, ok := body["error"].(map[string]any)
	if !ok || errObj["code"] != "NOT_FOUND" {
		t.Errorf("unexpected 404 body: %v", body)
	}
}

func TestWrongMethodIsRejected(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodPost, "/healthz", nil)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Errorf("Allow = %q, want GET, HEAD", allow)
	}
}

func TestHeadOnHealthzIsAllowed(t *testing.T) {
	// Use a real HTTP server: only the server strips the body for HEAD.
	srv := httptest.NewServer(NewServer(discardLogger(), fakePinger{}, BuildInfo{}).Handler())
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodHead, srv.URL+"/healthz", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HEAD /healthz: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Errorf("HEAD response has a body of %d bytes", len(body))
	}
}

func TestRequestIDEchoedWhenValid(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{}).Handler()

	rec := do(t, h, http.MethodGet, "/healthz", map[string]string{"X-Request-Id": "client-req-0001"})

	if got := rec.Header().Get("X-Request-Id"); got != "client-req-0001" {
		t.Errorf("X-Request-Id = %q, want echo of client-req-0001", got)
	}
}

func TestRequestIDReplacedWhenInvalid(t *testing.T) {
	h := NewServer(discardLogger(), fakePinger{}, BuildInfo{}).Handler()

	for _, bad := range []string{"", "short", "has spaces and is long enough", "bad/slash/000000001"} {
		rec := do(t, h, http.MethodGet, "/healthz", map[string]string{"X-Request-Id": bad})
		got := rec.Header().Get("X-Request-Id")
		if got == "" || got == bad {
			t.Errorf("input %q: got X-Request-Id %q, want a fresh generated ID", bad, got)
		}
	}
}

func TestPanicBecomes500(t *testing.T) {
	logger := discardLogger()
	panicking := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
	h := withRequestID(accessLog(logger, recoverPanics(logger, panicking)))

	rec := do(t, h, http.MethodGet, "/explode", nil)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	body := decode(t, rec)
	errObj, ok := body["error"].(map[string]any)
	if !ok || errObj["code"] != "INTERNAL" {
		t.Errorf("unexpected 500 body: %v", body)
	}
}

func TestPanicDoesNotLeakToNextRequest(t *testing.T) {
	logger := discardLogger()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	h := withRequestID(accessLog(logger, recoverPanics(logger, mux)))

	first := do(t, h, http.MethodGet, "/panic", nil)
	second := do(t, h, http.MethodGet, "/ok", nil)

	if first.Code != http.StatusInternalServerError {
		t.Fatalf("first status = %d, want 500", first.Code)
	}
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", second.Code)
	}
}
