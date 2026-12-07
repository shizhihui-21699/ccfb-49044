package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/id"
	"trialpharmacy/internal/storage"
)

// ScreenRequest registers a subject who passed screening (筛选合格).
type ScreenRequest struct {
	SiteCode    string `json:"site_code"`
	ScreenNo    string `json:"screen_no"`
	Initials    string `json:"initials"`
	DateOfBirth string `json:"date_of_birth"` // YYYY-MM-DD
	Actor       string `json:"actor"`
}

// EnrollResult is returned after successful (or idempotent replayed) enrollment.
type EnrollResult struct {
	Subject *domain.Subject `json:"subject"`
	// Randomization is blinded: the treatment arm is never included.
	Randomization    *BlindedRandomization `json:"randomization"`
	IdempotentReplay bool                  `json:"idempotent_replay,omitempty"`
}

// ScreenSubject registers an eligible subject. Screening alone never allocates
// a randomization number.
func (s *Service) ScreenSubject(ctx context.Context, req ScreenRequest) (*domain.Subject, error) {
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	req.SiteCode = strings.TrimSpace(req.SiteCode)
	req.ScreenNo = strings.TrimSpace(req.ScreenNo)
	if req.ScreenNo == "" {
		return nil, errValidation("screen_no is required")
	}
	if _, err := findSite(st, req.SiteCode); err != nil {
		return nil, err
	}
	dob, err := domain.ParseDate(req.DateOfBirth)
	if err != nil {
		return nil, err
	}

	if existing, err := s.store.GetSubjectByScreenNo(ctx, req.SiteCode, req.ScreenNo); err == nil {
		return nil, errConflict("screening number %q already registered at site %q (subject %s, status %s)",
			req.ScreenNo, req.SiteCode, existing.ID, existing.Status)
	} else if err != storage.ErrNotFound {
		return nil, err
	}

	sub := &domain.Subject{
		ID: id.New(), SiteCode: req.SiteCode, ScreenNo: req.ScreenNo,
		Initials: req.Initials, DateOfBirth: req.DateOfBirth,
		Status: domain.SubjectScreened, CreatedAt: s.now().Format(time.RFC3339),
	}
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		if err := s.store.InsertSubject(ctx, tx, sub); err != nil {
			return err
		}
		return s.audit(ctx, tx, req.Actor, "subject.screened", "subject", sub.ID,
			fmt.Sprintf("site=%s screen_no=%s dob=%s", req.SiteCode, req.ScreenNo, dob.Format("2006-01-02")))
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// EnrollRequest triggers randomization for a screened subject.
type EnrollRequest struct {
	SiteCode string `json:"site_code"`
	ScreenNo string `json:"screen_no"`
	Actor    string `json:"actor"`
}

// Enroll performs stratified permuted-block randomization. The whole
// read-count → derive-arm → insert sequence runs in one serializable
// transaction, so concurrent enrollments in the same stratum cannot draw the
// same position. Once committed the allocation is immutable (DB triggers
// reject UPDATE/DELETE) — the randomization number can never be rolled back.
//
// Replaying enrollment for an already-enrolled subject returns the existing
// allocation instead of failing, which makes retries after a network glitch
// idempotent.
func (s *Service) Enroll(ctx context.Context, req EnrollRequest) (*EnrollResult, error) {
	st, err := s.study(ctx)
	if err != nil {
		return nil, err
	}
	sub, err := s.store.GetSubjectByScreenNo(ctx, req.SiteCode, req.ScreenNo)
	if err == storage.ErrNotFound {
		return nil, errNotFound("screening number %q not found at site %q; screen the subject first",
			req.ScreenNo, req.SiteCode)
	}
	if err != nil {
		return nil, err
	}
	if sub.SiteCode != req.SiteCode {
		return nil, errValidation("subject %s belongs to site %q, not %q", sub.ID, sub.SiteCode, req.SiteCode)
	}

	// Idempotent fast path: number already allocated → return it untouched.
	if sub.Status == domain.SubjectEnrolled || sub.Status == domain.SubjectUnblinded {
		randRow, gerr := s.store.GetRandomizationBySubject(ctx, sub.ID)
		if gerr != nil {
			return nil, gerr
		}
		return &EnrollResult{Subject: sub, Randomization: blindRandomization(randRow), IdempotentReplay: true}, nil
	}

	dob, err := domain.ParseDate(sub.DateOfBirth)
	if err != nil {
		return nil, err
	}
	age := domain.AgeAt(dob, s.now())
	band, err := ageBandFor(st, age)
	if err != nil {
		return nil, err
	}
	stratumKey := domain.StratumKey(sub.SiteCode, band.Code)
	eng, err := s.randomEngine(st)
	if err != nil {
		return nil, err
	}

	result := &EnrollResult{}
	err = s.store.WithTx(ctx, func(tx storage.DBTX) error {
		// Re-read under the transaction lock.
		fresh, ferr := s.store.GetSubject(ctx, tx, sub.ID)
		if ferr != nil {
			return ferr
		}
		if fresh.Status != domain.SubjectScreened {
			// Another request won the race; surface the existing allocation.
			randRow, gerr := s.store.GetRandomizationBySubject(ctx, fresh.ID)
			if gerr != nil {
				return gerr
			}
			result.Subject = fresh
			result.Randomization = blindRandomization(randRow)
			result.IdempotentReplay = true
			return nil
		}

		position, cerr := s.store.CountInStratum(ctx, tx, stratumKey)
		if cerr != nil {
			return cerr
		}
		groupCode, blockSeq, posInBlock, aerr := eng.AllocationAt(stratumKey, position)
		if aerr != nil {
			return aerr
		}
		countsBefore, cerr := s.store.StratumGroupCounts(ctx, tx, stratumKey)
		if cerr != nil {
			return cerr
		}

		total, cerr := s.store.CountRandomizations(ctx, tx)
		if cerr != nil {
			return cerr
		}
		randNo := fmt.Sprintf("R-%06d", total+1)

		randRow := &domain.Randomization{
			ID: id.New(), SubjectID: fresh.ID, Number: randNo,
			SiteCode: fresh.SiteCode, AgeBandCode: band.Code, StratumKey: stratumKey,
			GroupCode: groupCode, BlockSeq: blockSeq, PositionInBlock: posInBlock,
			GroupCountsBefore: formatCounts(countsBefore),
			CreatedAt:         s.now().Format(time.RFC3339), CreatedBy: actorOrSystem(req.Actor),
		}
		if ierr := s.store.InsertRandomization(ctx, tx, randRow); ierr != nil {
			return ierr
		}
		if uerr := s.store.UpdateSubjectStatus(ctx, tx, fresh.ID, domain.SubjectEnrolled, age); uerr != nil {
			return uerr
		}
		if aerr := s.audit(ctx, tx, req.Actor, "subject.enrolled", "subject", fresh.ID,
			fmt.Sprintf("number=%s stratum=%s age=%d band=%s block=%d pos=%d",
				randNo, stratumKey, age, band.Code, blockSeq, posInBlock)); aerr != nil {
			return aerr
		}

		fresh.Status = domain.SubjectEnrolled
		fresh.AgeAtEnroll = age
		result.Subject = fresh
		result.Randomization = blindRandomization(randRow)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	if len(parts) == 0 {
		return "A=0,B=0"
	}
	return strings.Join(parts, ",")
}
