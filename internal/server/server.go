// Package server is the control plane's HTTP API.
package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"gpushare/internal/api"
	"gpushare/internal/store"
)

// Server wires the store to HTTP.
type Server struct {
	Store        *store.Store
	EnrollToken  string // shared secret a host needs to register (pilot: one per deployment)
	RenterAPIKey string // pilot: one key for all renters; replace with accounts before the MVP
	Now          func() time.Time
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	if s.Now == nil {
		s.Now = time.Now
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })

	// host agent
	mux.HandleFunc("POST /v1/hosts/register", s.register)
	mux.HandleFunc("POST /v1/agent/heartbeat", s.hostAuth(s.heartbeat))
	mux.HandleFunc("GET /v1/agent/jobs/next", s.hostAuth(s.nextJob))
	mux.HandleFunc("POST /v1/agent/jobs/{id}/status", s.hostAuth(s.jobStatus))

	// renters
	mux.HandleFunc("POST /v1/jobs", s.renterAuth(s.submitJob))
	mux.HandleFunc("GET /v1/jobs", s.renterAuth(s.listJobs))
	mux.HandleFunc("GET /v1/jobs/{id}", s.renterAuth(s.getJob))
	mux.HandleFunc("POST /v1/jobs/{id}/cancel", s.renterAuth(s.cancelJob))
	mux.HandleFunc("GET /v1/hosts", s.renterAuth(s.listHosts))

	return logRequests(mux)
}

type hostHandler func(w http.ResponseWriter, r *http.Request, hostID string)

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
}

func (s *Server) hostAuth(next hostHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.Store.AuthHost(bearer(r))
		if !ok {
			writeErr(w, http.StatusUnauthorized, "invalid host token")
			return
		}
		next(w, r, id)
	}
}

func (s *Server) renterAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.RenterAPIKey)) != 1 {
			writeErr(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		next(w, r)
	}
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req api.RegisterRequest
	if !readJSON(w, r, &req) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.EnrollToken), []byte(s.EnrollToken)) != 1 {
		writeErr(w, http.StatusUnauthorized, "invalid enroll token")
		return
	}
	resp, err := s.Store.RegisterHost(req, s.Now())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	log.Printf("host registered: %s (%s, %d GPU)", resp.HostID, req.Name, len(req.GPUs))
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request, hostID string) {
	var req api.HeartbeatRequest
	if !readJSON(w, r, &req) {
		return
	}
	resp, err := s.Store.Heartbeat(hostID, req, s.Now())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) nextJob(w http.ResponseWriter, r *http.Request, hostID string) {
	j, err := s.Store.NextJob(hostID, s.Now())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if j == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	log.Printf("job %s assigned to %s (attempt %d)", j.ID, hostID, j.Attempts)
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) jobStatus(w http.ResponseWriter, r *http.Request, hostID string) {
	var u api.JobStatusUpdate
	if !readJSON(w, r, &u) {
		return
	}
	id := r.PathValue("id")
	if err := s.Store.UpdateJob(hostID, id, u, s.Now()); err != nil {
		writeStoreErr(w, err)
		return
	}
	log.Printf("job %s on %s: %s", id, hostID, u.Status)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) submitJob(w http.ResponseWriter, r *http.Request) {
	var spec api.JobSpec
	if !readJSON(w, r, &spec) {
		return
	}
	j, err := s.Store.SubmitJob(spec, s.Now())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, j)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Store.ListJobs())
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.Store.GetJob(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.Store.CancelJob(r.PathValue("id"), s.Now())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) listHosts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Store.ListHosts())
}

// ---------- helpers ----------

const maxBody = 1 << 20 // 1 MiB; log tails are capped at 64 KiB by the agent

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrForbidden):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, store.ErrBadRequest):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrInvalidState):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "internal error")
		log.Printf("error: %v", err)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) { r.code = code; r.ResponseWriter.WriteHeader(code) }

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		next.ServeHTTP(rec, r)
		// heartbeats and idle polls are too frequent to log
		if r.URL.Path == "/v1/agent/heartbeat" || (r.URL.Path == "/v1/agent/jobs/next" && rec.code == http.StatusNoContent) {
			return
		}
		log.Printf("%s %s %d", r.Method, r.URL.Path, rec.code)
	})
}
