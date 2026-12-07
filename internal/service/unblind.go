package service

import (
	"context"
	"fmt"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/id"
	"trialpharmacy/internal/storage"
)

// UnblindRequest breaks the emergency blind for one subject.
type UnblindRequest struct {
	SubjectID string `json:"subject_id"`
	Reason    string `json:"reason"`
	Actor     string `json:"actor"`
	OnDate    string `json:"on_date"`
}

// UnblindResult reports the revealed arm and the kits quarantined.
type UnblindResult struct {
	Unblinding    *domain.EmergencyUnblinding `json:"unblinding"`
	GroupCode     string                      `json:"group_code"`
	GroupName     string                      `json:"group_name"`
	Quarantined   []string                    `json:"quarantined_kits"` // kits still out with the subject
	Randomization string                      `json:"randomization_number"`
}

// EmergencyUnblind implements 紧急揭盲:
//   - records an immutable unblinding event revealing the arm;
//   - voids the randomization number (subject → unblinded, further dispensing blocked);
//   - every kit still dispensed to the subject is quarantined (封存), both the
//     kit row and the open dispensation, each with an append-only ledger entry.
//
// Re-unblinding the same subject is rejected: the record is permanent and a
// number cannot be un-voided.
func (s *Service) EmergencyUnblind(ctx context.Context, req UnblindRequest) (*UnblindResult, error) {
	if req.Reason == "" {
		return nil, errValidation("reason for emergency unblinding is required")
	}
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	on, err := resolveOnDate(req.OnDate, s.now())
	if err != nil {
		return nil, err
	}
	onDateStr := on.Format("2006-01-02")

	out := &UnblindResult{}
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		sub, err := s.requireEnrolled(ctx, tx, req.SubjectID)
		if err != nil {
			return err
		}
		n, err := s.store.CountUnblindings(ctx, tx, sub.ID)
		if err != nil {
			return err
		}
		if n > 0 || sub.Status == domain.SubjectUnblinded {
			return newError(409, CodeImmutable,
				"subject %s has already been emergency-unblinded; the record and voided number cannot be reversed", sub.ID)
		}
		randRow, err := s.store.GetRandomizationBySubject(ctx, sub.ID)
		if err != nil {
			return err
		}

		// Quarantine every kit still out with this subject.
		open, err := s.store.ListOpenDispensationsBySubject(ctx, tx, sub.ID)
		if err != nil {
			return err
		}
		quarantined := make([]string, 0, len(open))
		for _, d := range open {
			if err := s.store.UpdateKitStatus(ctx, tx, d.KitNo, domain.KitQuarantined); err != nil {
				return err
			}
			if err := s.store.MarkDispensationQuarantined(ctx, tx, d.ID); err != nil {
				return err
			}
			if err := s.store.InsertLedger(ctx, tx, &domain.LedgerEntry{
				ID: id.New(), SiteCode: sub.SiteCode, KitNo: d.KitNo, Movement: domain.MovementQuarantined,
				SubjectID: sub.ID, VisitCode: d.VisitCode, OccurredAt: onDateStr,
				Actor: actorOrSystem(req.Actor), Note: "emergency unblinding: remaining medication sealed",
			}); err != nil {
				return err
			}
			quarantined = append(quarantined, d.KitNo)
		}

		u := &domain.EmergencyUnblinding{
			ID: id.New(), SubjectID: sub.ID, Reason: req.Reason, GroupCode: randRow.GroupCode,
			UnblindedAt: onDateStr, Actor: actorOrSystem(req.Actor),
		}
		if err := s.store.InsertUnblinding(ctx, tx, u); err != nil {
			return err
		}
		if err := s.store.UpdateSubjectStatus(ctx, tx, sub.ID, domain.SubjectUnblinded, sub.AgeAtEnroll); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, req.Actor, "emergency.unblinded", "subject", sub.ID,
			fmt.Sprintf("number=%s group=%s open_kits_quarantined=%d reason=%q",
				randRow.Number, randRow.GroupCode, len(quarantined), req.Reason)); err != nil {
			return err
		}

		out.Unblinding = u
		out.GroupCode = randRow.GroupCode
		out.GroupName = groupName(st, randRow.GroupCode)
		out.Quarantined = quarantined
		out.Randomization = randRow.Number
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
