// Package core is the ORBIT Core service: the domain authority.
//
// Humans enter ORBIT only through the API edge (D-20). In Phase 1 the Core
// service serves its own small operational HTTP surface (/healthz, /readyz)
// so the process, its database and the migration runner can be exercised
// before any domain endpoints exist.
package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/develoFavour/orbit-backend/internal/core/collab"
	"github.com/develoFavour/orbit-backend/internal/core/delivery"
	"github.com/develoFavour/orbit-backend/internal/core/fleet"
	"github.com/develoFavour/orbit-backend/internal/core/identity"
	"github.com/develoFavour/orbit-backend/internal/core/money"
)

const serviceName = "orbit-core"

// Pinger is the single database capability the Core HTTP surface needs.
// *pgxpool.Pool satisfies it; tests use a fake.
type Pinger interface {
	Ping(ctx context.Context) error
}

// BuildInfo is stamped into the binary at build time and reported by the API.
type BuildInfo struct {
	Version string
	Commit  string
}

// Server wires HTTP handlers to their dependencies.
type Server struct {
	logger     *slog.Logger
	db         Pinger
	build      BuildInfo
	identity   *identity.Service
	fleet      *fleet.Service
	deliveries *delivery.Service
	collab     *collab.Service
	money      *money.Service
}

// Option configures optional Core subsystems.
type Option func(*Server)

// WithIdentity mounts the Phase 2 identity and tenancy routes.
func WithIdentity(svc *identity.Service) Option {
	return func(s *Server) { s.identity = svc }
}

// WithFleet mounts the Phase 2 fleet routes (vehicles, drivers, credentials).
func WithFleet(svc *fleet.Service) Option {
	return func(s *Server) { s.fleet = svc }
}

// WithDeliveries mounts the Phase 2 delivery and assignment routes.
func WithDeliveries(svc *delivery.Service) Option {
	return func(s *Server) { s.deliveries = svc }
}

// WithCollab mounts the Phase 2 collaboration routes (offers, grants, shared
// projection).
func WithCollab(svc *collab.Service) Option {
	return func(s *Server) { s.collab = svc }
}

// WithMoney mounts the Phase 2 obligation, claim and confirmation routes.
func WithMoney(svc *money.Service) Option {
	return func(s *Server) { s.money = svc }
}

// NewServer creates the Core HTTP server.
func NewServer(logger *slog.Logger, db Pinger, build BuildInfo, opts ...Option) *Server {
	if build.Version == "" {
		build.Version = "dev"
	}
	if build.Commit == "" {
		build.Commit = "none"
	}
	s := &Server{logger: logger, db: db, build: build}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Handler returns the full HTTP handler, middleware included.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Each known path gets a method-less twin so a wrong method (POST /healthz)
	// is answered with 405 + Allow instead of falling through to the 404 catch-all.
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("/healthz", methodNotAllowed("GET, HEAD"))
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("/readyz", methodNotAllowed("GET, HEAD"))
	if s.identity != nil {
		s.identity.Register(mux)
	}
	if s.fleet != nil {
		s.fleet.Register(mux)
	}
	if s.deliveries != nil {
		s.deliveries.Register(mux)
	}
	if s.collab != nil {
		s.collab.Register(mux)
	}
	if s.money != nil {
		s.money.Register(mux)
	}
	mux.HandleFunc("GET /{$}", s.handleRoot)
	mux.HandleFunc("/", s.handleNotFound)

	return withRequestID(accessLog(s.logger, recoverPanics(s.logger, mux)))
}

// handleHealthz answers "is this process alive?". It never touches the
// database: a dead database must not make a healthy process look dead.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz answers "can this process serve requests right now?".
// It checks PostgreSQL, because a Core that cannot reach its database cannot
// do any domain work.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		writeJSON(w, http.StatusServiceUnavailable, readyBody("not_configured"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.db.Ping(ctx); err != nil {
		s.logger.WarnContext(r.Context(), "readiness check failed",
			"request_id", RequestID(r.Context()),
			"check", "postgres",
			"error", err.Error(),
		)
		writeJSON(w, http.StatusServiceUnavailable, readyBody("down"))
		return
	}

	writeJSON(w, http.StatusOK, readyBody("up"))
}

func (s *Server) handleRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"service": serviceName,
		"version": s.build.Version,
		"commit":  s.build.Commit,
	})
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		methodNotAllowed("GET, HEAD")(w, r)
		return
	}
	writeError(w, http.StatusNotFound, "NOT_FOUND", "no such route: "+r.Method+" "+r.URL.Path)
}

func methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED",
			"method "+r.Method+" is not allowed on "+r.URL.Path)
	}
}

func readyBody(postgres string) map[string]any {
	status := "unavailable"
	if postgres == "up" {
		status = "ok"
	}
	return map[string]any{
		"status": status,
		"checks": map[string]string{"postgres": postgres},
	}
}

type errorResponse struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{Error: errorBody{Code: code, Message: message}})
}

// writeJSON marshals first so a marshalling failure can still become a clean
// 500 instead of a truncated 200.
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
