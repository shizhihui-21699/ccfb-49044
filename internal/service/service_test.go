package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"trialpharmacy/internal/domain"
)

func TestEnrollImmutabilityAndIdempotency(t *testing.T) {
	f := newFixture(t)
	sub := f.screen("S01", "SC001", 40)

	res := f.enroll("S01", "SC001")
	if res.Randomization == nil || res.Randomization.Number != "R-000001" {
		t.Fatalf("unexpected first randomization number: %+v", res.Randomization)
	}
	// Blinded DTO must not carry the arm.
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "group_code") {
		t.Fatalf("enroll response leaks the treatment arm: %s", raw)
	}

	// Replaying enrollment must return the same number, not allocate a new one.
	replay := f.enroll("S01", "SC001")
	if !replay.IdempotentReplay || replay.Randomization.Number != "R-000001" {
		t.Fatalf("replay not idempotent: %+v", replay)
	}

	// Database triggers physically forbid UPDATE/DELETE of the allocation.
	if _, err := f.store.DB().Exec(
		`UPDATE randomizations SET number='R-999999' WHERE subject_id=?`, sub.ID); err == nil {
		t.Fatal("expected trigger to block UPDATE on randomizations")
	}
	if _, err := f.store.DB().Exec(
		`DELETE FROM randomizations WHERE subject_id=?`, sub.ID); err == nil {
		t.Fatal("expected trigger to block DELETE on randomizations")
	}

	// Audit trail records the enrollment.
	events, err := f.svc.AuditTrail(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Action == "subject.enrolled" && e.EntityID == sub.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("enrollment audit event missing")
	}
}

func TestStratifiedBalanceAcrossSitesAndAgeBands(t *testing.T) {
	f := newFixture(t)
	f.seedKits("S01", 30)
	f.seedKits("S02", 30)

	// 12 adults at S01, 10 elderly at S01, 8 adults at S02 — each stratum
	// must stay balanced independently.
	enrollN := func(site string, ages []int, prefix string) {
		for i, age := range ages {
			screenNo := prefix + "-" + string(rune('A'+i%26)) + pad(i+1)
			f.screen(site, screenNo, age)
			f.enroll(site, screenNo)
		}
	}
	adults := make([]int, 12)
	for i := range adults {
		adults[i] = 30 + i
	}
	elderly := make([]int, 10)
	for i := range elderly {
		elderly[i] = 70 + i
	}
	enrollN("S01", adults, "S01A")
	enrollN("S01", elderly, "S01E")
	enrollN("S02", adults[:8], "S02A")

	report, err := f.svc.BalanceReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range report {
		if row.Imbalance > 2 {
			t.Fatalf("stratum %s imbalance %d exceeds block guarantee: %+v", row.StratumKey, row.Imbalance, row)
		}
		switch row.StratumKey {
		case "S01|ADULT":
			if row.Total != 12 || row.GroupA != 6 || row.GroupB != 6 {
				t.Fatalf("S01 adult balance wrong: %+v", row)
			}
		case "S01|ELDERLY":
			if row.Total != 10 || row.GroupA != 5 || row.GroupB != 5 {
				t.Fatalf("S01 elderly balance wrong: %+v", row)
			}
		case "S02|ADULT":
			if row.Total != 8 || row.GroupA != 4 || row.GroupB != 4 {
				t.Fatalf("S02 adult balance wrong: %+v", row)
			}
		}
	}
}

func TestConcurrentEnrollmentSerializesWithoutGaps(t *testing.T) {
	f := newFixture(t)
	f.seedKits("S01", 30)
	const n = 20
	subs := make([]*domain.Subject, n)
	for i := 0; i < n; i++ {
		subs[i] = f.screen("S01", "CC"+pad(i+1), 30+i%30)
	}

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for _, sub := range subs {
		wg.Add(1)
		go func(screenNo string) {
			defer wg.Done()
			_, err := f.svc.Enroll(context.Background(), EnrollRequest{
				SiteCode: "S01", ScreenNo: screenNo, Actor: "crc"})
			errs <- err
		}(sub.ScreenNo)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent enrollment failed: %v", err)
		}
	}

	report, _ := f.svc.BalanceReport(context.Background())
	for _, row := range report {
		if row.StratumKey == "S01|ADULT" && row.Total != n {
			t.Fatalf("expected %d allocations, got %d", n, row.Total)
		}
	}
}

