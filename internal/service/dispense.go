package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/id"
	"trialpharmacy/internal/storage"
)

// DueVisit describes a visit currently within (or past) its window for a
// subject — the response used by pharmacy staff to decide what to dispense.
type DueVisit struct {
	Visit       domain.Visit `json:"visit"`
	PlannedDate string       `json:"planned_date"`
	WindowStart string       `json:"window_start"`
	WindowEnd   string       `json:"window_end"`
	InWindow    bool         `json:"in_window"`
	Dispensed   bool         `json:"dispensed"`
}

// DispenseRequest issues medication for one visit.
type DispenseRequest struct {
	SubjectID string `json:"subject_id"`
	VisitCode string `json:"visit_code"` // optional; empty → service picks the highest-priority due visit
	Actor     string `json:"actor"`
	OnDate    string `json:"on_date"` // optional override (YYYY-MM-DD), defaults to today
	Note      string `json:"note"`
}

// DispenseResult reports what was dispensed, including window flags.
type DispenseResult struct {
	Dispensation *domain.Dispensation `json:"dispensation"`
	KitNo        string               `json:"kit_no"`
	// GroupCode deliberately absent — blinded.
	AutoSelectedVisit bool `json:"auto_selected_visit,omitempty"`
}

// enrollmentDate returns day 0 for a subject.
func (s *Service) enrollmentDate(ctx context.Context, tx storage.DBTX, subjectID string) (time.Time, error) {
	sub, err := s.store.GetSubject(ctx, tx, subjectID)
	if err != nil {
		return time.Time{}, err
	}
	randRow, err := s.store.GetRandomizationBySubject(ctx, sub.ID)
	if err != nil {
		return time.Time{}, err
	}
	// created_at is stored as RFC3339 UTC.
	t, err := time.Parse(time.RFC3339, randRow.CreatedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("service: parse enrollment date: %w", err)
	}
	return startOfUTC(t), nil
}

// plannedDate computes the calendar date of a visit for a subject.
func plannedDate(enroll time.Time, v domain.Visit) time.Time {
	return enroll.AddDate(0, 0, v.Day)
}

// ListDueVisits returns visits whose window includes onDate, plus any
// not-yet-dispensed visits whose window has already passed, ordered by the
// arbitration rule (see sortDueVisits).
func (s *Service) ListDueVisits(ctx context.Context, subjectID, onDate string) ([]DueVisit, error) {
	on, err := resolveOnDate(onDate, s.now())
	if err != nil {
		return nil, err
	}
	on = startOfUTC(on)
	var out []DueVisit
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		var ierr error
		out, ierr = s.listDueVisitsTx(ctx, tx, subjectID, on)
		return ierr
	})
	return out, err
}

