package demo

import "net/http"

// NewStandInHandler returns the HTTP handler for a spike-only stand-in
// service: it answers /healthz and describes itself at /. The real ingest,
// projector and worker services replace these in later phases.
func NewStandInHandler(name string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": name})
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"service": name,
			"status":  "stand-in for the Phase 1 deployment spike",
		})
	})
	return mux
}