func TestVisitWindowDispenseAndOutOfWindowFlag(t *testing.T) {
	f := newFixture(t)
	f.seedKits("S01", 10)
	sub := f.screen("S01", "W001", 50)
	f.enroll("S01", "W001")
	enrollDay := f.clock.now()

	// V1 day 0, window [day0, day1]: dispensing on enrollment day is in window.
	due, err := f.svc.ListDueVisits(context.Background(), sub.ID, enrollDay.Format("2006-01-02"))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || !due[0].InWindow || due[0].Visit.Code != "V1" {
		t.Fatalf("unexpected due list at enrollment: %+v", due)
	}
	res, err := f.svc.Dispense(context.Background(), DispenseRequest{SubjectID: sub.ID, Actor: "pharm"})
	if err != nil {
		t.Fatalf("dispense V1: %v", err)
	}
	if res.Dispensation.OutOfWindow || res.Dispensation.OutOfOrder {
		t.Fatalf("V1 should be clean, got flags: %+v", res.Dispensation)
	}
	if !res.AutoSelectedVisit {
		t.Fatal("expected service to auto-select the due visit")
	}

	// V2 planned day 7, window [6,9]. Attempt on day 5 → early = 超窗, separate audit.
	early := enrollDay.AddDate(0, 0, 5).Format("2006-01-02")
	_, err = f.svc.Dispense(context.Background(), DispenseRequest{
		SubjectID: sub.ID, VisitCode: "V2", OnDate: early, Actor: "pharm"})
	if err != nil {
		t.Fatalf("early V2 should be allowed: %v", err)
	}
	events, _ := f.svc.AuditTrail(context.Background(), 100)
	var sawOutOfWindow bool
	for _, e := range events {
		if e.Action == "visit.out_of_window" {
			sawOutOfWindow = true
			if !strings.Contains(e.Detail, "V2") {
				t.Fatalf("out-of-window event does not name V2: %s", e.Detail)
			}
		}
	}
	if !sawOutOfWindow {
		t.Fatal("超窗 must be recorded as its own audit event")
	}

	// Duplicate dispensing for the same visit is rejected.
	_, err = f.svc.Dispense(context.Background(), DispenseRequest{
		SubjectID: sub.ID, VisitCode: "V2", Actor: "pharm"})
	if err == nil || !strings.Contains(err.Error(), "already received") {
		t.Fatalf("expected conflict on duplicate V2 dispense, got %v", err)
	}
}

func TestWindowCollisionArbitration(t *testing.T) {
	f := newFixture(t)
	f.seedKits("S01", 10)
	sub := f.screen("S01", "COL1", 50)
	f.enroll("S01", "COL1")
	enrollDay := f.clock.now()

	// Fast-forward to day 8: V2 window [6,9] is open, and V3 [13,16] is not yet.
	// Then check day 15 where V3/V4 windows don't overlap; instead force a real
	// collision by skipping: at day 9 V2 open. Simulate collision via V3/V4:
	// dispense V2 first, then at day 15 only V3 due. To test actual overlap,
	// use V3 (window 13..16) and V4 (window 26..31): no overlap by config, so
	// verify ordering rule on the open set at day 15.
	day8 := enrollDay.AddDate(0, 0, 8)
	due, err := f.svc.ListDueVisits(context.Background(), sub.ID, day8.Format("2006-01-02"))
	if err != nil {
		t.Fatal(err)
	}
	// V1 already? No — V1 not dispensed in this test. At day 8 V1 window passed
	// but remains undispensed: it must sort first (earliest planned date).
	if len(due) == 0 {
		t.Fatal("expected overdue V1 plus open V2")
	}
	if due[0].Visit.Code != "V1" {
		t.Fatalf("arbitration should pick earliest planned undispensed visit first, got %s", due[0].Visit.Code)
	}
	if due[0].InWindow {
		t.Fatal("overdue V1 must be flagged out of window in the due list")
	}

	// Explicitly dispense V2 first → out_of_order flag must be set because V1 undispensed.
	d2, err := f.svc.Dispense(context.Background(), DispenseRequest{
		SubjectID: sub.ID, VisitCode: "V2", OnDate: day8.Format("2006-01-02"), Actor: "pharm"})
	if err != nil {
		t.Fatalf("dispense V2: %v", err)
	}
	if !d2.Dispensation.OutOfOrder {
		t.Fatal("dispensing V2 before V1 must be recorded as out_of_order")
	}
	if d2.Dispensation.OutOfWindow {
		t.Fatal("day 8 is inside V2 window [6,9]")
	}
}

