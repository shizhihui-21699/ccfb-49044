// Package domain holds the core domain model of the trial pharmacy service:
// stratified block randomization, subject enrollment, visit-window dispensing,
// drug-kit custody and emergency unblinding.
package domain

import (
	"fmt"
	"time"
)

// Study configuration.
type Study struct {
	Code       string    `json:"code"`
	Name       string    `json:"name"`
	Seed       string    `json:"seed"`        // master randomization seed (deterministic, reproducible)
	BlockSizes []int     `json:"block_sizes"` // e.g. [2,4]; a size is picked at random per block
	Groups     []Group   `json:"groups"`
	AgeBands   []AgeBand `json:"age_bands"`
	Sites      []Site    `json:"sites"`
	Visits     []Visit   `json:"visits"`
}

// Group is a treatment arm. Code is normally A/B; identity is blinded at the
// pharmacy level and only revealed by emergency unblinding.
type Group struct {
	Code string `json:"code"`
	Name string `json:"name"` // e.g. "试验药"/"对照药" — blinded label shown to pharmacy
}

// AgeBand defines a stratification band. Bounds are inclusive.
type AgeBand struct {
	Code string `json:"code"`
	Name string `json:"name"`
	Min  int    `json:"min_age"`
	Max  int    `json:"max_age"` // inclusive; use a large value (e.g. 200) for an open upper band
}

func (b AgeBand) Contains(age int) bool { return age >= b.Min && age <= b.Max }

// Site is a research center / 研究中心.
type Site struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// Visit is a protocol visit node. Day is relative to the enrollment date
// (day 0). WindowBefore/WindowAfter give the allowed calendar window in days.
type Visit struct {
	Seq          int    `json:"seq"`
	Code         string `json:"code"`
	Name         string `json:"name"`
	Day          int    `json:"day"`
	WindowBefore int    `json:"window_before"`
	WindowAfter  int    `json:"window_after"`
}

// Subject lifecycle states.
const (
	SubjectScreened  = "screened"  // 筛选合格, not yet enrolled
	SubjectEnrolled  = "enrolled"  // 已入组, holds an immutable randomization number
	SubjectUnblinded = "unblinded" // 紧急揭盲后, randomization number voided
)

// Subject is a screened/enrolled trial participant.
type Subject struct {
	ID          string `json:"id"`
	SiteCode    string `json:"site_code"`
	Initials    string `json:"initials"`
	DateOfBirth string `json:"date_of_birth"` // YYYY-MM-DD
	ScreenNo    string `json:"screen_no"`     // screening number, unique per site
	Status      string `json:"status"`
	AgeAtEnroll int    `json:"age_at_enroll,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// Randomization is an immutable allocation. Rows cannot be updated or deleted
// (enforced by database triggers).
type Randomization struct {
	ID                string `json:"id"`
	SubjectID         string `json:"subject_id"`
	Number            string `json:"number"` // global randomization number, e.g. R-000123
	SiteCode          string `json:"site_code"`
	AgeBandCode       string `json:"age_band_code"`
	StratumKey        string `json:"stratum_key"`
	GroupCode         string `json:"group_code"` // blinded to pharmacy APIs
	BlockSeq          int    `json:"block_seq"`
	PositionInBlock   int    `json:"position_in_block"`
	GroupCountsBefore string `json:"group_counts_before"` // snapshot, e.g. "A=3,B=4"
	CreatedAt         string `json:"created_at"`
	CreatedBy         string `json:"created_by"`
}

// Drug-kit custody states.
const (
	KitInStock     = "in_stock"    // 中心药房在库可用
	KitDispensed   = "dispensed"   // 已发放给受试者, 待还
	KitReturned    = "returned"    // 已退回, 不可再发
	KitQuarantined = "quarantined" // 封存 (紧急揭盲后剩余药物)
)

// DrugKit is one physical medication package identified by a unique kit number.
type DrugKit struct {
	KitNo      string `json:"kit_no"`
	SiteCode   string `json:"site_code"`
	GroupCode  string `json:"group_code"` // allocation linkage; not exposed on blinded endpoints
	Status     string `json:"status"`
	ReceivedAt string `json:"received_at"`
}

// Ledger movement types (append-only).
const (
	MovementReceived    = "received"    // 入库
	MovementDispensed   = "dispensed"   // 发出
	MovementReturned    = "returned"    // 退回
	MovementQuarantined = "quarantined" // 封存
)

// LedgerEntry is an append-only custody movement. One row per physical movement.
type LedgerEntry struct {
	ID         string `json:"id"`
	SiteCode   string `json:"site_code"`
	KitNo      string `json:"kit_no"`
	Movement   string `json:"movement"`
	SubjectID  string `json:"subject_id,omitempty"`
	VisitCode  string `json:"visit_code,omitempty"`
	OccurredAt string `json:"occurred_at"`
	Actor      string `json:"actor"`
	Note       string `json:"note,omitempty"`
}

// Dispensation records one visit-level dispensing event.
type Dispensation struct {
	ID          string `json:"id"`
	SubjectID   string `json:"subject_id"`
	VisitCode   string `json:"visit_code"`
	VisitSeq    int    `json:"visit_seq"`
	KitNo       string `json:"kit_no"`
	PlannedDate string `json:"planned_date"`
	DispensedAt string `json:"dispensed_at"`
	OutOfWindow bool   `json:"out_of_window"`
	OutOfOrder  bool   `json:"out_of_order"` // an earlier visit was not dispensed first
	ReturnedAt  string `json:"returned_at,omitempty"`
	Status      string `json:"status"` // dispensed | returned | quarantined
	Actor       string `json:"actor"`
}

// EmergencyUnblinding is an append-only record of breaking the blind.
type EmergencyUnblinding struct {
	ID          string `json:"id"`
	SubjectID   string `json:"subject_id"`
	Reason      string `json:"reason"`
	GroupCode   string `json:"group_code"` // revealed arm
	UnblindedAt string `json:"unblinded_at"`
	Actor       string `json:"actor"`
}

// AuditEvent is the tamper-evident application audit trail.
type AuditEvent struct {
	ID         string `json:"id"`
	OccurredAt string `json:"occurred_at"`
	Actor      string `json:"actor"`
	Action     string `json:"action"`
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
	Detail     string `json:"detail"`
}

// AgeAt computes the full years of age on the given date, using calendar
// comparison (not day arithmetic), per clinical convention.
func AgeAt(dob time.Time, on time.Time) int {
	age := on.Year() - dob.Year()
	if on.Month() < dob.Month() || (on.Month() == dob.Month() && on.Day() < dob.Day()) {
		age--
	}
	return age
}

// ParseDate parses YYYY-MM-DD.
func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid date %q, want YYYY-MM-DD: %w", s, err)
	}
	return t, nil
}

// StratumKey is the stratification dimension: center × age band.
func StratumKey(siteCode, ageBandCode string) string {
	return siteCode + "|" + ageBandCode
}
