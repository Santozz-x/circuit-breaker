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
		t.Fatalf("invalid JSON in test: %v", err)
	}
	return v
}

func TestCanonicalSortsKeysAndRemovesWhitespace(t *testing.T) {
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

func TestCanonicalSameContentDifferentOrderGivesSameBytes(t *testing.T) {
	a, _ := Canonical(decode(t, `{"x":1,"y":{"p":"1","q":"2"},"z":[1,2]}`))
	b, _ := Canonical(decode(t, `{"z":[1,2],"y":{"q":"2","p":"1"},"x":1}`))
	if !bytes.Equal(a, b) {
		t.Fatalf("different bytes:\n%s\n%s", a, b)
	}
}

// UTF-16 code unit order differs from UTF-8 byte order: U+1F600 (surrogate
// pair D83D DE00) comes before U+FF5E in UTF-16, and after it in UTF-8.
func TestCanonicalUTF16Order(t *testing.T) {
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

// Excerpt of the RFC 8785 example (without the floating-point numbers, which
// the project rejects on purpose).
func TestCanonicalRFC8785Strings(t *testing.T) {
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

func TestCanonicalRejectsNonIntegerNumbers(t *testing.T) {
	for _, v := range []any{float64(1.5), float64(2), float32(1), json.Number("1.5"), json.Number("1e3"), json.Number("10E0")} {
		if _, err := Canonical(v); !errors.Is(err, ErrFloat) {
			t.Errorf("%#v: expected ErrFloat, got %v", v, err)
		}
	}
	if _, err := Canonical(map[string]any{"price": json.Number("59.5")}); !errors.Is(err, ErrFloat) {
		t.Errorf("nested float: expected ErrFloat, got %v", err)
	}
}

func TestCanonicalSafeRange(t *testing.T) {
	if got, err := Canonical(int64(9007199254740991)); err != nil || string(got) != "9007199254740991" {
		t.Errorf("the limit should pass: %s %v", got, err)
	}
	for _, v := range []any{int64(9007199254740992), int64(-9007199254740992), uint64(1 << 60), json.Number("99999999999999999999")} {
		if _, err := Canonical(v); !errors.Is(err, ErrIntRange) {
			t.Errorf("%#v: expected ErrIntRange, got %v", v, err)
		}
	}
}

func TestCanonicalRejectsInvalidUTF8(t *testing.T) {
	if _, err := Canonical("ok\xff"); !errors.Is(err, ErrInvalidUTF8) {
		t.Errorf("value: %v", err)
	}
	if _, err := Canonical(map[string]any{"k\xff": "v"}); !errors.Is(err, ErrInvalidUTF8) {
		t.Errorf("key: %v", err)
	}
}

func TestCanonicalStructAndTypedMap(t *testing.T) {
	type item struct {
		Name  string   `json:"name"`
		Items []string `json:"items"`
		N     int      `json:"n"`
	}
	got, err := Canonical(item{Name: "a", Items: []string{"y", "x"}, N: 3})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"items":["y","x"],"n":3,"name":"a"}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	type withFloat struct {
		P float64 `json:"p"`
	}
	if _, err := Canonical(withFloat{P: 1.25}); !errors.Is(err, ErrFloat) {
		t.Errorf("struct with float: %v", err)
	}
}
