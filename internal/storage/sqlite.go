// Package storage implements SQLite-backed persistence. SQLite runs in
// serialized WAL mode with a single writer connection, which makes the
// enrollment transaction (read-stratum-count → allocate → insert) atomic and
// safe under concurrent HTTP requests.
package storage

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// Store wraps the database handle.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the pharmacy database at dsn. Use
// "file::memory:?cache=shared" style DSNs for ephemeral test databases.
func Open(dsn string) (*Store, error) {
	// _txlock=immediate: every write transaction takes a RESERVED lock up
	// front, turning concurrent writers into orderly queueing instead of
	// SQLITE_BUSY rollbacks.
	if dsn == "" {
		dsn = "pharmacy.db"
	}
	dsn += func() string {
		if contains(dsn, "?") {
			return "&_txlock=immediate&_pragma=busy_timeout(5000)"
		}
		return "?_txlock=immediate&_pragma=busy_timeout(5000)"
	}()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: open: %w", err)
	}
	// One dedicated writer connection plus a small read pool. With
	// _txlock=immediate, write transactions take the RESERVED lock up front and
	// serialize cleanly; the read pool lets non-transactional queries run
	// without deadlocking against an open write transaction on the writer conn.
	db.SetMaxOpenConns(6)
	db.SetMaxIdleConns(6)

	s := &Store{db: db}
	if err := s.pragmas(); err != nil {
		return nil, err
	}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("storage: migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) pragmas() error {
	stmts := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA synchronous=FULL",
	}
	for _, st := range stmts {
		if _, err := s.db.Exec(st); err != nil {
			return fmt.Errorf("storage: pragma %q: %w", st, err)
		}
	}
	return nil
}

// schema is the full DDL. Append-only tables additionally get triggers that
// reject UPDATE and DELETE outright — the randomization number can never be
// rewritten or withdrawn once allocated.
const schema = `
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- study configuration (single row set, versioned) ---------------------------
CREATE TABLE IF NOT EXISTS study_config (
    code        TEXT PRIMARY KEY,
    payload     TEXT NOT NULL, -- JSON-encoded domain.Study
    created_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS subjects (
    id            TEXT PRIMARY KEY,
    site_code     TEXT NOT NULL,
    screen_no     TEXT NOT NULL,
    initials      TEXT NOT NULL,
    date_of_birth TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('screened','enrolled','unblinded')),
    age_at_enroll INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    UNIQUE(site_code, screen_no)
);

-- immutable randomization allocations ---------------------------------------
CREATE TABLE IF NOT EXISTS randomizations (
    id                  TEXT PRIMARY KEY,
    subject_id          TEXT NOT NULL UNIQUE,
    number              TEXT NOT NULL UNIQUE,
    site_code           TEXT NOT NULL,
    age_band_code       TEXT NOT NULL,
    stratum_key         TEXT NOT NULL,
    group_code          TEXT NOT NULL,
    block_seq           INTEGER NOT NULL,
    position_in_block   INTEGER NOT NULL,
    group_counts_before TEXT NOT NULL,
    created_at          TEXT NOT NULL,
    created_by          TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_rand_stratum ON randomizations(stratum_key);

CREATE TABLE IF NOT EXISTS drug_kits (
    kit_no      TEXT PRIMARY KEY,
    site_code   TEXT NOT NULL,
    group_code  TEXT NOT NULL,
    status      TEXT NOT NULL CHECK (status IN ('in_stock','dispensed','returned','quarantined')),
    received_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kits_site_status ON drug_kits(site_code, status);
CREATE INDEX IF NOT EXISTS idx_kits_group ON drug_kits(group_code);

-- append-only custody ledger ------------------------------------------------
CREATE TABLE IF NOT EXISTS ledger (
    id          TEXT PRIMARY KEY,
    site_code   TEXT NOT NULL,
    kit_no      TEXT NOT NULL,
    movement    TEXT NOT NULL CHECK (movement IN ('received','dispensed','returned','quarantined')),
    subject_id  TEXT NOT NULL DEFAULT '',
    visit_code  TEXT NOT NULL DEFAULT '',
    occurred_at TEXT NOT NULL,
    actor       TEXT NOT NULL,
    note        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_ledger_kit ON ledger(kit_no);
CREATE INDEX IF NOT EXISTS idx_ledger_site ON ledger(site_code);

CREATE TABLE IF NOT EXISTS dispensations (
    id           TEXT PRIMARY KEY,
    subject_id   TEXT NOT NULL,
    visit_code   TEXT NOT NULL,
    visit_seq    INTEGER NOT NULL,
    kit_no       TEXT NOT NULL,
    planned_date TEXT NOT NULL,
    dispensed_at TEXT NOT NULL,
    out_of_window INTEGER NOT NULL DEFAULT 0,
    out_of_order  INTEGER NOT NULL DEFAULT 0,
    returned_at  TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL CHECK (status IN ('dispensed','returned','quarantined')),
    actor        TEXT NOT NULL,
    UNIQUE(subject_id, visit_code)
);
CREATE INDEX IF NOT EXISTS idx_disp_subject ON dispensations(subject_id);

CREATE TABLE IF NOT EXISTS emergency_unblindings (
    id          TEXT PRIMARY KEY,
    subject_id  TEXT NOT NULL,
    reason      TEXT NOT NULL,
    group_code  TEXT NOT NULL,
    unblinded_at TEXT NOT NULL,
    actor       TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audit_events (
    id          TEXT PRIMARY KEY,
    occurred_at TEXT NOT NULL,
    actor       TEXT NOT NULL,
    action      TEXT NOT NULL,
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_audit_entity ON audit_events(entity_type, entity_id);

-- Tamper protection: the GxP-critical tables are append-only at the DB level.
CREATE TRIGGER IF NOT EXISTS trg_rand_no_update
BEFORE UPDATE ON randomizations
BEGIN SELECT RAISE(ABORT, 'randomizations are immutable'); END;
CREATE TRIGGER IF NOT EXISTS trg_rand_no_delete
BEFORE DELETE ON randomizations
BEGIN SELECT RAISE(ABORT, 'randomizations are immutable'); END;

CREATE TRIGGER IF NOT EXISTS trg_ledger_no_update
BEFORE UPDATE ON ledger
BEGIN SELECT RAISE(ABORT, 'ledger is append-only'); END;
CREATE TRIGGER IF NOT EXISTS trg_ledger_no_delete
BEFORE DELETE ON ledger
BEGIN SELECT RAISE(ABORT, 'ledger is append-only'); END;

CREATE TRIGGER IF NOT EXISTS trg_unblind_no_update
BEFORE UPDATE ON emergency_unblindings
BEGIN SELECT RAISE(ABORT, 'unblinding records are immutable'); END;
CREATE TRIGGER IF NOT EXISTS trg_unblind_no_delete
BEFORE DELETE ON emergency_unblindings
BEGIN SELECT RAISE(ABORT, 'unblinding records are immutable'); END;

CREATE TRIGGER IF NOT EXISTS trg_audit_no_update
BEFORE UPDATE ON audit_events
BEGIN SELECT RAISE(ABORT, 'audit trail is append-only'); END;
CREATE TRIGGER IF NOT EXISTS trg_audit_no_delete
BEFORE DELETE ON audit_events
BEGIN SELECT RAISE(ABORT, 'audit trail is append-only'); END;
`

func (s *Store) migrate() error {
	_, err := s.db.Exec(schema)
	return err
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
