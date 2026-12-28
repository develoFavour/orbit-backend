package collab

import (
	"net/http"

	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/httpx"
)

// Register mounts the M4 collaboration routes on the Core mux
// (design §4.5).
func (s *Service) Register(mux *http.ServeMux) {
	authd := s.Auth.Authenticate
	mux.Handle("POST /v1/deliveries/{deliveryID}/offers", authd(http.HandlerFunc(s.handleCreateOffer)))
	mux.Handle("GET /v1/offers", authd(http.HandlerFunc(s.handleListOffers)))
	mux.Handle("POST /v1/offers/{offerID}/accept", authd(http.HandlerFunc(s.handleAcceptOffer)))
	mux.Handle("POST /v1/offers/{offerID}/decline", authd(http.HandlerFunc(s.handleDeclineOffer)))
	mux.Handle("POST /v1/offers/{offerID}/withdraw", authd(http.HandlerFunc(s.handleWithdrawOffer)))
	mux.Handle("GET /v1/grants/{grantID}", authd(http.HandlerFunc(s.handleGetGrant)))
	mux.Handle("POST /v1/grants/{grantID}/revoke", authd(http.HandlerFunc(s.handleRevokeGrant)))
	mux.Handle("GET /v1/shared/deliveries/{deliveryID}", authd(http.HandlerFunc(s.handleGetSharedDelivery)))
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

func (s *Service) handleCreateOffer(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in CreateOfferInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	offer, err := s.CreateOffer(r.Context(), actor, r.PathValue("deliveryID"), in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"offer": offer})
}

func (s *Service) handleListOffers(w http.ResponseWriter, r *http.Request) {
	offers, err := s.ListOffers(r.Context(), principal(r), r.URL.Query().Get("box"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"offers": offers})
}

func (s *Service) handleAcceptOffer(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	res, err := s.AcceptOffer(r.Context(), actor, r.PathValue("offerID"), rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, rec.Status(), map[string]any{
		"offer":      res.Offer,
		"grant":      res.Grant,
		"obligation": res.Obligation,
	})
}

func (s *Service) handleDeclineOffer(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	offer, err := s.DeclineOffer(r.Context(), actor, r.PathValue("offerID"), rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"offer": offer})
}

func (s *Service) handleWithdrawOffer(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	offer, err := s.WithdrawOffer(r.Context(), actor, r.PathValue("offerID"), rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"offer": offer})
}

func (s *Service) handleGetGrant(w http.ResponseWriter, r *http.Request) {
	grant, err := s.GetGrant(r.Context(), principal(r), r.PathValue("grantID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"grant": grant})
}

func (s *Service) handleRevokeGrant(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	grant, err := s.RevokeGrant(r.Context(), actor, r.PathValue("grantID"), rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"grant": grant})
}

func (s *Service) handleGetSharedDelivery(w http.ResponseWriter, r *http.Request) {
	shared, err := s.GetSharedDelivery(r.Context(), principal(r), r.PathValue("deliveryID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, shared)
}
