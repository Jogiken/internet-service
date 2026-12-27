package controller

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"jogiken.com/internet/pba-manager/internal/api"
)

// maxBodyBytes bounds request bodies accepted by the controller API (§8:
// "body 上限（例 64KiB）").
const maxBodyBytes = 4 * 1024 * 1024

// NewServer builds an *http.Server for the controller API with the
// read/write/idle timeouts required by §8.
func NewServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
}

// Handler builds the controller's HTTP API. /v1/* requires a bearer token;
// /metrics does not (metrics are only reachable via the loopback-only
// publish described in §3, same as today).
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/allocate", c.authenticated(c.handleAllocate))
	mux.HandleFunc("/v1/release", c.authenticated(c.handleRelease))
	mux.HandleFunc("/v1/reconcile", c.authenticated(c.handleReconcile))
	mux.HandleFunc("/v1/leases", c.authenticated(c.handleListLeases))
	mux.Handle("/metrics", promhttp.Handler())
	return mux
}

func (c *Controller) authenticated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, prefix) {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		presented := strings.TrimPrefix(auth, prefix)
		if subtle.ConstantTimeCompare([]byte(presented), []byte(c.token)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		next(w, r)
	}
}

func (c *Controller) handleAllocate(w http.ResponseWriter, r *http.Request) {
	if !requireJSONPost(w, r) {
		return
	}
	var req api.AllocateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	lease, err := c.Allocate(r.Context(), req)
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.AllocateResponse{Lease: lease})
}

func (c *Controller) handleRelease(w http.ResponseWriter, r *http.Request) {
	if !requireJSONPost(w, r) {
		return
	}
	var req api.ReleaseRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := c.Release(r.Context(), req); err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (c *Controller) handleReconcile(w http.ResponseWriter, r *http.Request) {
	if !requireJSONPost(w, r) {
		return
	}
	var req api.ReconcileRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	leases, err := c.Reconcile(r.Context(), req.ActiveSAs)
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.LeasesResponse{Leases: leases})
}

func (c *Controller) handleListLeases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	leases, err := c.ListLeases(r.Context())
	if err != nil {
		writeControllerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.LeasesResponse{Leases: leases})
}

// ---------- helpers ----------

func requireJSONPost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	ct := r.Header.Get("Content-Type")
	if ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
			return false
		}
	}
	return true
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out interface{}) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "request body must contain exactly one JSON value")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("WARNING: controller: write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, api.ErrorResponse{Error: msg})
}

func writeControllerError(w http.ResponseWriter, err error) {
	var verr *ValidationError
	switch {
	case errors.As(err, &verr):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrAllocationInProgress), errors.Is(err, ErrLeaseIdentityMismatch):
		writeError(w, http.StatusConflict, err.Error())
	default:
		log.Printf("ERROR: controller: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
