package service

import (
	"context"
	"sort"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/storage"
)

// SubjectView is the blinded pharmacy view: group code is never included.
type SubjectView struct {
	Subject       domain.Subject        `json:"subject"`
	Randomization *BlindedRandomization `json:"randomization,omitempty"`
	Dispensations []domain.Dispensation `json:"dispensations,omitempty"`
	// GroupCode intentionally omitted.
}

// GetSubject returns the blinded pharmacy view of one subject.
func (s *Service) GetSubject(ctx context.Context, subjectID string) (*SubjectView, error) {
	view := &SubjectView{}
	err := s.store.WithTx(ctx, func(tx storage.DBTX) error {
		sub, err := s.store.GetSubject(ctx, tx, subjectID)
		if err == storage.ErrNotFound {
			return errNotFound("subject %q not found", subjectID)
		}
		if err != nil {
			return err
		}
		view.Subject = *sub
		if sub.Status != domain.SubjectScreened {
			r, err := s.store.GetRandomizationBySubject(ctx, subjectID)
			if err != nil {
				return err
			}
			view.Randomization = blindRandomization(r)
			d, err := s.store.ListDispensationsBySubject(ctx, tx, subjectID)
			if err != nil {
				return err
			}
			view.Dispensations = d
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

// StratumBalanceRow reports allocation balance for one stratum — the
// operational check that the two arms stay level per center × age band.
type StratumBalanceRow struct {
	StratumKey string `json:"stratum_key"`
	SiteCode   string `json:"site_code"`
	AgeBand    string `json:"age_band"`
	GroupA     int    `json:"group_a"`
	GroupB     int    `json:"group_b"`
	Imbalance  int    `json:"imbalance"` // |A-B|, always ≤ max(block size)/2 by construction
	Total      int    `json:"total"`
}

// BalanceReport returns per-stratum arm balance across the study.
func (s *Service) BalanceReport(ctx context.Context) ([]StratumBalanceRow, error) {
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	bandName := map[string]string{}
	for _, b := range st.AgeBands {
		bandName[b.Code] = b.Name
	}
	rows := map[string]*StratumBalanceRow{}
	for _, site := range st.Sites {
		for _, band := range st.AgeBands {
			key := domain.StratumKey(site.Code, band.Code)
			rows[key] = &StratumBalanceRow{
				StratumKey: key, SiteCode: site.Code, AgeBand: bandName[band.Code],
			}
		}
	}

	// Pull counts via the ledger of randomizations by querying each known
	// stratum (small number of strata in practice).
	for key, row := range rows {
		counts, err := s.store.StratumGroupCounts(ctx, s.store.DB(), key)
		if err != nil {
			return nil, err
		}
		row.GroupA = counts["A"]
		row.GroupB = counts["B"]
		row.Total = row.GroupA + row.GroupB
		d := row.GroupA - row.GroupB
		if d < 0 {
			d = -d
		}
		row.Imbalance = d
	}

	out := make([]StratumBalanceRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StratumKey < out[j].StratumKey })
	return out, nil
}

// AuditTrail returns the most recent audit events (newest first).
func (s *Service) AuditTrail(ctx context.Context, limit int) ([]domain.AuditEvent, error) {
	return s.store.ListAudit(ctx, limit)
}

// Unblindings lists all emergency unblinding records (restricted endpoint).
func (s *Service) Unblindings(ctx context.Context) ([]domain.EmergencyUnblinding, error) {
	return s.store.ListUnblindings(ctx)
}

// KitTrail returns the full append-only custody trail of one kit.
func (s *Service) KitTrail(ctx context.Context, kitNo string) ([]domain.LedgerEntry, error) {
	trail, err := s.store.ListLedgerByKit(ctx, kitNo)
	if err != nil {
		return nil, err
	}
	if len(trail) == 0 {
		return nil, errNotFound("kit %q has no ledger records", kitNo)
	}
	return trail, nil
}