// startOfUTC truncates a time to midnight UTC so all window math compares
// calendar dates rather than instants with different clock times.
func startOfUTC(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// listDueVisitsTx is the transaction-local version, reusable inside other
// write transactions without nesting.
func (s *Service) listDueVisitsTx(ctx context.Context, tx storage.DBTX, subjectID string, on time.Time) ([]DueVisit, error) {
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	sub, err := s.requireEnrolled(ctx, tx, subjectID)
	if err != nil {
		return nil, err
	}
	if sub.Status == domain.SubjectUnblinded {
		return nil, newError(409, CodeBlindBroken, "subject %s has been emergency-unblinded; randomization number is void and dispensing is blocked", subjectID)
	}
	enroll, err := s.enrollmentDate(ctx, tx, subjectID)
	if err != nil {
		return nil, err
	}
	existing, err := s.store.ListDispensationsBySubject(ctx, tx, subjectID)
	if err != nil {
		return nil, err
	}
	done := map[string]bool{}
	for _, d := range existing {
		done[d.VisitCode] = true
	}
	var out []DueVisit
	for _, v := range st.Visits {
		planned := plannedDate(enroll, v)
		start := planned.AddDate(0, 0, -v.WindowBefore)
		end := planned.AddDate(0, 0, v.WindowAfter)
		// Include visits that are in-window now or whose window has passed
		// without dispensing (late/超窗 handling).
		if on.Before(start) {
			continue
		}
		out = append(out, DueVisit{
			Visit: v, PlannedDate: planned.Format("2006-01-02"),
			WindowStart: start.Format("2006-01-02"), WindowEnd: end.Format("2006-01-02"),
			InWindow: !on.Before(start) && !on.After(end), Dispensed: done[v.Code],
		})
	}
	sortDueVisits(out)
	return out, nil
}

// sortDueVisits implements the collision arbitration:
//  1. undispensed before dispensed;
//  2. earlier planned calendar day first;
//  3. on ties, lower visit seq first (protocol order).
func sortDueVisits(v []DueVisit) {
	sort.SliceStable(v, func(i, j int) bool {
		if v[i].Dispensed != v[j].Dispensed {
			return !v[i].Dispensed // false (undispensed) sorts first
		}
		if v[i].PlannedDate != v[j].PlannedDate {
			return v[i].PlannedDate < v[j].PlannedDate
		}
		return v[i].Visit.Seq < v[j].Visit.Seq
	})
}

// ChooseNextVisit applies the arbitration rule to pick the visit pharmacy
// should dispense next on onDate.
func (s *Service) ChooseNextVisit(ctx context.Context, subjectID, onDate string) (*DueVisit, error) {
	due, err := s.ListDueVisits(ctx, subjectID, onDate)
	if err != nil {
		return nil, err
	}
	for i := range due {
		if !due[i].Dispensed {
			return &due[i], nil
		}
	}
	return nil, errConflict("no undispensed visit is due for subject %s on %s", subjectID, onDate)
}

// Dispense issues a kit for a visit, enforcing window, order and inventory
// rules. Out-of-window dispensing is allowed but flagged and separately
// audited — the protocol deviation (超窗) is recorded as its own event.
func (s *Service) Dispense(ctx context.Context, req DispenseRequest) (*DispenseResult, error) {
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	on, err := resolveOnDate(req.OnDate, s.now())
	if err != nil {
		return nil, err
	}
	on = startOfUTC(on)
	onDateStr := on.Format("2006-01-02")

	result := &DispenseResult{}
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		sub, err := s.requireEnrolled(ctx, tx, req.SubjectID)
		if err != nil {
			return err
		}
		if sub.Status == domain.SubjectUnblinded {
			return newError(409, CodeBlindBroken,
				"subject %s is unblinded; number %s is void, no further dispensing", sub.ID, randNumberSafe(ctx, s, sub.ID))
		}
		randRow, err := s.store.GetRandomizationBySubject(ctx, sub.ID)
		if err != nil {
			return err
		}
		enroll, err := s.enrollmentDate(ctx, tx, sub.ID)
		if err != nil {
			return err
		}

		// Choose visit: explicit, or arbitration rule when windows overlap.
		var visit *domain.Visit
		autoSelected := false
		if req.VisitCode == "" {
			due, derr := s.listDueVisitsTx(ctx, tx, sub.ID, on)
			if derr != nil {
				return derr
			}
			for i := range due {
				if !due[i].Dispensed {
					visit = &due[i].Visit
					break
				}
			}
			if visit == nil {
				return errConflict("no undispensed visit is due for subject %s on %s", sub.ID, onDateStr)
			}
			autoSelected = true
		} else {
			visit, err = findVisit(st, req.VisitCode)
			if err != nil {
				return err
			}
		}

		// One dispensation per visit (UNIQUE constraint is the hard guard).
		if existing, gerr := s.store.GetDispensation(ctx, tx, sub.ID, visit.Code); gerr == nil {
			return errConflict("subject %s already received medication for visit %s (kit %s, status %s)",
				sub.ID, visit.Code, existing.KitNo, existing.Status)
		} else if gerr != storage.ErrNotFound {
			return gerr
		}

		planned := plannedDate(enroll, *visit)
		start := planned.AddDate(0, 0, -visit.WindowBefore)
		end := planned.AddDate(0, 0, visit.WindowAfter)
		inWindow := !on.Before(start) && !on.After(end)
		outOfWindow := !inWindow
		// Out-of-order: an earlier protocol visit has no dispensation yet.
		outOfOrder, err := s.isOutOfOrder(ctx, tx, st, sub.ID, *visit)
		if err != nil {
			return err
		}

		// Kit allocation: same arm as the randomization, from the subject's
		// own center, oldest in-stock first.
		kit, err := s.store.FindAvailableKit(ctx, tx, sub.SiteCode, randRow.GroupCode)
		if err != nil {
			return errNoInventory("no in-stock kit available at site %q for subject %s (arm concealed)",
				sub.SiteCode, sub.ID)
		}
		if err := s.store.UpdateKitStatus(ctx, tx, kit.KitNo, domain.KitDispensed); err != nil {
			return err
		}

		d := &domain.Dispensation{
			ID: id.New(), SubjectID: sub.ID, VisitCode: visit.Code, VisitSeq: visit.Seq,
			KitNo: kit.KitNo, PlannedDate: planned.Format("2006-01-02"),
			DispensedAt: onDateStr, OutOfWindow: outOfWindow, OutOfOrder: outOfOrder,
			Status: domain.KitDispensed, Actor: actorOrSystem(req.Actor),
		}
		if err := s.store.InsertDispensation(ctx, tx, d); err != nil {
			return err
		}
		if err := s.store.InsertLedger(ctx, tx, &domain.LedgerEntry{
			ID: id.New(), SiteCode: sub.SiteCode, KitNo: kit.KitNo, Movement: domain.MovementDispensed,
			SubjectID: sub.ID, VisitCode: visit.Code, OccurredAt: onDateStr,
			Actor: actorOrSystem(req.Actor), Note: req.Note,
		}); err != nil {
			return err
		}

		auditDetail := fmt.Sprintf("kit=%s visit=%s planned=%s in_window=%t out_of_order=%t",
			kit.KitNo, visit.Code, d.PlannedDate, inWindow, outOfOrder)
		if err := s.audit(ctx, tx, req.Actor, "drug.dispensed", "dispensation", d.ID, auditDetail); err != nil {
			return err
		}
		if outOfWindow {
			// 超窗单独记一笔: a distinct audit event for the protocol deviation.
			if err := s.audit(ctx, tx, req.Actor, "visit.out_of_window", "dispensation", d.ID,
				fmt.Sprintf("visit=%s window=[%s..%s] dispensed_on=%s", visit.Code,
					start.Format("2006-01-02"), end.Format("2006-01-02"), onDateStr)); err != nil {
				return err
			}
		}
		if outOfOrder {
			if err := s.audit(ctx, tx, req.Actor, "visit.out_of_order", "dispensation", d.ID,
				fmt.Sprintf("visit=%s seq=%d dispensed before an earlier visit", visit.Code, visit.Seq)); err != nil {
				return err
			}
		}

		result.Dispensation = d
		result.KitNo = kit.KitNo
		result.AutoSelectedVisit = autoSelected
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// isOutOfOrder is true when an earlier-sequence visit has no dispensation.
func (s *Service) isOutOfOrder(ctx context.Context, tx storage.DBTX, st *domain.Study, subjectID string, visit domain.Visit) (bool, error) {
	existing, err := s.store.ListDispensationsBySubject(ctx, tx, subjectID)
	if err != nil {
		return false, err
	}
	done := map[string]bool{}
	for _, d := range existing {
		done[d.VisitCode] = true
	}
	for _, v := range st.Visits {
		if v.Seq < visit.Seq && !done[v.Code] {
			return true, nil
		}
	}
	return false, nil
}

// ReturnRequest marks a dispensed kit as returned (还药).
type ReturnRequest struct {
	SubjectID string `json:"subject_id"`
	VisitCode string `json:"visit_code"`
	Actor     string `json:"actor"`
	OnDate    string `json:"on_date"`
	Note      string `json:"note"`
}

// Return closes a dispensing event: dispensation → returned, kit → returned
// (not reusable), with a matching append-only ledger movement.
func (s *Service) Return(ctx context.Context, req ReturnRequest) (*domain.Dispensation, error) {
	on, err := resolveOnDate(req.OnDate, s.now())
	if err != nil {
		return nil, err
	}
	onDateStr := on.Format("2006-01-02")

	var out *domain.Dispensation
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		sub, err := s.requireEnrolled(ctx, tx, req.SubjectID)
		if err != nil {
			return err
		}
		d, err := s.store.GetDispensation(ctx, tx, sub.ID, req.VisitCode)
		if err == storage.ErrNotFound {
			return errNotFound("no dispensation for subject %s visit %s", sub.ID, req.VisitCode)
		}
		if err != nil {
			return err
		}
		if d.Status != domain.KitDispensed {
			return errConflict("dispensation %s is already %s", d.ID, d.Status)
		}
		kit, err := s.store.GetKit(ctx, tx, d.KitNo)
		if err != nil {
			return err
		}
		if kit.Status != domain.KitDispensed {
			return errConflict("kit %s state is %q, expected dispensed (data integrity issue)", kit.KitNo, kit.Status)
		}
		if err := s.store.UpdateKitStatus(ctx, tx, kit.KitNo, domain.KitReturned); err != nil {
			return err
		}
		if err := s.store.MarkDispensationReturned(ctx, tx, d.ID, onDateStr); err != nil {
			return err
		}
		if err := s.store.InsertLedger(ctx, tx, &domain.LedgerEntry{
			ID: id.New(), SiteCode: sub.SiteCode, KitNo: kit.KitNo, Movement: domain.MovementReturned,
			SubjectID: sub.ID, VisitCode: req.VisitCode, OccurredAt: onDateStr,
			Actor: actorOrSystem(req.Actor), Note: req.Note,
		}); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, req.Actor, "drug.returned", "dispensation", d.ID,
			fmt.Sprintf("kit=%s visit=%s returned_on=%s", kit.KitNo, req.VisitCode, onDateStr)); err != nil {
			return err
		}
		d.Status = domain.KitReturned
		d.ReturnedAt = onDateStr
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) requireEnrolled(ctx context.Context, tx storage.DBTX, subjectID string) (*domain.Subject, error) {
	sub, err := s.store.GetSubject(ctx, tx, subjectID)
	if err == storage.ErrNotFound {
		return nil, errNotFound("subject %q not found", subjectID)
	}
	if err != nil {
		return nil, err
	}
	if sub.Status == domain.SubjectScreened {
		return nil, errConflict("subject %s is screened but not enrolled (no randomization number yet)", subjectID)
	}
	return sub, nil
}

func resolveOnDate(s string, now time.Time) (time.Time, error) {
	if s == "" {
		return now, nil
	}
	return domain.ParseDate(s)
}

// randNumberSafe resolves a subject's number for error messages, tolerating failure.
func randNumberSafe(ctx context.Context, s *Service, subjectID string) string {
	r, err := s.store.GetRandomizationBySubject(ctx, subjectID)
	if err != nil {
		return "unknown"
	}
	return r.Number
}
