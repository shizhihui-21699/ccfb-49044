package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"trialpharmacy/internal/domain"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("storage: not found")

// DBTX is satisfied by both *sql.DB and *sql.Tx so repository methods can run
// inside or outside a transaction unchanged.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// WithTx runs fn inside a serializable write transaction. A single connection
// plus IMMEDIATE txlock guarantees callers are serialized, so read-modify-write
// sequences (notably enrollment allocation) cannot interleave.
func (s *Store) WithTx(ctx context.Context, fn func(tx DBTX) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------- config ---

func (s *Store) SaveStudy(ctx context.Context, tx DBTX, study *domain.Study, createdAt string) error {
	payload, err := encodeJSON(study)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO study_config(code, payload, created_at) VALUES(?,?,?)
		 ON CONFLICT(code) DO UPDATE SET payload=excluded.payload`,
		study.Code, payload, createdAt)
	return err
}

func (s *Store) LoadStudy(ctx context.Context, code string) (*domain.Study, error) {
	var payload string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM study_config WHERE code=?`, code).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: study %q", ErrNotFound, code)
	}
	if err != nil {
		return nil, err
	}
	var study domain.Study
	if err := decodeJSON(payload, &study); err != nil {
		return nil, err
	}
	return &study, nil
}

// -------------------------------------------------------------- subjects ---

func (s *Store) InsertSubject(ctx context.Context, tx DBTX, sub *domain.Subject) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO subjects(id, site_code, screen_no, initials, date_of_birth, status, age_at_enroll, created_at)
		 VALUES(?,?,?,?,?,?,?,?)`,
		sub.ID, sub.SiteCode, sub.ScreenNo, sub.Initials, sub.DateOfBirth, sub.Status, sub.AgeAtEnroll, sub.CreatedAt)
	return err
}

func (s *Store) GetSubjectByScreenNo(ctx context.Context, siteCode, screenNo string) (*domain.Subject, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, site_code, screen_no, initials, date_of_birth, status, age_at_enroll, created_at
		 FROM subjects WHERE site_code=? AND screen_no=?`, siteCode, screenNo)
	return scanSubject(row)
}

func (s *Store) GetSubject(ctx context.Context, tx DBTX, id string) (*domain.Subject, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id, site_code, screen_no, initials, date_of_birth, status, age_at_enroll, created_at
		 FROM subjects WHERE id=?`, id)
	return scanSubject(row)
}

func scanSubject(row *sql.Row) (*domain.Subject, error) {
	var sub domain.Subject
	err := row.Scan(&sub.ID, &sub.SiteCode, &sub.ScreenNo, &sub.Initials, &sub.DateOfBirth,
		&sub.Status, &sub.AgeAtEnroll, &sub.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

func (s *Store) UpdateSubjectStatus(ctx context.Context, tx DBTX, id, status string, age int) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE subjects SET status=?, age_at_enroll=? WHERE id=?`, status, age, id)
	return err
}

// --------------------------------------------------------- randomizations ---

func (s *Store) CountInStratum(ctx context.Context, tx DBTX, stratumKey string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM randomizations WHERE stratum_key=?`, stratumKey).Scan(&n)
	return n, err
}

func (s *Store) CountRandomizations(ctx context.Context, tx DBTX) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM randomizations`).Scan(&n)
	return n, err
}

func (s *Store) InsertRandomization(ctx context.Context, tx DBTX, r *domain.Randomization) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO randomizations(id, subject_id, number, site_code, age_band_code, stratum_key,
		  group_code, block_seq, position_in_block, group_counts_before, created_at, created_by)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.SubjectID, r.Number, r.SiteCode, r.AgeBandCode, r.StratumKey,
		r.GroupCode, r.BlockSeq, r.PositionInBlock, r.GroupCountsBefore, r.CreatedAt, r.CreatedBy)
	return err
}

func (s *Store) GetRandomizationBySubject(ctx context.Context, subjectID string) (*domain.Randomization, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, subject_id, number, site_code, age_band_code, stratum_key, group_code,
		        block_seq, position_in_block, group_counts_before, created_at, created_by
		 FROM randomizations WHERE subject_id=?`, subjectID)
	var r domain.Randomization
	err := row.Scan(&r.ID, &r.SubjectID, &r.Number, &r.SiteCode, &r.AgeBandCode, &r.StratumKey,
		&r.GroupCode, &r.BlockSeq, &r.PositionInBlock, &r.GroupCountsBefore, &r.CreatedAt, &r.CreatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// StratumCounts returns group-code → allocation count for a stratum.
func (s *Store) StratumGroupCounts(ctx context.Context, tx DBTX, stratumKey string) (map[string]int, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT group_code, COUNT(*) FROM randomizations WHERE stratum_key=? GROUP BY group_code`,
		stratumKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var g string
		var n int
		if err := rows.Scan(&g, &n); err != nil {
			return nil, err
		}
		out[g] = n
	}
	return out, rows.Err()
}

