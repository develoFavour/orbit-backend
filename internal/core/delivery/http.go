package delivery

import (
	"net/http"

	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/httpx"
)

// Register mounts the M3 delivery and assignment routes on the Core mux.
func (s *Service) Register(mux *http.ServeMux) {
	authd := s.Auth.Authenticate
	mux.Handle("POST /v1/deliveries", authd(http.HandlerFunc(s.handleCreateDelivery)))
	mux.Handle("GET /v1/deliveries", authd(http.HandlerFunc(s.handleListDeliveries)))
	mux.Handle("GET /v1/deliveries/{deliveryID}", authd(http.HandlerFunc(s.handleGetDelivery)))
	mux.Handle("GET /v1/deliveries/{deliveryID}/timeline", authd(http.HandlerFunc(s.handleTimeline)))
	mux.Handle("POST /v1/deliveries/{deliveryID}/assignments", authd(http.HandlerFunc(s.handleAssignVehicle)))
	mux.Handle("DELETE /v1/deliveries/{deliveryID}/assignments/{assignmentID}", authd(http.HandlerFunc(s.handleReleaseAssignment)))
	mux.Handle("POST /v1/deliveries/{deliveryID}/pod", authd(http.HandlerFunc(s.handleSubmitPod)))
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

func (s *Service) handleCreateDelivery(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in CreateDeliveryInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	delivery, err := s.CreateDelivery(r.Context(), actor, in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"delivery": delivery})
}

func (s *Service) handleListDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, err := s.ListDeliveries(r.Context(), principal(r), ListDeliveriesInput{
		Status:     q.Get("status"),
		WindowFrom: q.Get("window_from"),
		WindowTo:   q.Get("window_to"),
		Cursor:     q.Get("cursor"),
		Limit:      q.Get("limit"),
	})
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, page)
}

func (s *Service) handleGetDelivery(w http.ResponseWriter, r *http.Request) {
	delivery, err := s.GetDelivery(r.Context(), principal(r), r.PathValue("deliveryID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"delivery": delivery})
}

func (s *Service) handleTimeline(w http.ResponseWriter, r *http.Request) {
	events, err := s.Timeline(r.Context(), principal(r), r.PathValue("deliveryID"))
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Service) handleAssignVehicle(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in AssignVehicleInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	assignment, err := s.AssignVehicle(r.Context(), actor, r.PathValue("deliveryID"), in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"assignment": assignment})
}

func (s *Service) handleSubmitPod(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in PodInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	result, err := s.SubmitPod(r.Context(), actor, r.PathValue("deliveryID"), in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, result)
}

func (s *Service) handleReleaseAssignment(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireDispatcherRequest(w, r)
	if !ok {
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	assignment, err := s.ReleaseAssignment(r.Context(), actor,
		r.PathValue("deliveryID"), r.PathValue("assignmentID"), rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"assignment": assignment})
}
