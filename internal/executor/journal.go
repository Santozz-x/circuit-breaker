package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// The journal is the executor's own database. It is what makes a transfer
// happen at most once: the decision id is the key, a row is written BEFORE
// anything is signed, and the signature is written BEFORE anything is sent.
// So a row without a signature was never sent, and a row with one can always
// be looked up on the network.
//
// States:
//
//	reserved  -> the decision is taken; nothing was sent
//	signed    -> the signature exists; the outcome is not known yet
//	confirmed -> the transfer is on the network
//	failed    -> it did not happen and never will (a new decision is needed)
const (
	StateReserved  = "reserved"
	StateSigned    = "signed"
	StateConfirmed = "confirmed"
	StateFailed    = "failed"
)

// ErrAlreadyExecuted: the decision is already in the journal.
var ErrAlreadyExecuted = errors.New("executor: decision already taken by an earlier execution")

// ErrDailyLimit: the executor's own daily ceiling would be passed.
var ErrDailyLimit = errors.New("executor: executor daily limit reached")

const journalSchema = `
CREATE TABLE IF NOT EXISTS executions (
	decision_id TEXT PRIMARY KEY,
	state       TEXT NOT NULL,
	lamports    INTEGER NOT NULL,
	destination TEXT NOT NULL,
	signature   TEXT NOT NULL DEFAULT '',
	detail      TEXT NOT NULL DEFAULT '',
	day         TEXT NOT NULL,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS executions_no_delete BEFORE DELETE ON executions
BEGIN SELECT RAISE(ABORT, 'the execution journal is append-only'); END;
`

const journalTime = "2006-01-02T15:04:05.000Z"

// Entry is one row of the journal.
type Entry struct {
	DecisionID  string
	State       string
	Lamports    uint64
	Destination string
	Signature   string
	Detail      string
	CreatedAt   time.Time
}

// Journal is the executor's persistent state.
type Journal struct{ db *sql.DB }

// OpenJournal opens (or creates, 0600) the journal.
func OpenJournal(path string) (*Journal, error) {
	if path == "" || strings.ContainsAny(path, "?#%") {
		return nil, errors.New("executor: journal path is empty or contains ? # %")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("executor: journal: %w", err)
	}
	f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("executor: journal permission: %w", err)
	}
	// synchronous=FULL: the row must be on disk before the transfer is sent.
	// _txlock=immediate: two executors cannot both pass the daily check.
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(journalSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("executor: journal schema: %w", err)
	}
	return &Journal{db: db}, nil
}

// Close closes the journal.
func (j *Journal) Close() error { return j.db.Close() }

// Reserve takes the decision, atomically with the daily ceiling: every row of
// the day that has not failed counts, including the ones with unknown outcome.
func (j *Journal) Reserve(ctx context.Context, id, destination string, lamports, daily uint64, now time.Time) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE decision_id = ?`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrAlreadyExecuted
	}
	day := now.UTC().Format("2006-01-02")
	var spent uint64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(lamports), 0) FROM executions WHERE day = ? AND state != ?`,
		day, StateFailed).Scan(&spent); err != nil {
		return err
	}
	if lamports > daily || spent > daily-lamports {
		return ErrDailyLimit
	}
	ts := now.UTC().Format(journalTime)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO executions (decision_id, state, lamports, destination, day, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
		id, StateReserved, lamports, destination, day, ts, ts); err != nil {
		return err
	}
	return tx.Commit()
}

// Move changes the state of a row, only from the expected one. The signature is
// written once and never replaced.
func (j *Journal) Move(ctx context.Context, id, from, to, signature, detail string, now time.Time) error {
	res, err := j.db.ExecContext(ctx,
		`UPDATE executions SET state = ?, signature = CASE WHEN signature = '' THEN ? ELSE signature END,
		 detail = ?, updated_at = ? WHERE decision_id = ? AND state = ?`,
		to, signature, detail, now.UTC().Format(journalTime), id, from)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("executor: journal row %s is not in state %s", id, from)
	}
	return nil
}

// Get returns the row of a decision, or (nil, nil).
func (j *Journal) Get(ctx context.Context, id string) (*Entry, error) {
	rows, err := j.query(ctx, `WHERE decision_id = ?`, id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// Open returns the rows whose outcome is still open (reserved or signed).
func (j *Journal) Open(ctx context.Context) ([]Entry, error) {
	return j.query(ctx, `WHERE state IN (?, ?) ORDER BY created_at`, StateReserved, StateSigned)
}

func (j *Journal) query(ctx context.Context, where string, args ...any) ([]Entry, error) {
	rows, err := j.db.QueryContext(ctx,
		`SELECT decision_id, state, lamports, destination, signature, detail, created_at FROM executions `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var created string
		if err := rows.Scan(&e.DecisionID, &e.State, &e.Lamports, &e.Destination, &e.Signature, &e.Detail, &created); err != nil {
			return nil, err
		}
		if e.CreatedAt, err = time.Parse(journalTime, created); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