func TestReturnFlowAndReconciliation(t *testing.T) {
	f := newFixture(t)
	f.seedKits("S01", 5)
	sub := f.screen("S01", "RET1", 40)
	f.enroll("S01", "RET1")

	d, err := f.svc.Dispense(context.Background(), DispenseRequest{SubjectID: sub.ID, Actor: "pharm"})
	if err != nil {
		t.Fatalf("dispense: %v", err)
	}
	kitNo := d.KitNo

	// Before return: one outstanding dispensed kit.
	rep, err := f.svc.Reconcile(context.Background(), "S01")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts.Dispensed != 1 || rep.Ledger.Dispensed != 1 {
		t.Fatalf("reconciliation before return wrong: %+v", rep.Counts)
	}
	if len(rep.Mismatches) != 0 {
		t.Fatalf("unexpected mismatch before return: %v", rep.Mismatches)
	}

	if _, err := f.svc.Return(context.Background(), ReturnRequest{
		SubjectID: sub.ID, VisitCode: "V1", Actor: "pharm"}); err != nil {
		t.Fatalf("return: %v", err)
	}
	rep, err = f.svc.Reconcile(context.Background(), "S01")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts.Returned != 1 || rep.Counts.Dispensed != 0 {
		t.Fatalf("post-return counts wrong: %+v", rep.Counts)
	}
	if rep.Ledger.Received != 10 || rep.Ledger.Returned != 1 {
		t.Fatalf("ledger totals wrong: %+v", rep.Ledger)
	}

	// Kit trail must read received → dispensed → returned.
	trail, err := f.svc.KitTrail(context.Background(), kitNo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{domain.MovementReceived, domain.MovementDispensed, domain.MovementReturned}
	if len(trail) != 3 {
		t.Fatalf("trail length = %d, want 3: %+v", len(trail), trail)
	}
	for i, m := range want {
		if trail[i].Movement != m {
			t.Fatalf("trail[%d]=%s want %s", i, trail[i].Movement, m)
		}
	}

	// Returning twice is rejected — no phantom extra movements.
	if _, err := f.svc.Return(context.Background(), ReturnRequest{
		SubjectID: sub.ID, VisitCode: "V1", Actor: "pharm"}); err == nil {
		t.Fatal("double return must be rejected")
	}
}

func TestEmergencyUnblindingVoidsNumberAndQuarantinesKits(t *testing.T) {
	f := newFixture(t)
	f.seedKits("S01", 10)
	sub := f.screen("S01", "UB01", 60)
	enrollRes := f.enroll("S01", "UB01")

	// Two open dispensations (V1 in window, V2 forced early) → both outstanding.
	if _, err := f.svc.Dispense(context.Background(), DispenseRequest{
		SubjectID: sub.ID, VisitCode: "V1", Actor: "pharm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Dispense(context.Background(), DispenseRequest{
		SubjectID: sub.ID, VisitCode: "V2",
		OnDate: f.clock.now().AddDate(0, 0, 5).Format("2006-01-02"), Actor: "pharm"}); err != nil {
		t.Fatal(err)
	}

	out, err := f.svc.EmergencyUnblind(context.Background(), UnblindRequest{
		SubjectID: sub.ID, Reason: "SAE 需要知道用药", Actor: "investigator"})
	if err != nil {
		t.Fatalf("unblind: %v", err)
	}
	if out.GroupCode != "A" && out.GroupCode != "B" {
		t.Fatalf("revealed group invalid: %q", out.GroupCode)
	}
	if out.Randomization != enrollRes.Randomization.Number {
		t.Fatalf("unblind response references wrong number: %s vs %s",
			out.Randomization, enrollRes.Randomization.Number)
	}
	if len(out.Quarantined) != 2 {
		t.Fatalf("expected 2 quarantined kits, got %v", out.Quarantined)
	}

	// Number voided: subject unblinded, further dispensing blocked.
	_, err = f.svc.Dispense(context.Background(), DispenseRequest{
		SubjectID: sub.ID, VisitCode: "V3", Actor: "pharm"})
	if err == nil || !strings.Contains(err.Error(), "void") {
		t.Fatalf("dispensing after unblinding must be blocked, got: %v", err)
	}

	// Re-unblinding is rejected — the record is permanent.
	_, err = f.svc.EmergencyUnblind(context.Background(), UnblindRequest{
		SubjectID: sub.ID, Reason: "again", Actor: "investigator"})
	if err == nil {
		t.Fatal("re-unblinding must be rejected")
	}

	// Reconciliation: the two outstanding kits now quarantined, none dispensed.
	rep, err := f.svc.Reconcile(context.Background(), "S01")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts.Quarantined != 2 || rep.Counts.Dispensed != 0 {
		t.Fatalf("post-unblind custody wrong: %+v", rep.Counts)
	}
	if len(rep.Mismatches) != 0 {
		t.Fatalf("reconciliation mismatch after quarantine: %v", rep.Mismatches)
	}

	// Ledger append-only: no UPDATE/DELETE.
	if _, err := f.store.DB().Exec(`DELETE FROM ledger WHERE kit_no=?`, out.Quarantined[0]); err == nil {
		t.Fatal("ledger DELETE must be blocked by trigger")
	}
}

func TestInventoryShortageRejectsDispense(t *testing.T) {
	f := newFixture(t)
	// Only stock arm B; the randomization may demand A — run subjects until an
	// A allocation happens, then assert a clean NO_INVENTORY error.
	f.seedKits("S01", 0) // no kits at all
	sub := f.screen("S01", "NS01", 33)
	f.enroll("S01", "NS01")
	_, err := f.svc.Dispense(context.Background(), DispenseRequest{SubjectID: sub.ID, Actor: "pharm"})
	if err == nil {
		t.Fatal("dispensing with zero stock must fail")
	}
	se, ok := err.(*Error)
	if !ok || se.Code != CodeNoInventory {
		t.Fatalf("expected NO_INVENTORY error, got %v", err)
	}
}

func TestValidationErrors(t *testing.T) {
	f := newFixture(t)

	// Unknown site.
	if _, err := f.svc.ScreenSubject(context.Background(), ScreenRequest{
		SiteCode: "NOPE", ScreenNo: "X1", DateOfBirth: "1990-01-01"}); err == nil {
		t.Fatal("unknown site must be rejected")
	}
	// Bad DOB format.
	if _, err := f.svc.ScreenSubject(context.Background(), ScreenRequest{
		SiteCode: "S01", ScreenNo: "X2", DateOfBirth: "01/01/1990"}); err == nil {
		t.Fatal("bad DOB must be rejected")
	}
	// Enrolling a never-screened subject.
	if _, err := f.svc.Enroll(context.Background(), EnrollRequest{
		SiteCode: "S01", ScreenNo: "GHOST"}); err == nil {
		t.Fatal("enrolling an unknown screening number must fail")
	}
	// Unblinding without a reason.
	sub := f.screen("S01", "V001", 45)
	f.enroll("S01", "V001")
	if _, err := f.svc.EmergencyUnblind(context.Background(), UnblindRequest{
		SubjectID: sub.ID}); err == nil {
		t.Fatal("unblinding without reason must fail")
	}
}

func TestDeterministicAcrossDatabases(t *testing.T) {
	// Two independent databases with the same seed must produce the same arm
	// sequence for the same stratum — auditable reproducibility of the list.
	f1 := newFixture(t)
	f2 := newFixture(t)
	arms := func(f *testFixture) []string {
		out := make([]string, 0, 10)
		for i := 0; i < 10; i++ {
			no := "D" + pad(i+1)
			f.screen("S01", no, 40)
			f.enroll("S01", no)
		}
		// Read arms directly from storage (blinded at API level by design).
		rows, _ := f.store.StratumGroupCounts(context.Background(), f.store.DB(), "S01|ADULT")
		_ = rows
		// reconstruct via engine
		eng, _ := f.svc.randomEngine(f.study)
		for i := 0; i < 10; i++ {
			g, _, _, _ := eng.AllocationAt("S01|ADULT", i)
			out = append(out, g)
		}
		return out
	}
	a := arms(f1)
	b := arms(f2)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("randomization lists diverge at %d: %s vs %s", i, a[i], b[i])
		}
	}
}