// -------------------------------------------------------------- drug kits ---

func (s *Store) InsertKit(ctx context.Context, tx DBTX, k *domain.DrugKit) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO drug_kits(kit_no, site_code, group_code, status, received_at)
		 VALUES(?,?,?,?,?)`, k.KitNo, k.SiteCode, k.GroupCode, k.Status, k.ReceivedAt)
	return err
}

func (s *Store) GetKit(ctx context.Context, tx DBTX, kitNo string) (*domain.DrugKit, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT kit_no, site_code, group_code, status, received_at FROM drug_kits WHERE kit_no=?`, kitNo)
	var k domain.DrugKit
	err := row.Scan(&k.KitNo, &k.SiteCode, &k.GroupCode, &k.Status, &k.ReceivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: kit %q", ErrNotFound, kitNo)
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

func (s *Store) UpdateKitStatus(ctx context.Context, tx DBTX, kitNo, status string) error {
	res, err := tx.ExecContext(ctx, `UPDATE drug_kits SET status=? WHERE kit_no=?`, status, kitNo)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("%w: kit %q", ErrNotFound, kitNo)
	}
	return nil
}

// FindAvailableKit picks the oldest in-stock kit of the required arm at the
// site. Allocation linkage (group) lives on the kit and is never shown to
// blinded pharmacy users.
func (s *Store) FindAvailableKit(ctx context.Context, tx DBTX, siteCode, groupCode string) (*domain.DrugKit, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT kit_no, site_code, group_code, status, received_at
		 FROM drug_kits WHERE site_code=? AND group_code=? AND status='in_stock'
		 ORDER BY received_at, kit_no LIMIT 1`, siteCode, groupCode)
	var k domain.DrugKit
	err := row.Scan(&k.KitNo, &k.SiteCode, &k.GroupCode, &k.Status, &k.ReceivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: no in-stock kit for site %q arm %q", ErrNotFound, siteCode, groupCode)
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// ListKitsBySite returns all kits for a center (admin/reconciliation use).
func (s *Store) ListKitsBySite(ctx context.Context, siteCode string) ([]domain.DrugKit, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT kit_no, site_code, group_code, status, received_at
		 FROM drug_kits WHERE site_code=? ORDER BY kit_no`, siteCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.DrugKit
	for rows.Next() {
		var k domain.DrugKit
		if err := rows.Scan(&k.KitNo, &k.SiteCode, &k.GroupCode, &k.Status, &k.ReceivedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ----------------------------------------------------------------- ledger ---

func (s *Store) InsertLedger(ctx context.Context, tx DBTX, e *domain.LedgerEntry) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO ledger(id, site_code, kit_no, movement, subject_id, visit_code, occurred_at, actor, note)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		e.ID, e.SiteCode, e.KitNo, e.Movement, e.SubjectID, e.VisitCode, e.OccurredAt, e.Actor, e.Note)
	return err
}

func (s *Store) ListLedgerByKit(ctx context.Context, kitNo string) ([]domain.LedgerEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, site_code, kit_no, movement, subject_id, visit_code, occurred_at, actor, note
		 FROM ledger WHERE kit_no=? ORDER BY rowid`, kitNo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLedger(rows)
}

func (s *Store) ListLedgerBySite(ctx context.Context, siteCode string) ([]domain.LedgerEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, site_code, kit_no, movement, subject_id, visit_code, occurred_at, actor, note
		 FROM ledger WHERE site_code=? ORDER BY rowid`, siteCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLedger(rows)
}

func scanLedger(rows *sql.Rows) ([]domain.LedgerEntry, error) {
	var out []domain.LedgerEntry
	for rows.Next() {
		var e domain.LedgerEntry
		if err := rows.Scan(&e.ID, &e.SiteCode, &e.KitNo, &e.Movement, &e.SubjectID,
			&e.VisitCode, &e.OccurredAt, &e.Actor, &e.Note); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------- dispensations ---

func (s *Store) InsertDispensation(ctx context.Context, tx DBTX, d *domain.Dispensation) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO dispensations(id, subject_id, visit_code, visit_seq, kit_no, planned_date,
		  dispensed_at, out_of_window, out_of_order, returned_at, status, actor)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.SubjectID, d.VisitCode, d.VisitSeq, d.KitNo, d.PlannedDate, d.DispensedAt,
		boolInt(d.OutOfWindow), boolInt(d.OutOfOrder), d.ReturnedAt, d.Status, d.Actor)
	return err
}

func (s *Store) GetDispensation(ctx context.Context, tx DBTX, subjectID, visitCode string) (*domain.Dispensation, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id, subject_id, visit_code, visit_seq, kit_no, planned_date, dispensed_at,
		        out_of_window, out_of_order, returned_at, status, actor
		 FROM dispensations WHERE subject_id=? AND visit_code=?`, subjectID, visitCode)
	return scanDispensation(row)
}

func (s *Store) ListDispensationsBySubject(ctx context.Context, tx DBTX, subjectID string) ([]domain.Dispensation, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, subject_id, visit_code, visit_seq, kit_no, planned_date, dispensed_at,
		        out_of_window, out_of_order, returned_at, status, actor
		 FROM dispensations WHERE subject_id=? ORDER BY visit_seq`, subjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDispensations(rows)
}

func (s *Store) ListOpenDispensationsBySubject(ctx context.Context, tx DBTX, subjectID string) ([]domain.Dispensation, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, subject_id, visit_code, visit_seq, kit_no, planned_date, dispensed_at,
		        out_of_window, out_of_order, returned_at, status, actor
		 FROM dispensations WHERE subject_id=? AND status='dispensed' ORDER BY visit_seq`, subjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDispensations(rows)
}

func (s *Store) MarkDispensationReturned(ctx context.Context, tx DBTX, id, returnedAt string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE dispensations SET status='returned', returned_at=? WHERE id=? AND status='dispensed'`,
		returnedAt, id)
	return err
}

