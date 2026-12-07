package service

import (
	"context"
	"fmt"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/id"
	"trialpharmacy/internal/storage"
)

// ReceiveKitsRequest records drug kits arriving at a center pharmacy.
type ReceiveKitsRequest struct {
	SiteCode  string   `json:"site_code"`
	KitNos    []string `json:"kit_nos"`
	GroupCode string   `json:"group_code"` // concealed label linkage; supplied by unblinded supply system
	Actor     string   `json:"actor"`
	OnDate    string   `json:"on_date"`
}

// ReceiveKits registers kits as in-stock and writes the initial "received"
// ledger movement for each, so every kit has a complete custody trail.
func (s *Service) ReceiveKits(ctx context.Context, req ReceiveKitsRequest) (int, error) {
	st, err := s.study(ctx)
	if err != nil {
		return 0, err
	}
	if _, err := findSite(st, req.SiteCode); err != nil {
		return 0, err
	}
	if req.GroupCode != "A" && req.GroupCode != "B" {
		return 0, errValidation("group_code must be A or B (supply-side concealed linkage)")
	}
	if len(req.KitNos) == 0 {
		return 0, errValidation("kit_nos is required")
	}
	on, err := resolveOnDate(req.OnDate, s.now())
	if err != nil {
		return 0, err
	}
	onDateStr := on.Format("2006-01-02")

	count := 0
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		for _, kitNo := range req.KitNos {
			if kitNo == "" {
				return errValidation("empty kit number in batch")
			}
			k := &domain.DrugKit{
				KitNo: kitNo, SiteCode: req.SiteCode, GroupCode: req.GroupCode,
				Status: domain.KitInStock, ReceivedAt: onDateStr,
			}
			if err := s.store.InsertKit(ctx, tx, k); err != nil {
				return fmt.Errorf("receive kit %q: %w", kitNo, err)
			}
			if err := s.store.InsertLedger(ctx, tx, &domain.LedgerEntry{
				ID: id.New(), SiteCode: req.SiteCode, KitNo: kitNo, Movement: domain.MovementReceived,
				OccurredAt: onDateStr, Actor: actorOrSystem(req.Actor),
			}); err != nil {
				return err
			}
			count++
		}
		return s.audit(ctx, tx, req.Actor, "kits.received", "site", req.SiteCode,
			fmt.Sprintf("count=%d group=%s", count, req.GroupCode))
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// KitCustody is the per-kit reconciliation view (blinded: no arm code).
type KitCustody struct {
	Kit        BlindedKit           `json:"kit"`
	Trail      []domain.LedgerEntry `json:"trail"`
	Consistent bool                 `json:"consistent"`
	Mismatch   string               `json:"mismatch,omitempty"`
}

// ReconciliationReport answers "各中心发出去和退回来的药物编号得对得上":
// per-status counts, ledger movement totals and a per-kit consistency check.
type ReconciliationReport struct {
	SiteCode string `json:"site_code"`
	Counts   struct {
		InStock     int `json:"in_stock"`
		Dispensed   int `json:"dispensed"`
		Returned    int `json:"returned"`
		Quarantined int `json:"quarantined"`
		Total       int `json:"total"`
	} `json:"counts"`
	Ledger struct {
		Received    int `json:"received"`
		Dispensed   int `json:"dispensed"`
		Returned    int `json:"returned"`
		Quarantined int `json:"quarantined"`
	} `json:"ledger"`
	Kits       []KitCustody `json:"kits"`
	Mismatches []string     `json:"mismatches"`
}

// Reconcile builds the custody reconciliation for a center and verifies:
//   - every kit's current status matches the last movement in its ledger trail;
//   - ledger movement counts equal status counts (发出/退回/封存闭环);
//   - every kit has a received entry as its first movement.
func (s *Service) Reconcile(ctx context.Context, siteCode string) (*ReconciliationReport, error) {
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := findSite(st, siteCode); err != nil {
		return nil, err
	}
	kits, err := s.store.ListKitsBySite(ctx, siteCode)
	if err != nil {
		return nil, err
	}
	entries, err := s.store.ListLedgerBySite(ctx, siteCode)
	if err != nil {
		return nil, err
	}

	trail := map[string][]domain.LedgerEntry{}
	ledgerCounts := map[string]int{}
	for _, e := range entries {
		trail[e.KitNo] = append(trail[e.KitNo], e)
		ledgerCounts[e.Movement]++
	}

	report := &ReconciliationReport{SiteCode: siteCode}
	for _, k := range kits {
		switch k.Status {
		case domain.KitInStock:
			report.Counts.InStock++
		case domain.KitDispensed:
			report.Counts.Dispensed++
		case domain.KitReturned:
			report.Counts.Returned++
		case domain.KitQuarantined:
			report.Counts.Quarantined++
		}
		report.Counts.Total++

		kc := KitCustody{Kit: blindKit(k), Trail: trail[k.KitNo], Consistent: true}
		if len(kc.Trail) == 0 || kc.Trail[0].Movement != domain.MovementReceived {
			kc.Consistent = false
			kc.Mismatch = "missing initial received movement"
		} else {
			last := kc.Trail[len(kc.Trail)-1].Movement
			want := statusForMovement(last)
			if want != "" && want != k.Status {
				kc.Consistent = false
				kc.Mismatch = fmt.Sprintf("last ledger movement %q implies status %q but kit is %q", last, want, k.Status)
			}
		}
		if !kc.Consistent {
			report.Mismatches = append(report.Mismatches,
				fmt.Sprintf("kit %s: %s", k.KitNo, kc.Mismatch))
		}
		report.Kits = append(report.Kits, kc)
	}

	report.Ledger.Received = ledgerCounts[domain.MovementReceived]
	report.Ledger.Dispensed = ledgerCounts[domain.MovementDispensed]
	report.Ledger.Returned = ledgerCounts[domain.MovementReturned]
	report.Ledger.Quarantined = ledgerCounts[domain.MovementQuarantined]

	// Cross-check: every dispensed movement must be resolved by exactly one
	// return or quarantine; outstanding ones equal current dispensed count.
	resolved := report.Ledger.Returned + report.Ledger.Quarantined
	if report.Ledger.Received != report.Counts.Total {
		report.Mismatches = append(report.Mismatches,
			fmt.Sprintf("ledger received=%d but kits on record=%d", report.Ledger.Received, report.Counts.Total))
	}
	if report.Ledger.Dispensed-resolved != report.Counts.Dispensed {
		report.Mismatches = append(report.Mismatches,
			fmt.Sprintf("unresolved dispensed movements=%d but dispensed kit count=%d",
				report.Ledger.Dispensed-resolved, report.Counts.Dispensed))
	}
	return report, nil
}

// statusForMovement maps the final ledger movement to the expected kit status.
func statusForMovement(m string) string {
	switch m {
	case domain.MovementReceived:
		return domain.KitInStock
	case domain.MovementDispensed:
		return domain.KitDispensed
	case domain.MovementReturned:
		return domain.KitReturned
	case domain.MovementQuarantined:
		return domain.KitQuarantined
	}
	return ""
}
