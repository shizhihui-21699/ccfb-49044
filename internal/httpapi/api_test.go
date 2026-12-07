package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/service"
	"trialpharmacy/internal/storage"
)

func newTestServer(t *testing.T) (http.Handler, *service.Service) {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	svc := service.New(store, "STUDY-X", func() time.Time {
		return time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	})
	st := &domain.Study{
		Code: "STUDY-X", Name: "API 试验", Seed: "api-seed", BlockSizes: []int{2, 4},
		Groups:   []domain.Group{{Code: "A", Name: "试验药"}, {Code: "B", Name: "对照药"}},
		AgeBands: []domain.AgeBand{{Code: "ADULT", Name: "成人", Min: 18, Max: 64}},
		Sites:    []domain.Site{{Code: "S01", Name: "中心一"}},
		Visits:   []domain.Visit{{Seq: 1, Code: "V1", Name: "基线", Day: 0, WindowBefore: 0, WindowAfter: 2}},
	}
	if err := svc.ConfigureStudy(t.Context(), st, "admin"); err != nil {
		t.Fatal(err)
	}
	return New(svc), svc
}

func do(t *testing.T, h http.Handler, method, path string, body any, actor string) (int, map[string]any) {
	t.Helper()
	var r *http.Request
	if body != nil {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	if actor != "" {
		r.Header.Set("X-Actor", actor)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("response not JSON: %s", w.Body.String())
		}
	}
	return w.Code, out
}

func TestEndToEndEnrollDispenseReturnReconcile(t *testing.T) {
	h, _ := newTestServer(t)

	// Health.
	if code, body := do(t, h, "GET", "/healthz", nil, ""); code != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("health: %d %v", code, body)
	}

	// Stock: 2 kits per arm.
	code, _ := do(t, h, "POST", "/kits/receive", map[string]any{
		"site_code": "S01", "kit_nos": []string{"K-A1", "K-A2"}, "group_code": "A",
	}, "supply")
	if code != http.StatusCreated {
		t.Fatalf("receive A: status %d", code)
	}
	code, _ = do(t, h, "POST", "/kits/receive", map[string]any{
		"site_code": "S01", "kit_nos": []string{"K-B1", "K-B2"}, "group_code": "B",
	}, "supply")
	if code != http.StatusCreated {
		t.Fatalf("receive B: status %d", code)
	}

	// Screen + enroll.
	code, subBody := do(t, h, "POST", "/subjects/screen", map[string]any{
		"site_code": "S01", "screen_no": "SC-1", "initials": "ZS",
		"date_of_birth": "1986-03-01",
	}, "crc")
	if code != http.StatusCreated {
		t.Fatalf("screen: %d %v", code, subBody)
	}
	subjectID, _ := subBody["id"].(string)

	code, enrBody := do(t, h, "POST", "/subjects/enroll", map[string]any{
		"site_code": "S01", "screen_no": "SC-1",
	}, "crc")
	if code != http.StatusCreated {
		t.Fatalf("enroll: %d %v", code, enrBody)
	}
	raw, _ := json.Marshal(enrBody)
	if strings.Contains(string(raw), "group_code") {
		t.Fatalf("enroll response must not reveal the arm: %s", raw)
	}
	randNo, _ := enrBody["randomization"].(map[string]any)["number"].(string)
	if !strings.HasPrefix(randNo, "R-") {
		t.Fatalf("bad randomization number: %v", enrBody)
	}

	// Idempotent replay: same request again → 200, same number.
	code, replay := do(t, h, "POST", "/subjects/enroll", map[string]any{
		"site_code": "S01", "screen_no": "SC-1",
	}, "crc")
	if code != http.StatusOK {
		t.Fatalf("replay should be 200, got %d", code)
	}
	if replay["randomization"].(map[string]any)["number"] != randNo {
		t.Fatal("replay returned a different randomization number")
	}

	// Due visits.
	code, dueBody := do(t, h, "GET", "/subjects/"+subjectID+"/due-visits", nil, "pharm")
	if code != http.StatusOK || len(dueBody["due_visits"].([]any)) != 1 {
		t.Fatalf("due visits: %d %v", code, dueBody)
	}

	// Dispense (auto-select visit).
	code, dispBody := do(t, h, "POST", "/dispensations", map[string]any{
		"subject_id": subjectID,
	}, "pharm")
	if code != http.StatusCreated {
		t.Fatalf("dispense: %d %v", code, dispBody)
	}
	kitNo, _ := dispBody["kit_no"].(string)
	if kitNo == "" {
		t.Fatal("dispense response missing kit_no")
	}

	// Reconciliation before return: one dispensed, ledger consistent.
	code, recBody := do(t, h, "GET", "/sites/S01/reconciliation", nil, "qa")
	if code != http.StatusOK {
		t.Fatalf("reconcile: %d", code)
	}
	counts := recBody["counts"].(map[string]any)
	if counts["dispensed"].(float64) != 1 || counts["total"].(float64) != 4 {
		t.Fatalf("unexpected counts: %v", counts)
	}
	if mm, ok := recBody["mismatches"].([]any); ok && len(mm) != 0 {
		t.Fatalf("reconciliation mismatch: %v", mm)
	}

	// Return.
	code, retBody := do(t, h, "POST", "/returns", map[string]any{
		"subject_id": subjectID, "visit_code": "V1",
	}, "pharm")
	if code != http.StatusOK {
		t.Fatalf("return: %d %v", code, retBody)
	}

	// Kit trail has three movements.
	code, trailBody := do(t, h, "GET", "/kits/"+kitNo+"/trail", nil, "qa")
	if code != http.StatusOK {
		t.Fatalf("trail: %d", code)
	}
	if len(trailBody["trail"].([]any)) != 3 {
		t.Fatalf("expected 3 trail movements, got %v", trailBody["trail"])
	}
}

