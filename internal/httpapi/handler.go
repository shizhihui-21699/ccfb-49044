// Package httpapi exposes the pharmacy service over a small JSON HTTP API.
// It uses only the standard library; every mutating request carries an
// X-Actor header for the audit trail.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"trialpharmacy/internal/service"
)

// Handler wires service methods to routes.
type Handler struct {
	svc *service.Service
	mux *http.ServeMux
}

// New builds the routed handler.
func New(svc *service.Service) http.Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	h.routes()
	return h.recoverPanic(h.mux)
}

func (h *Handler) routes() {
	m := h.mux
	m.HandleFunc("GET /healthz", h.health)

	m.HandleFunc("PUT /admin/study", h.configureStudy)

	m.HandleFunc("POST /kits/receive", h.receiveKits)
	m.HandleFunc("GET /sites/{siteCode}/reconciliation", h.reconcile)
	m.HandleFunc("GET /kits/{kitNo}/trail", h.kitTrail)

	m.HandleFunc("POST /subjects/screen", h.screen)
	m.HandleFunc("POST /subjects/enroll", h.enroll)
	m.HandleFunc("GET /subjects/{id}", h.getSubject)
	m.HandleFunc("GET /subjects/{id}/due-visits", h.dueVisits)

	m.HandleFunc("POST /dispensations", h.dispense)
	m.HandleFunc("POST /returns", h.returnKit)

	m.HandleFunc("POST /emergency-unblinding", h.unblind)
	m.HandleFunc("GET /admin/unblindings", h.listUnblindings)

	m.HandleFunc("GET /reports/balance", h.balance)
	m.HandleFunc("GET /admin/audit", h.audit)
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// actor pulls the audited caller identity.
func actor(r *http.Request) string {
	if a := r.Header.Get("X-Actor"); a != "" {
		return a
	}
	return "anonymous"
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &service.Error{Status: http.StatusBadRequest, Code: service.CodeValidation,
			Message: "invalid JSON body: " + err.Error()}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var se *service.Error
	if errors.As(err, &se) {
		writeJSON(w, se.Status, map[string]any{"error": map[string]string{
			"code": se.Code, "message": se.Message,
		}})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{
		"code": "INTERNAL", "message": err.Error(),
	}})
}

func (h *Handler) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{
					"code": "PANIC", "message": "internal error",
				}})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