func (s *Store) MarkDispensationQuarantined(ctx context.Context, tx DBTX, id string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE dispensations SET status='quarantined' WHERE id=? AND status='dispensed'`, id)
	return err
}

func scanDispensation(row *sql.Row) (*domain.Dispensation, error) {
	var d domain.Dispensation
	var oow, ooo int
	err := row.Scan(&d.ID, &d.SubjectID, &d.VisitCode, &d.VisitSeq, &d.KitNo, &d.PlannedDate,
		&d.DispensedAt, &oow, &ooo, &d.ReturnedAt, &d.Status, &d.Actor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.OutOfWindow = oow != 0
	d.OutOfOrder = ooo != 0
	return &d, nil
}

func scanDispensations(rows *sql.Rows) ([]domain.Dispensation, error) {
	var out []domain.Dispensation
	for rows.Next() {
		var d domain.Dispensation
		var oow, ooo int
		if err := rows.Scan(&d.ID, &d.SubjectID, &d.VisitCode, &d.VisitSeq, &d.KitNo, &d.PlannedDate,
			&d.DispensedAt, &oow, &ooo, &d.ReturnedAt, &d.Status, &d.Actor); err != nil {
			return nil, err
		}
		d.OutOfWindow = oow != 0
		d.OutOfOrder = ooo != 0
		out = append(out, d)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------- unblinding ---

func (s *Store) InsertUnblinding(ctx context.Context, tx DBTX, u *domain.EmergencyUnblinding) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO emergency_unblindings(id, subject_id, reason, group_code, unblinded_at, actor)
		 VALUES(?,?,?,?,?,?)`, u.ID, u.SubjectID, u.Reason, u.GroupCode, u.UnblindedAt, u.Actor)
	return err
}

func (s *Store) CountUnblindings(ctx context.Context, tx DBTX, subjectID string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM emergency_unblindings WHERE subject_id=?`, subjectID).Scan(&n)
	return n, err
}

func (s *Store) ListUnblindings(ctx context.Context) ([]domain.EmergencyUnblinding, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, subject_id, reason, group_code, unblinded_at, actor
		 FROM emergency_unblindings ORDER BY unblinded_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.EmergencyUnblinding
	for rows.Next() {
		var u domain.EmergencyUnblinding
		if err := rows.Scan(&u.ID, &u.SubjectID, &u.Reason, &u.GroupCode, &u.UnblindedAt, &u.Actor); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ audit ---

func (s *Store) InsertAudit(ctx context.Context, tx DBTX, e *domain.AuditEvent) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO audit_events(id, occurred_at, actor, action, entity_type, entity_id, detail)
		 VALUES(?,?,?,?,?,?,?)`,
		e.ID, e.OccurredAt, e.Actor, e.Action, e.EntityType, e.EntityID, e.Detail)
	return err
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]domain.AuditEvent, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, occurred_at, actor, action, entity_type, entity_id, detail
		 FROM audit_events ORDER BY rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AuditEvent
	for rows.Next() {
		var e domain.AuditEvent
		if err := rows.Scan(&e.ID, &e.OccurredAt, &e.Actor, &e.Action, &e.EntityType, &e.EntityID, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
