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

// SchemaVersion e a versao atual do schema do registro.
const SchemaVersion = 1

const timeLayout = "2006-01-02T15:04:05.000Z"

var (
	// ErrHashMismatch: o hash guardado nao e o hash do conteudo.
	ErrHashMismatch = errors.New("evidence: hash do registro nao confere")
	// ErrNotCanonical: os bytes recebidos nao sao a forma canonica do registro.
	ErrNotCanonical = errors.New("evidence: registro nao esta na forma canonica")
	// ErrSchema: schema ou campos invalidos.
	ErrSchema = errors.New("evidence: schema invalido")
)

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Record e um registro de evidencia (schema v1).
//
// O hash e o SHA-256 da forma canonica de todos os campos, exceto o proprio
// Hash. PrevHash fica vazio ate o encadeamento (T2.7) ser ligado; o campo ja
// existe para o schema nao mudar depois.
type Record struct {
	SchemaVersion int            `json:"schema_version"`
	ID            string         `json:"id"`
	Type          string         `json:"type"`
	CreatedAt     string         `json:"created_at"`
	PrevHash      string         `json:"prev_hash"`
	Body          map[string]any `json:"body"`
	Hash          string         `json:"hash"`
}

// New cria e sela um registro. O corpo so aceita os tipos de Canonical
// (sem numeros nao inteiros).
func New(id, typ string, at time.Time, prevHash string, body map[string]any) (*Record, error) {
	if id == "" || typ == "" {
		return nil, fmt.Errorf("%w: id e type sao obrigatorios", ErrSchema)
	}
	if prevHash != "" && !hexHash.MatchString(prevHash) {
		return nil, fmt.Errorf("%w: prev_hash deve ser vazio ou 64 hex minusculos", ErrSchema)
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

// ComputeHash devolve o SHA-256 (hex minusculo) da forma canonica do registro
// sem o campo hash.
func (r *Record) ComputeHash() (string, error) {
	canon, err := Canonical(r.asMap(false))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// Seal calcula o hash e o grava no registro.
func (r *Record) Seal() error {
	h, err := r.ComputeHash()
	if err != nil {
		return err
	}
	r.Hash = h
	return nil
}

// Verify recalcula o hash e compara com o guardado.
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

// MarshalCanonical devolve a forma canonica completa (com o hash). E essa a
// forma que vai para o banco e para a ancora.
func (r *Record) MarshalCanonical() ([]byte, error) {
	return Canonical(r.asMap(true))
}

// Parse le um registro da sua forma canonica. E estrito de proposito: campo
// desconhecido, versao de schema diferente e qualquer byte fora da forma
// canonica sao erros. Parse nao verifica o hash; use Verify, ou ParseAndVerify.
func Parse(data []byte) (*Record, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var r Record
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSchema, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: conteudo apos o registro", ErrSchema)
	}
	if r.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: schema_version %d nao suportada", ErrSchema, r.SchemaVersion)
	}
	if r.ID == "" || r.Type == "" || r.Body == nil {
		return nil, fmt.Errorf("%w: id, type e body sao obrigatorios", ErrSchema)
	}
	if _, err := time.Parse(timeLayout, r.CreatedAt); err != nil {
		return nil, fmt.Errorf("%w: created_at invalido", ErrSchema)
	}
	if r.PrevHash != "" && !hexHash.MatchString(r.PrevHash) {
		return nil, fmt.Errorf("%w: prev_hash invalido", ErrSchema)
	}
	if !hexHash.MatchString(r.Hash) {
		return nil, fmt.Errorf("%w: hash invalido", ErrSchema)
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

// ParseAndVerify faz Parse e Verify.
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
