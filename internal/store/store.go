// Package store persiste evidencias e chamadas brutas da Coingecko em SQLite.
//
// As duas tabelas sao somente-insercao: gatilhos do proprio banco recusam
// UPDATE e DELETE. Isso nao substitui a ancora na Solana (quem tem acesso ao
// arquivo pode apagar o banco inteiro), mas impede que o proprio codigo, por
// engano, reescreva o passado.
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

// ErrDuplicate: ja existe registro com esse id.
var ErrDuplicate = errors.New("store: id ja existe")

// ErrNotFound: nao ha registro com esse id.
var ErrNotFound = errors.New("store: nao encontrado")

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
CREATE TRIGGER IF NOT EXISTS evidence_no_update BEFORE UPDATE ON evidence
BEGIN SELECT RAISE(ABORT, 'evidence e imutavel: UPDATE proibido'); END;
CREATE TRIGGER IF NOT EXISTS evidence_no_delete BEFORE DELETE ON evidence
BEGIN SELECT RAISE(ABORT, 'evidence e imutavel: DELETE proibido'); END;
CREATE TRIGGER IF NOT EXISTS api_calls_no_update BEFORE UPDATE ON api_calls
BEGIN SELECT RAISE(ABORT, 'api_calls e imutavel: UPDATE proibido'); END;
CREATE TRIGGER IF NOT EXISTS api_calls_no_delete BEFORE DELETE ON api_calls
BEGIN SELECT RAISE(ABORT, 'api_calls e imutavel: DELETE proibido'); END;
`

// Store e o acesso ao banco. Implementa coingecko.Recorder.
type Store struct {
	db *sql.DB
}

var _ coingecko.Recorder = (*Store)(nil)

// Open abre (ou cria) o banco em path. Use ":memory:" nos testes.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		// ? # % quebrariam a URI "file:" e deixariam o caminho injetar parametros.
		if path == "" || strings.ContainsAny(path, "?#%") {
			return nil, errors.New("store: caminho do banco vazio ou com ? # %")
		}
		// O arquivo nasce 0600: o SQLite copia o modo do arquivo principal para
		// o -wal e o -shm, que guardam as ultimas decisoes e respostas brutas.
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, fmt.Errorf("store: criar o arquivo do banco: %w", err)
		}
		f.Close()
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if _, err := os.Stat(p); err == nil {
				if err := os.Chmod(p, 0o600); err != nil {
					return nil, fmt.Errorf("store: permissao de %s: %w", filepath.Base(p), err)
				}
			}
		}
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Uma conexao: ":memory:" e por conexao, e a escrita aqui e serial mesmo.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: criar schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close fecha o banco.
func (s *Store) Close() error { return s.db.Close() }

// AppendEvidence grava um registro depois de reverificar o hash. O que vai
// para o banco sao os bytes canonicos.
func (s *Store) AppendEvidence(ctx context.Context, r *evidence.Record) error {
	if err := r.Verify(); err != nil {
		return fmt.Errorf("store: registro %s recusado: %w", r.ID, err)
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

// GetEvidence le um registro e o reverifica: se o arquivo do banco foi
// adulterado por fora, o erro aparece aqui.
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

// ListEvidence devolve os registros na ordem de insercao, ja verificados.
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

// RecordCall grava uma chamada bruta da Coingecko (coingecko.Recorder).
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

// GetCall le uma chamada bruta e confere o hash do corpo.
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
		return nil, fmt.Errorf("store: chamada %s: %w", id, err)
	}
	return &c, nil
}

func mapErr(err error, id string) error {
	if err != nil && (containsAny(err.Error(), "UNIQUE constraint failed", "constraint failed: UNIQUE")) {
		return fmt.Errorf("%w: %s", ErrDuplicate, id)
	}
	return err
}

// LastEvidenceOfType devolve o registro mais recente de um tipo, ja
// verificado, ou ErrNotFound.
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

// ListEvidenceByTypeSince devolve, em ordem de insercao, os registros de um
// tipo com created_at >= since, ja verificados. created_at tem formato fixo,
// entao a comparacao de texto e a comparacao de tempo.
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

// GetEvidenceBytes devolve os bytes gravados do registro, SEM verificar nada.
// E para o `verify`, que precisa distinguir "nao existe" de "existe e foi
// adulterado"; quem so quer o registro confiavel usa GetEvidence.
func (s *Store) GetEvidenceBytes(ctx context.Context, id string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT record FROM evidence WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}
