package evidence

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

func decode(t *testing.T, s string) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("json invalido no teste: %v", err)
	}
	return v
}

func TestCanonicalOrdenaChavesERemoveEspacos(t *testing.T) {
	v := decode(t, `{ "b": 1, "a": [true, null, "x"], "c": {"z": 0, "y": false} }`)
	got, err := Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":[true,null,"x"],"b":1,"c":{"y":false,"z":0}}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestCanonicalMesmoConteudoOrdemDiferenteDaOsMesmosBytes(t *testing.T) {
	a, _ := Canonical(decode(t, `{"x":1,"y":{"p":"1","q":"2"},"z":[1,2]}`))
	b, _ := Canonical(decode(t, `{"z":[1,2],"y":{"q":"2","p":"1"},"x":1}`))
	if !bytes.Equal(a, b) {
		t.Fatalf("bytes diferentes:\n%s\n%s", a, b)
	}
}

// A ordem por unidades UTF-16 difere da ordem por bytes UTF-8: U+1F600 (par
// substituto D83D DE00) vem antes de U+FF5E em UTF-16, e depois em UTF-8.
func TestCanonicalOrdemUTF16(t *testing.T) {
	v := map[string]any{"～": int64(1), "\U0001F600": int64(2)}
	got, err := Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"\U0001F600\":2,\"～\":1}"
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Trecho do exemplo do RFC 8785 (sem os numeros de ponto flutuante, que o
// projeto rejeita de proposito).
func TestCanonicalStringsDoRFC8785(t *testing.T) {
	decoded := "€$\x0f\nA'B\"\\\\\"/"
	v := map[string]any{"string": decoded, "literals": []any{nil, true, false}}
	got, err := Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"literals\":[null,true,false],\"string\":\"€$\\u000f\\nA'B\\\"\\\\\\\\\\\"/\"}"
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestCanonicalEscapes(t *testing.T) {
	s := "a\"b\\c\n\r\t\b\f\x01\x1f\x7f/é"
	got, err := Canonical(s)
	if err != nil {
		t.Fatal(err)
	}
	want := "\"a\\\"b\\\\c\\n\\r\\t\\b\\f\\u0001\\u001f\x7f/é\""
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCanonicalRejeitaNumerosNaoInteiros(t *testing.T) {
	for _, v := range []any{float64(1.5), float64(2), float32(1), json.Number("1.5"), json.Number("1e3"), json.Number("10E0")} {
		if _, err := Canonical(v); !errors.Is(err, ErrFloat) {
			t.Errorf("%#v: esperava ErrFloat, veio %v", v, err)
		}
	}
	if _, err := Canonical(map[string]any{"preco": json.Number("59.5")}); !errors.Is(err, ErrFloat) {
		t.Errorf("float aninhado: esperava ErrFloat, veio %v", err)
	}
}

func TestCanonicalIntervaloSeguro(t *testing.T) {
	if got, err := Canonical(int64(9007199254740991)); err != nil || string(got) != "9007199254740991" {
		t.Errorf("limite deveria passar: %s %v", got, err)
	}
	for _, v := range []any{int64(9007199254740992), int64(-9007199254740992), uint64(1 << 60), json.Number("99999999999999999999")} {
		if _, err := Canonical(v); !errors.Is(err, ErrIntRange) {
			t.Errorf("%#v: esperava ErrIntRange, veio %v", v, err)
		}
	}
}

func TestCanonicalRejeitaUTF8Invalido(t *testing.T) {
	if _, err := Canonical("ok\xff"); !errors.Is(err, ErrInvalidUTF8) {
		t.Errorf("valor: %v", err)
	}
	if _, err := Canonical(map[string]any{"k\xff": "v"}); !errors.Is(err, ErrInvalidUTF8) {
		t.Errorf("chave: %v", err)
	}
}

func TestCanonicalStructEMapaTipado(t *testing.T) {
	type item struct {
		Nome  string   `json:"nome"`
		Itens []string `json:"itens"`
		N     int      `json:"n"`
	}
	got, err := Canonical(item{Nome: "a", Itens: []string{"y", "x"}, N: 3})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"itens":["y","x"],"n":3,"nome":"a"}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	type comFloat struct {
		P float64 `json:"p"`
	}
	if _, err := Canonical(comFloat{P: 1.25}); !errors.Is(err, ErrFloat) {
		t.Errorf("struct com float: %v", err)
	}
}
