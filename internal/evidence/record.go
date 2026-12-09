package evidence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

// SchemaVersion is the current version of the record schema.
const SchemaVersion = 1

const timeLayout = "2006-01-02T15:04:05.000Z"

var (
	// ErrHashMismatch: the stored hash is not the hash of the content.
	ErrHashMismatch = errors.New("evidence: record hash does not match")
	// ErrNotCanonical: the received bytes are not the canonical form of the record.
	ErrNotCanonical = errors.New("evidence: record is not in canonical form")
	// ErrSchema: invalid schema or fields.
	ErrSchema = errors.New("evidence: invalid schema")
)

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Record is an evidence record (schema v1).
//
// The hash is the SHA-256 of the canonical form of every field except Hash
// itself. PrevHash stays empty until chaining (T2.7) is wired in; the field
// already exists so the schema does not change later.
type Record struct {
	SchemaVersion int            `json:"schema_version"`
	ID            string         `json:"id"`
	Type          string         `json:"type"`
	CreatedAt     string         `json:"created_at"`
	PrevHash      string         `json:"prev_hash"`
	Body          map[string]any `json:"body"`
	Hash          string         `json:"hash"`
}

// New creates and seals a record. The body only accepts the types of Canonical
// (no non-integer numbers).
func New(id, typ string, at time.Time, prevHash string, body map[string]any) (*Record, error) {
	if id == "" || typ == "" {
		return nil, fmt.Errorf("%w: id and type are required", ErrSchema)
	}
	if prevHash != "" && !hexHash.MatchString(prevHash) {
		return nil, fmt.Errorf("%w: prev_hash must be empty or 64 lowercase hex characters", ErrSchema)
	}
	if body == nil {
		body = map[string]any{}
	}
	r := &Record{
		SchemaVersion: SchemaVersion,
		ID:            id,
		Type:          typ,
		CreatedAt:     at.UTC().Format(timeLayout),
		PrevHash:      prevHash,
		Body:          body,
	}
	if err := r.Seal(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Record) asMap(withHash bool) map[string]any {
	m := map[string]any{
		"schema_version": int64(r.SchemaVersion),
		"id":             r.ID,
		"type":           r.Type,
		"created_at":     r.CreatedAt,
		"prev_hash":      r.PrevHash,
		"body":           r.Body,
	}
	if withHash {
		m["hash"] = r.Hash
	}
	return m
}

// ComputeHash returns the SHA-256 (lowercase hex) of the canonical form of the
// record without the hash field.
func (r *Record) ComputeHash() (string, error) {
	canon, err := Canonical(r.asMap(false))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// Seal computes the hash and stores it in the record.
func (r *Record) Seal() error {
	h, err := r.ComputeHash()
	if err != nil {
		return err
	}
	r.Hash = h
	return nil
}

// Verify recomputes the hash and compares it with the stored one.
func (r *Record) Verify() error {
	h, err := r.ComputeHash()
	if err != nil {
		return err
	}
	if h != r.Hash {
		return ErrHashMismatch
	}
	return nil
}

// MarshalCanonical returns the full canonical form (with the hash). This is
// the form that goes to the database and to the anchor.
func (r *Record) MarshalCanonical() ([]byte, error) {
	return Canonical(r.asMap(true))
}

// Parse reads a record from its canonical form. It is strict on purpose: an
// unknown field, a different schema version and any byte outside the canonical
// form are errors. Parse does not verify the hash; use Verify or ParseAndVerify.
func Parse(data []byte) (*Record, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var r Record
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSchema, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: content after the record", ErrSchema)
	}
	if r.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: schema_version %d not supported", ErrSchema, r.SchemaVersion)
	}
	if r.ID == "" || r.Type == "" || r.Body == nil {
		return nil, fmt.Errorf("%w: id, type and body are required", ErrSchema)
	}
	if _, err := time.Parse(timeLayout, r.CreatedAt); err != nil {
		return nil, fmt.Errorf("%w: invalid created_at", ErrSchema)
	}
	if r.PrevHash != "" && !hexHash.MatchString(r.PrevHash) {
		return nil, fmt.Errorf("%w: invalid prev_hash", ErrSchema)
	}
	if !hexHash.MatchString(r.Hash) {
		return nil, fmt.Errorf("%w: invalid hash", ErrSchema)
	}
	canon, err := r.MarshalCanonical()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSchema, err)
	}
	if !bytes.Equal(canon, data) {
		return nil, ErrNotCanonical
	}
	return &r, nil
}

// ParseAndVerify does Parse and Verify.
func ParseAndVerify(data []byte) (*Record, error) {
	r, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if err := r.Verify(); err != nil {
		return r, err
	}
	return r, nil
}
