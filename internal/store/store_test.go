package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
)

var ctx = context.Background()

func newRec(t *testing.T, id string) *evidence.Record {
	t.Helper()
	r, err := evidence.New(id, "decision", time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), "",
		map[string]any{"asset": "SOL", "amount_lamports": int64(1000)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newCall(id string, body string) coingecko.CallRecord {
	c := coingecko.CallRecord{
		ID: id, Endpoint: "/ping", Params: map[string]string{"ids": "solana"},
		FetchedAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), Status: 200, Attempts: 1,
		Body: []byte(body), DurationMs: 12,
	}
	// hash calculado pelo proprio pacote via cliente real nao cabe aqui; usa VerifyBody ao contrario:
	c.BodySHA256 = hashHex(c.Body)
	return c
}

func TestEvidenciaIdaEVolta(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := newRec(t, "dec_1")
	if err := s.AppendEvidence(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetEvidence(ctx, "dec_1")
	if err != nil || got.Hash != r.Hash {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if _, err := s.GetEvidence(ctx, "nao_existe"); !errors.Is(err, ErrNotFound) {
		t.Errorf("esperava ErrNotFound: %v", err)
	}
	if err := s.AppendEvidence(ctx, r); !errors.Is(err, ErrDuplicate) {
		t.Errorf("esperava ErrDuplicate: %v", err)
	}
}

func TestRecusaRegistroComHashErrado(t *testing.T) {
	s, _ := Open(":memory:")
	defer s.Close()
	r := newRec(t, "dec_1")
	r.Body["amount_lamports"] = int64(999999) // mexeu depois de selar
	if err := s.AppendEvidence(ctx, r); !errors.Is(err, evidence.ErrHashMismatch) {
		t.Fatalf("esperava ErrHashMismatch: %v", err)
	}
}

func TestImutabilidade(t *testing.T) {
	s, _ := Open(":memory:")
	defer s.Close()
	if err := s.AppendEvidence(ctx, newRec(t, "dec_1")); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordCall(ctx, newCall("cg_1", `{}`)); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE evidence SET type = 'x'`,
		`DELETE FROM evidence`,
		`UPDATE api_calls SET body = x'00'`,
		`DELETE FROM api_calls`,
	} {
		_, err := s.db.Exec(q)
		if err == nil || !strings.Contains(err.Error(), "imutavel") {
			t.Errorf("%q deveria ser recusado pelo gatilho, veio %v", q, err)
		}
	}
	// E os dados continuam la.
	if _, err := s.GetEvidence(ctx, "dec_1"); err != nil {
		t.Error(err)
	}
	if _, err := s.GetCall(ctx, "cg_1"); err != nil {
		t.Error(err)
	}
}

func TestListaEmOrdemDeInsercao(t *testing.T) {
	s, _ := Open(":memory:")
	defer s.Close()
	for _, id := range []string{"b", "a", "c"} {
		if err := s.AppendEvidence(ctx, newRec(t, id)); err != nil {
			t.Fatal(err)
		}
	}
	// Mesmo conteudo e tempo geram o mesmo hash; ids diferentes mudam o hash.
	list, err := s.ListEvidence(ctx)
	if err != nil || len(list) != 3 || list[0].ID != "b" || list[1].ID != "a" || list[2].ID != "c" {
		t.Fatalf("lista: %v err=%v", list, err)
	}
}

func TestChamadaBrutaPreservaOsBytes(t *testing.T) {
	s, _ := Open(":memory:")
	defer s.Close()
	body := "{ \"a\": 1 }\n\x00\xff" // nao reformata, nao exige UTF-8
	if err := s.RecordCall(ctx, newCall("cg_1", body)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetCall(ctx, "cg_1")
	if err != nil || string(got.Body) != body || got.Params["ids"] != "solana" || got.Endpoint != "/ping" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if err := s.RecordCall(ctx, newCall("cg_1", body)); !errors.Is(err, ErrDuplicate) {
		t.Errorf("esperava ErrDuplicate: %v", err)
	}
}

// Adulteracao por fora do codigo (acesso direto ao arquivo): a leitura tem que
// acusar. O gatilho e removido de proposito para simular quem tem o arquivo.
func TestLeituraAcusaAdulteracaoPorFora(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AppendEvidence(ctx, newRec(t, "dec_1")); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordCall(ctx, newCall("cg_1", `{"p":1}`)); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TRIGGER evidence_no_update`, `DROP TRIGGER api_calls_no_update`,
		`UPDATE evidence SET record = replace(record, 'SOL', 'XYZ')`,
		`UPDATE api_calls SET body = x'7b2270223a397d'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.GetEvidence(ctx, "dec_1"); err == nil {
		t.Error("evidencia adulterada deveria falhar na leitura")
	}
	if _, err := s.GetCall(ctx, "cg_1"); !errors.Is(err, coingecko.ErrBodyHashMismatch) {
		t.Errorf("chamada adulterada: %v", err)
	}
}

func TestPersisteEmDisco(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvidence(ctx, newRec(t, "dec_1")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.GetEvidence(ctx, "dec_1"); err != nil {
		t.Fatalf("depois de reabrir: %v", err)
	}
}

func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestCaminhoDoBancoComCaracteresDeURIERecusado(t *testing.T) {
	for _, p := range []string{"", "x.db?mode=ro", "a#b.db", "a%20b.db"} {
		if s, err := Open(p); err == nil {
			s.Close()
			t.Errorf("%q deveria ser recusado", p)
		}
	}
}
