package evidence

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var refTime = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func refRecord(t *testing.T) *Record {
	t.Helper()
	r, err := New("dec_test_0001", "decision", refTime, "", map[string]any{
		"asset":           "SOL",
		"amount_lamports": int64(1000),
		"approved":        true,
		"note":            "€",
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// O hash esperado foi calculado fora do Go (Python hashlib) sobre a forma
// canonica escrita a mao abaixo.
const (
	refCanonSemHash = `{"body":{"amount_lamports":1000,"approved":true,"asset":"SOL","note":"` + "€" + `"},"created_at":"2026-12-08T12:00:00.000Z","id":"dec_test_0001","prev_hash":"","schema_version":1,"type":"decision"}`
	refHash         = "246bf3519238d78ce65b8b31df18370ea5b4d81c918ac069af9d4f5c93b26004"
)

func TestRegistroDeReferencia(t *testing.T) {
	r := refRecord(t)
	if r.Hash != refHash {
		t.Fatalf("hash %s, esperado %s", r.Hash, refHash)
	}
	got, err := r.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	// "hash" ordena entre "created_at" e "id".
	want := strings.Replace(refCanonSemHash, `"id":`, `"hash":"`+refHash+`","id":`, 1)
	if string(got) != want {
		t.Fatalf("forma canonica\n got %s\nwant %s", got, want)
	}
}

func TestIdaEVolta(t *testing.T) {
	r := refRecord(t)
	data, err := r.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseAndVerify(data)
	if err != nil {
		t.Fatalf("ParseAndVerify: %v", err)
	}
	if back.Hash != r.Hash || back.ID != r.ID || back.CreatedAt != r.CreatedAt {
		t.Fatalf("campos divergem: %+v", back)
	}
	if string(back.Body["asset"].(string)) != "SOL" || back.Body["approved"] != true {
		t.Fatalf("corpo divergiu: %+v", back.Body)
	}
}

// Criterio de aceite da T2.2: qualquer byte alterado deve ser detectado, seja
// como erro de parse (nao canonico, schema) ou como hash que nao confere.
func TestQualquerByteAlteradoEDetectado(t *testing.T) {
	data, err := refRecord(t).MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	var parseErr, hashErr int
	for i := range data {
		mut := append([]byte(nil), data...)
		if mut[i] == 'Z' {
			mut[i] = 'Y'
		} else {
			mut[i] = 'Z'
		}
		r, err := Parse(mut)
		if err != nil {
			parseErr++
			continue
		}
		if err := r.Verify(); err == nil {
			t.Fatalf("byte %d (%q -> %q) passou sem ser detectado:\n%s", i, data[i], mut[i], mut)
		}
		hashErr++
	}
	t.Logf("%d bytes testados: %d detectados no parse, %d no hash", len(data), parseErr, hashErr)
	if parseErr+hashErr != len(data) {
		t.Fatal("contagem inconsistente")
	}
}

func TestHashMudaComQualquerCampo(t *testing.T) {
	base := refRecord(t).Hash
	cases := map[string]func() (*Record, error){
		"id":   func() (*Record, error) { return New("dec_test_0002", "decision", refTime, "", refBody()) },
		"type": func() (*Record, error) { return New("dec_test_0001", "outro", refTime, "", refBody()) },
		"tempo": func() (*Record, error) {
			return New("dec_test_0001", "decision", refTime.Add(time.Millisecond), "", refBody())
		},
		"prev": func() (*Record, error) {
			return New("dec_test_0001", "decision", refTime, strings.Repeat("a", 64), refBody())
		},
		"corpo": func() (*Record, error) {
			b := refBody()
			b["asset"] = "USDC"
			return New("dec_test_0001", "decision", refTime, "", b)
		},
		"inteiro": func() (*Record, error) {
			b := refBody()
			b["amount_lamports"] = int64(1001)
			return New("dec_test_0001", "decision", refTime, "", b)
		},
	}
	for nome, f := range cases {
		r, err := f()
		if err != nil {
			t.Fatalf("%s: %v", nome, err)
		}
		if r.Hash == base {
			t.Errorf("%s: hash nao mudou", nome)
		}
	}
}

func refBody() map[string]any {
	return map[string]any{"asset": "SOL", "amount_lamports": int64(1000), "approved": true, "note": "€"}
}

func TestCorpoComFloatERejeitado(t *testing.T) {
	_, err := New("x", "decision", refTime, "", map[string]any{"preco": 59.5})
	if !errors.Is(err, ErrFloat) {
		t.Fatalf("esperava ErrFloat, veio %v", err)
	}
}

func TestEntradasInvalidas(t *testing.T) {
	if _, err := New("", "decision", refTime, "", nil); !errors.Is(err, ErrSchema) {
		t.Errorf("id vazio: %v", err)
	}
	if _, err := New("x", "", refTime, "", nil); !errors.Is(err, ErrSchema) {
		t.Errorf("type vazio: %v", err)
	}
	if _, err := New("x", "t", refTime, "XYZ", nil); !errors.Is(err, ErrSchema) {
		t.Errorf("prev_hash invalido: %v", err)
	}
}

func TestParseRejeitaCampoExtraEVersaoDesconhecida(t *testing.T) {
	data, _ := refRecord(t).MarshalCanonical()
	extra := strings.Replace(string(data), `{"body"`, `{"extra":1,"body"`, 1)
	if _, err := Parse([]byte(extra)); err == nil {
		t.Error("campo extra deveria falhar")
	}
	v2 := strings.Replace(string(data), `"schema_version":1`, `"schema_version":2`, 1)
	if _, err := Parse([]byte(v2)); !errors.Is(err, ErrSchema) {
		t.Errorf("versao 2: %v", err)
	}
	if _, err := Parse(append(append([]byte(nil), data...), '\n')); err == nil {
		t.Error("byte extra no fim deveria falhar")
	}
	if _, err := Parse(append(append([]byte(nil), data...), []byte(`{}`)...)); err == nil {
		t.Error("segundo documento deveria falhar")
	}
}

func TestParseFormaNaoCanonica(t *testing.T) {
	data, _ := refRecord(t).MarshalCanonical()
	espaco := strings.Replace(string(data), `{"body"`, `{ "body"`, 1)
	if _, err := Parse([]byte(espaco)); !errors.Is(err, ErrNotCanonical) {
		t.Errorf("espaco extra: %v", err)
	}
}