func TestEmergencyUnblindingFlowOverHTTP(t *testing.T) {
	h, _ := newTestServer(t)
	do(t, h, "POST", "/kits/receive", map[string]any{
		"site_code": "S01", "kit_nos": []string{"K-A1"}, "group_code": "A",
	}, "supply")
	_, subBody := do(t, h, "POST", "/subjects/screen", map[string]any{
		"site_code": "S01", "screen_no": "SC-9", "date_of_birth": "1990-01-01",
	}, "crc")
	subjectID, _ := subBody["id"].(string)
	do(t, h, "POST", "/subjects/enroll", map[string]any{
		"site_code": "S01", "screen_no": "SC-9",
	}, "crc")
	do(t, h, "POST", "/dispensations", map[string]any{"subject_id": subjectID}, "pharm")

	// Missing reason → 400.
	code, _ := do(t, h, "POST", "/emergency-unblinding", map[string]any{
		"subject_id": subjectID,
	}, "investigator")
	if code != http.StatusBadRequest {
		t.Fatalf("unblind without reason should be 400, got %d", code)
	}

	code, body := do(t, h, "POST", "/emergency-unblinding", map[string]any{
		"subject_id": subjectID, "reason": "SAE",
	}, "investigator")
	if code != http.StatusOK {
		t.Fatalf("unblind: %d %v", code, body)
	}
	if body["group_code"] != "A" && body["group_code"] != "B" {
		t.Fatalf("unblind must reveal the arm: %v", body)
	}
	if len(body["quarantined_kits"].([]any)) != 1 {
		t.Fatalf("expected 1 quarantined kit: %v", body)
	}

	// Subsequent dispense blocked.
	code, _ = do(t, h, "POST", "/dispensations", map[string]any{
		"subject_id": subjectID, "visit_code": "V1",
	}, "pharm")
	if code != http.StatusConflict {
		t.Fatalf("post-unblind dispense should be 409, got %d", code)
	}
}

func TestValidationErrorShape(t *testing.T) {
	h, _ := newTestServer(t)
	code, body := do(t, h, "POST", "/subjects/screen", map[string]any{
		"site_code": "UNKNOWN", "screen_no": "X", "date_of_birth": "1990-01-01",
	}, "crc")
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", code)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok || errObj["code"] != service.CodeValidation {
		t.Fatalf("malformed error envelope: %v", body)
	}
}
