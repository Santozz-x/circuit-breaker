// Package store persists evidence and raw Coingecko calls in SQLite.
//
// Both tables are insert-only: triggers in the database itself refuse UPDATE
// and DELETE. This does not replace the Solana anchor (whoever has access to
// the file can delete the whole database), but it stops our own code from
// rewriting the past by mistake.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
)

// ErrDuplicate: a record with this id already exists.
var ErrDuplicate = errors.New("store: id already exists")

// ErrNotFound: there is no record with this id.
var ErrNotFound = errors.New("store: not found")

const schema = `
CREATE TABLE IF NOT EXISTS evidence (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	id         TEXT NOT NULL UNIQUE,
	type       TEXT NOT NULL,
	created_at TEXT NOT NULL,
	prev_hash  TEXT NOT NULL,
	hash       TEXT NOT NULL UNIQUE,
	record     BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS api_calls (
	seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	id          TEXT NOT NULL UNIQUE,
	endpoint    TEXT NOT NULL,
	params      BLOB NOT NULL,
	fetched_at  TEXT NOT NULL,
	status      INTEGER NOT NULL,
	attempts    INTEGER NOT NULL,
	body        BLOB NOT NULL,
	body_sha256 TEXT NOT NULL,
	duration_ms INTEGER NOT NULL
);
-- The breaker state is the only mutable table: it is a cache of the present.
-- Every change of state is also an (immutable) evidence record.
CREATE TABLE IF NOT EXISTS breaker_state (
	asset TEXT PRIMARY KEY,
	state BLOB NOT NULL
);
CREATE TRIGGER IF NOT EXISTS evidence_no_update BEFORE UPDATE ON evidence
BEGIN SELECT RAISE(ABORT, 'evidence is immutable: UPDATE forbidden'); END;
CREATE TRIGGER IF NOT EXISTS evidence_no_delete BEFORE DELETE ON evidence
BEGIN SELECT RAISE(ABORT, 'evidence is immutable: DELETE forbidden'); END;
CREATE TRIGGER IF NOT EXISTS api_calls_no_update BEFORE UPDATE ON api_calls
BEGIN SELECT RAISE(ABORT, 'api_calls is immutable: UPDATE forbidden'); END;
CREATE TRIGGER IF NOT EXISTS api_calls_no_delete BEFORE DELETE ON api_calls
BEGIN SELECT RAISE(ABORT, 'api_calls is immutable: DELETE forbidden'); END;
`

// Store is the access to the database. It implements coingecko.Recorder.
type Store struct {
	db *sql.DB
}

var _ coingecko.Recorder = (*Store)(nil)

