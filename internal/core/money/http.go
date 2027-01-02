package money

import (
	"net/http"

	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/httpx"
)

// Register mounts the M5 obligation and payment-claim routes on the Core mux
// (design §4.6).
func (s *Service) Register(mux *http.ServeMux) {
	authd := s.Auth.Authenticate
	mux.Handle("GET /v1/obligations", authd(http.HandlerFunc(s.handleListObligations)))
	mux.Handle("GET /v1/obligations/{obligationID}", authd(http.HandlerFunc(s.handleGetObligation)))
	mux.Handle("POST /v1/obligations/{obligationID}/claims", authd(http.HandlerFunc(s.handleRecordClaim)))
	mux.Handle("POST /v1/obligations/{obligationID}/confirm", authd(http.HandlerFunc(s.handleConfirmSettlement)))
}

func principal(r *http.Request) auth.Principal {
	p, _ := auth.FromContext(r.Context())
	return p
}

func requireDispatcherRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p := principal(r)
	if err := requireDispatcher(p); err != nil {
		httpx.WriteErr(w, r, err)
		return auth.Principal{}, false
	}
	return p, true
}

func (s *Service) handleListObligations(w http.ResponseWriter, r *http.Request) {
	obligations, err := s.ListObligations(r.Context(), principal(r), r.URL.Query().Get("role"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"obligations": obligations})
}

func (s *Service) handleGetObligation(w http.ResponseWriter, r *http.Request) {
	detail, err := s.GetObligation(r.Context(), principal(r), r.PathValue("obligationID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, detail)
}

func (s *Service) handleRecordClaim(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in ClaimInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	result, err := s.RecordClaim(r.Context(), actor, r.PathValue("obligationID"), in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{
		"claim":      result.Claim,
		"obligation": result.Obligation,
	})
}

func (s *Service) handleConfirmSettlement(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	obligation, err := s.ConfirmSettlement(r.Context(), actor, r.PathValue("obligationID"), rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"obligation": obligation})
}
