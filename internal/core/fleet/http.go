package fleet

import (
	"net/http"
	"strings"

	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/httpx"
)

// Register mounts the M2 fleet routes on the Core mux.
func (s *Service) Register(mux *http.ServeMux) {
	authd := s.Auth.Authenticate
	mux.Handle("POST /v1/vehicles", authd(http.HandlerFunc(s.handleCreateVehicle)))
	mux.Handle("GET /v1/vehicles", authd(http.HandlerFunc(s.handleListVehicles)))
	mux.Handle("GET /v1/vehicles/{vehicleID}", authd(http.HandlerFunc(s.handleGetVehicle)))
	mux.Handle("PATCH /v1/vehicles/{vehicleID}", authd(http.HandlerFunc(s.handleUpdateVehicle)))
	mux.Handle("POST /v1/vehicles/{vehicleID}/device-credential", authd(http.HandlerFunc(s.handleIssueCredential)))
	mux.Handle("DELETE /v1/vehicles/{vehicleID}/device-credential", authd(http.HandlerFunc(s.handleRevokeCredential)))
	mux.Handle("POST /v1/drivers", authd(http.HandlerFunc(s.handleCreateDriver)))
	mux.Handle("GET /v1/drivers", authd(http.HandlerFunc(s.handleListDrivers)))
}

func principal(r *http.Request) auth.Principal {
	p, _ := auth.FromContext(r.Context())
	return p
}

func requireAdminRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p := principal(r)
	if err := requireAdmin(p); err != nil {
		httpx.WriteErr(w, r, err)
		return auth.Principal{}, false
	}
	return p, true
}

func (s *Service) handleCreateVehicle(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdminRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in CreateVehicleInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	vehicle, err := s.CreateVehicle(r.Context(), actor, in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"vehicle": vehicle})
}

func (s *Service) handleListVehicles(w http.ResponseWriter, r *http.Request) {
	vehicles, err := s.ListVehicles(r.Context(), principal(r))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"vehicles": vehicles})
}

func (s *Service) handleGetVehicle(w http.ResponseWriter, r *http.Request) {
	vehicle, err := s.GetVehicle(r.Context(), principal(r), r.PathValue("vehicleID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"vehicle": vehicle})
}

func (s *Service) handleUpdateVehicle(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdminRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in UpdateVehicleInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	vehicle, err := s.UpdateVehicle(r.Context(), actor, r.PathValue("vehicleID"), in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"vehicle": vehicle})
}

func (s *Service) handleIssueCredential(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdminRequest(w, r)
	if !ok {
		return
	}
	// The response contains a one-time secret. Storing that response in the
	// idempotency table would keep the plaintext, defeating the hash-only rule,
	// so this one endpoint refuses a key instead of pretending to replay it.
	if strings.TrimSpace(r.Header.Get("Idempotency-Key")) != "" {
		httpx.WriteError(w, r, http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED",
			"device credential issuance returns a one-time secret and cannot be replayed")
		return
	}
	credential, err := s.IssueDeviceCredential(r.Context(), actor, r.PathValue("vehicleID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"credential": credential})
}

func (s *Service) handleRevokeCredential(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdminRequest(w, r)
	if !ok {
		return
	}
	if err := s.RevokeDeviceCredential(r.Context(), actor, r.PathValue("vehicleID")); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleCreateDriver(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireAdminRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in CreateDriverInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	driver, err := s.CreateDriver(r.Context(), actor, in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"driver": driver})
}

func (s *Service) handleListDrivers(w http.ResponseWriter, r *http.Request) {
	drivers, err := s.ListDrivers(r.Context(), principal(r))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"drivers": drivers})
}
