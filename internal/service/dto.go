package service

import "trialpharmacy/internal/domain"

// BlindedRandomization is the pharmacy-facing view of an allocation.
// The treatment arm (group_code) is deliberately absent: the blind is only
// broken through the emergency-unblinding endpoint.
type BlindedRandomization struct {
	ID                string `json:"id"`
	SubjectID         string `json:"subject_id"`
	Number            string `json:"number"`
	SiteCode          string `json:"site_code"`
	AgeBandCode       string `json:"age_band_code"`
	StratumKey        string `json:"stratum_key"`
	BlockSeq          int    `json:"block_seq"`
	PositionInBlock   int    `json:"position_in_block"`
	GroupCountsBefore string `json:"group_counts_before"`
	CreatedAt         string `json:"created_at"`
	CreatedBy         string `json:"created_by"`
}

func blindRandomization(r *domain.Randomization) *BlindedRandomization {
	if r == nil {
		return nil
	}
	return &BlindedRandomization{
		ID: r.ID, SubjectID: r.SubjectID, Number: r.Number, SiteCode: r.SiteCode,
		AgeBandCode: r.AgeBandCode, StratumKey: r.StratumKey, BlockSeq: r.BlockSeq,
		PositionInBlock: r.PositionInBlock, GroupCountsBefore: r.GroupCountsBefore,
		CreatedAt: r.CreatedAt, CreatedBy: r.CreatedBy,
	}
}

// BlindedKit hides the arm linkage of a physical kit.
type BlindedKit struct {
	KitNo      string `json:"kit_no"`
	SiteCode   string `json:"site_code"`
	Status     string `json:"status"`
	ReceivedAt string `json:"received_at"`
}

func blindKit(k domain.DrugKit) BlindedKit {
	return BlindedKit{KitNo: k.KitNo, SiteCode: k.SiteCode, Status: k.Status, ReceivedAt: k.ReceivedAt}
}
