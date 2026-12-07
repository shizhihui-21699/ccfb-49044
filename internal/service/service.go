// Package service contains the application/business logic: enrollment and
// stratified randomization, visit-window dispensing and returns, emergency
// unblinding and custody reconciliation.
package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/id"
	"trialpharmacy/internal/random"
	"trialpharmacy/internal/storage"
)

// Clock abstracts time so tests can drive deterministic scenarios.
type Clock func() time.Time

// Service is the trial pharmacy application service.
type Service struct {
	store     *storage.Store
	studyCode string
	clock     Clock
}

// New builds a Service. studyCode selects the configured study row.
func New(store *storage.Store, studyCode string, clock Clock) *Service {
	if clock == nil {
		clock = time.Now
	}
	return &Service{store: store, studyCode: studyCode, clock: clock}
}

func (s *Service) now() time.Time { return s.clock().UTC() }

func (s *Service) today() string { return s.now().Format("2006-01-02") }

// study loads the configured study.
func (s *Service) study(ctx context.Context) (*domain.Study, error) {
	st, err := s.store.LoadStudy(ctx, s.studyCode)
	if err != nil {
		return nil, newError(400, CodeStudyNotReady, "study %q is not configured: %v", s.studyCode, err)
	}
	return st, nil
}

// ValidateStudy checks a study configuration for internal consistency before
// it is accepted.
func ValidateStudy(st *domain.Study) error {
	if strings.TrimSpace(st.Code) == "" {
		return errValidation("study code is required")
	}
	if strings.TrimSpace(st.Seed) == "" {
		return errValidation("randomization seed is required")
	}
	if len(st.BlockSizes) == 0 {
		return errValidation("at least one block size is required")
	}
	for _, bs := range st.BlockSizes {
		if bs <= 0 || bs%2 != 0 {
			return errValidation("block sizes must be positive even integers, got %d", bs)
		}
	}
	if len(st.Groups) != 2 {
		return errValidation("exactly two treatment groups are required, got %d", len(st.Groups))
	}
	seenG := map[string]bool{}
	for _, g := range st.Groups {
		if g.Code != "A" && g.Code != "B" {
			return errValidation("group codes must be A and B, got %q", g.Code)
		}
		if seenG[g.Code] {
			return errValidation("duplicate group code %q", g.Code)
		}
		seenG[g.Code] = true
	}
	if len(st.AgeBands) == 0 {
		return errValidation("at least one age band is required")
	}
	for i, b := range st.AgeBands {
		if b.Code == "" {
			return errValidation("age band %d: code is required", i)
		}
		if b.Min < 0 || b.Max < b.Min {
			return errValidation("age band %q: invalid bounds [%d,%d]", b.Code, b.Min, b.Max)
		}
	}
	if len(st.Sites) == 0 {
		return errValidation("at least one site is required")
	}
	seenS := map[string]bool{}
	for _, site := range st.Sites {
		if site.Code == "" {
			return errValidation("site code is required")
		}
		if seenS[site.Code] {
			return errValidation("duplicate site code %q", site.Code)
		}
		seenS[site.Code] = true
	}
	if len(st.Visits) == 0 {
		return errValidation("at least one visit is required")
	}
	seenV := map[int]bool{}
	for _, v := range st.Visits {
		if v.Code == "" {
			return errValidation("visit code is required")
		}
		if v.WindowBefore < 0 || v.WindowAfter < 0 {
			return errValidation("visit %q: windows must be non-negative", v.Code)
		}
		if seenV[v.Seq] {
			return errValidation("duplicate visit seq %d", v.Seq)
		}
		seenV[v.Seq] = true
	}
	return nil
}

// ConfigureStudy validates and stores the study definition.
func (s *Service) ConfigureStudy(ctx context.Context, st *domain.Study, actor string) error {
	if err := ValidateStudy(st); err != nil {
		return err
	}
	return s.store.WithTx(ctx, func(tx storage.DBTX) error {
		if err := s.store.SaveStudy(ctx, tx, st, s.now().Format(time.RFC3339)); err != nil {
			return err
		}
		return s.audit(ctx, tx, actor, "study.configured", "study", st.Code,
			fmt.Sprintf("sites=%d age_bands=%d visits=%d", len(st.Sites), len(st.AgeBands), len(st.Visits)))
	})
}

func (s *Service) audit(ctx context.Context, tx storage.DBTX, actor, action, entityType, entityID, detail string) error {
	return s.store.InsertAudit(ctx, tx, &domain.AuditEvent{
		ID: id.New(), OccurredAt: s.now().Format(time.RFC3339), Actor: actorOrSystem(actor),
		Action: action, EntityType: entityType, EntityID: entityID, Detail: detail,
	})
}

func actorOrSystem(actor string) string {
	if strings.TrimSpace(actor) == "" {
		return "system"
	}
	return actor
}

// site/age-band/visit lookups with validation against study config ----------

func findSite(st *domain.Study, code string) (*domain.Site, error) {
	for i := range st.Sites {
		if st.Sites[i].Code == code {
			return &st.Sites[i], nil
		}
	}
	return nil, errValidation("unknown site %q", code)
}

func ageBandFor(st *domain.Study, age int) (*domain.AgeBand, error) {
	for i := range st.AgeBands {
		if st.AgeBands[i].Contains(age) {
			return &st.AgeBands[i], nil
		}
	}
	return nil, errValidation("age %d does not fall into any configured age band", age)
}

func findVisit(st *domain.Study, code string) (*domain.Visit, error) {
	for i := range st.Visits {
		if st.Visits[i].Code == code {
			return &st.Visits[i], nil
		}
	}
	return nil, errValidation("unknown visit %q", code)
}

func (s *Service) randomEngine(st *domain.Study) (*random.Engine, error) {
	return random.NewEngine(st.Seed, st.BlockSizes)
}

// groupName resolves the blinded label of an arm.
func groupName(st *domain.Study, code string) string {
	for _, g := range st.Groups {
		if g.Code == code {
			return g.Name
		}
	}
	return code
}