// Open opens (or creates) the database at path. Use ":memory:" in tests.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		// ? # % would break the "file:" URI and let the path inject parameters.
		if path == "" || strings.ContainsAny(path, "?#%") {
			return nil, errors.New("store: database path is empty or contains ? # %")
		}
		// The file is created 0600: SQLite copies the mode of the main file to
		// -wal and -shm, which hold the latest decisions and raw responses.
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, fmt.Errorf("store: creating the database file: %w", err)
		}
		f.Close()
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if _, err := os.Stat(p); err == nil {
				if err := os.Chmod(p, 0o600); err != nil {
					return nil, fmt.Errorf("store: permission of %s: %w", filepath.Base(p), err)
				}
			}
		}
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: ":memory:" is per connection, and writes here are serial anyway.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: creating schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// AppendEvidence stores a record after re-verifying its hash. What goes into
// the database are the canonical bytes.
func (s *Store) AppendEvidence(ctx context.Context, r *evidence.Record) error {
	if err := r.Verify(); err != nil {
		return fmt.Errorf("store: record %s refused: %w", r.ID, err)
	}
	data, err := r.MarshalCanonical()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO evidence (id, type, created_at, prev_hash, hash, record) VALUES (?,?,?,?,?,?)`,
		r.ID, r.Type, r.CreatedAt, r.PrevHash, r.Hash, data)
	if err != nil {
		return mapErr(err, r.ID)
	}
	return nil
}

// GetEvidence reads a record and re-verifies it: if the database file was
// tampered with from outside, the error shows up here.
func (s *Store) GetEvidence(ctx context.Context, id string) (*evidence.Record, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT record FROM evidence WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return evidence.ParseAndVerify(data)
}

// ListEvidence returns the records in insertion order, already verified.
func (s *Store) ListEvidence(ctx context.Context) ([]*evidence.Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT record FROM evidence ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*evidence.Record
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		r, err := evidence.ParseAndVerify(data)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordCall stores a raw Coingecko call (coingecko.Recorder).
func (s *Store) RecordCall(ctx context.Context, c coingecko.CallRecord) error {
	params, err := evidence.Canonical(paramsAsAny(c.Params))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO api_calls (id, endpoint, params, fetched_at, status, attempts, body, body_sha256, duration_ms)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		c.ID, c.Endpoint, params, c.FetchedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		c.Status, c.Attempts, c.Body, c.BodySHA256, c.DurationMs)
	if err != nil {
		return mapErr(err, c.ID)
	}
	return nil
}

// GetCall reads a raw call and checks the body hash.
func (s *Store) GetCall(ctx context.Context, id string) (*coingecko.CallRecord, error) {
	var (
		c       coingecko.CallRecord
		params  []byte
		fetched string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, endpoint, params, fetched_at, status, attempts, body, body_sha256, duration_ms FROM api_calls WHERE id = ?`, id).
		Scan(&c.ID, &c.Endpoint, &params, &fetched, &c.Status, &c.Attempts, &c.Body, &c.BodySHA256, &c.DurationMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if c.FetchedAt, err = time.Parse("2006-01-02T15:04:05.000Z", fetched); err != nil {
		return nil, err
	}
	if c.Params, err = decodeParams(params); err != nil {
		return nil, err
	}
	if err := c.VerifyBody(); err != nil {
		return nil, fmt.Errorf("store: call %s: %w", id, err)
	}
	return &c, nil
}

func mapErr(err error, id string) error {
	if err != nil && (containsAny(err.Error(), "UNIQUE constraint failed", "constraint failed: UNIQUE")) {
		return fmt.Errorf("%w: %s", ErrDuplicate, id)
	}
	return err
}

// LastEvidenceOfType returns the most recent record of a type, already
// verified, or ErrNotFound.
func (s *Store) LastEvidenceOfType(ctx context.Context, typ string) (*evidence.Record, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT record FROM evidence WHERE type = ? ORDER BY seq DESC LIMIT 1`, typ).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return evidence.ParseAndVerify(data)
}

// ListEvidenceByTypeSince returns, in insertion order, the records of a type
// with created_at >= since, already verified. created_at has a fixed format,
// so the text comparison is the time comparison.
func (s *Store) ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT record FROM evidence WHERE type = ? AND created_at >= ? ORDER BY seq`,
		typ, since.UTC().Format("2006-01-02T15:04:05.000Z"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*evidence.Record
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		r, err := evidence.ParseAndVerify(data)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetEvidenceBytes returns the stored bytes of the record, verifying NOTHING.
// It is meant for `verify`, which needs to tell "does not exist" apart from
// "exists and was tampered with"; whoever only wants the trusted record uses
// GetEvidence.
func (s *Store) GetEvidenceBytes(ctx context.Context, id string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT record FROM evidence WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}

// LoadBreakerState reads the persisted breaker state of an asset.
func (s *Store) LoadBreakerState(ctx context.Context, asset string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT state FROM breaker_state WHERE asset = ?`, asset).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}

// SaveBreakerState stores the breaker state of an asset.
func (s *Store) SaveBreakerState(ctx context.Context, asset string, data []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO breaker_state (asset, state) VALUES (?,?)
		ON CONFLICT(asset) DO UPDATE SET state = excluded.state`, asset, data)
	return err
}
