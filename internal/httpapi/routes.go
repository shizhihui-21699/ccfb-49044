package httpapi

import (
	"net/http"
	"strconv"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/service"
)

func (h *Handler) configureStudy(w http.ResponseWriter, r *http.Request) {
	var st domain.Study
	if err := decode(r, &st); err != nil {
		writeError(w, err)
		return
	}
	if err := h.svc.ConfigureStudy(r.Context(), &st, actor(r)); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "configured", "study": st.Code})
}

func (h *Handler) screen(w http.ResponseWriter, r *http.Request) {
	var req service.ScreenRequest
	if err := decode(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.Actor = actor(r)
	sub, err := h.svc.ScreenSubject(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sub)
}

func (h *Handler) enroll(w http.ResponseWriter, r *http.Request) {
	var req service.EnrollRequest
	if err := decode(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.Actor = actor(r)
	res, err := h.svc.Enroll(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusCreated
	if res.IdempotentReplay {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (h *Handler) getSubject(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.GetSubject(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) dueVisits(w http.ResponseWriter, r *http.Request) {
	onDate := r.URL.Query().Get("on_date")
	res, err := h.svc.ListDueVisits(r.Context(), r.PathValue("id"), onDate)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"due_visits": res})
}

func (h *Handler) dispense(w http.ResponseWriter, r *http.Request) {
	var req service.DispenseRequest
	if err := decode(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.Actor = actor(r)
	res, err := h.svc.Dispense(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (h *Handler) returnKit(w http.ResponseWriter, r *http.Request) {
	var req service.ReturnRequest
	if err := decode(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.Actor = actor(r)
	res, err := h.svc.Return(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) unblind(w http.ResponseWriter, r *http.Request) {
	var req service.UnblindRequest
	if err := decode(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.Actor = actor(r)
	res, err := h.svc.EmergencyUnblind(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) receiveKits(w http.ResponseWriter, r *http.Request) {
	var req service.ReceiveKitsRequest
	if err := decode(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.Actor = actor(r)
	n, err := h.svc.ReceiveKits(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"received": n, "site": req.SiteCode})
}

func (h *Handler) reconcile(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Reconcile(r.Context(), r.PathValue("siteCode"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) kitTrail(w http.ResponseWriter, r *http.Request) {
	trail, err := h.svc.KitTrail(r.Context(), r.PathValue("kitNo"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kit_no": r.PathValue("kitNo"), "trail": trail})
}

func (h *Handler) balance(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.BalanceReport(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"strata": res})
}

func (h *Handler) audit(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	res, err := h.svc.AuditTrail(r.Context(), limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": res})
}

func (h *Handler) listUnblindings(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Unblindings(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"unblindings": res})
}
