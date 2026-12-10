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

// The expected hash was computed outside Go (Python hashlib) over the
// canonical form written by hand below.
const (
	refCanonNoHash = `{"body":{"amount_lamports":1000,"approved":true,"asset":"SOL","note":"` + "€" + `"},"created_at":"2026-12-08T12:00:00.000Z","id":"dec_test_0001","prev_hash":"","schema_version":1,"type":"decision"}`
	refHash        = "246bf3519238d78ce65b8b31df18370ea5b4d81c918ac069af9d4f5c93b26004"
)

func TestReferenceRecord(t *testing.T) {
	r := refRecord(t)
	if r.Hash != refHash {
		t.Fatalf("hash %s, expected %s", r.Hash, refHash)
	}
	got, err := r.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	// "hash" sorts between "created_at" e "id".
	want := strings.Replace(refCanonNoHash, `"id":`, `"hash":"`+refHash+`","id":`, 1)
	if string(got) != want {
		t.Fatalf("canonical form\n got %s\nwant %s", got, want)
	}
}

func TestRoundTrip(t *testing.T) {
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
		t.Fatalf("fields differ: %+v", back)
	}
	if string(back.Body["asset"].(string)) != "SOL" || back.Body["approved"] != true {
		t.Fatalf("body differs: %+v", back.Body)
	}
}

// Acceptance criterion of T2.2: any altered byte must be detected, either as a
// parse error (not canonical, schema) or as a hash that does not match.
func TestAnyAlteredByteIsDetected(t *testing.T) {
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
			t.Fatalf("byte %d (%q -> %q) went undetected:\n%s", i, data[i], mut[i], mut)
		}
		hashErr++
	}
	t.Logf("%d bytes tested: %d detected in parse, %d in hash", len(data), parseErr, hashErr)
	if parseErr+hashErr != len(data) {
		t.Fatal("inconsistent count")
	}
}

func TestHashChangesWithAnyField(t *testing.T) {
	base := refRecord(t).Hash
	cases := map[string]func() (*Record, error){
		"id":   func() (*Record, error) { return New("dec_test_0002", "decision", refTime, "", refBody()) },
		"type": func() (*Record, error) { return New("dec_test_0001", "other", refTime, "", refBody()) },
		"time": func() (*Record, error) {
			return New("dec_test_0001", "decision", refTime.Add(time.Millisecond), "", refBody())
		},
		"prev": func() (*Record, error) {
			return New("dec_test_0001", "decision", refTime, strings.Repeat("a", 64), refBody())
		},
		"body": func() (*Record, error) {
			b := refBody()
			b["asset"] = "USDC"
			return New("dec_test_0001", "decision", refTime, "", b)
		},
		"integer": func() (*Record, error) {
			b := refBody()
			b["amount_lamports"] = int64(1001)
			return New("dec_test_0001", "decision", refTime, "", b)
		},
	}
	for name, f := range cases {
		r, err := f()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.Hash == base {
			t.Errorf("%s: hash did not change", name)
		}
	}
}

func refBody() map[string]any {
	return map[string]any{"asset": "SOL", "amount_lamports": int64(1000), "approved": true, "note": "€"}
}

func TestBodyWithFloatIsRejected(t *testing.T) {
	_, err := New("x", "decision", refTime, "", map[string]any{"price": 59.5})
	if !errors.Is(err, ErrFloat) {
		t.Fatalf("expected ErrFloat, got %v", err)
	}
}

func TestInvalidInputs(t *testing.T) {
	if _, err := New("", "decision", refTime, "", nil); !errors.Is(err, ErrSchema) {
		t.Errorf("empty id: %v", err)
	}
	if _, err := New("x", "", refTime, "", nil); !errors.Is(err, ErrSchema) {
		t.Errorf("empty type: %v", err)
	}
	if _, err := New("x", "t", refTime, "XYZ", nil); !errors.Is(err, ErrSchema) {
		t.Errorf("invalid prev_hash: %v", err)
	}
}

func TestParseRejectsExtraFieldAndUnknownVersion(t *testing.T) {
	data, _ := refRecord(t).MarshalCanonical()
	extra := strings.Replace(string(data), `{"body"`, `{"extra":1,"body"`, 1)
	if _, err := Parse([]byte(extra)); err == nil {
		t.Error("extra field should fail")
	}
	v2 := strings.Replace(string(data), `"schema_version":1`, `"schema_version":2`, 1)
	if _, err := Parse([]byte(v2)); !errors.Is(err, ErrSchema) {
		t.Errorf("version 2: %v", err)
	}
	if _, err := Parse(append(append([]byte(nil), data...), '\n')); err == nil {
		t.Error("extra trailing byte should fail")
	}
	if _, err := Parse(append(append([]byte(nil), data...), []byte(`{}`)...)); err == nil {
		t.Error("second document should fail")
	}
}

func TestParseNonCanonicalForm(t *testing.T) {
	data, _ := refRecord(t).MarshalCanonical()
	space := strings.Replace(string(data), `{"body"`, `{ "body"`, 1)
	if _, err := Parse([]byte(space)); !errors.Is(err, ErrNotCanonical) {
		t.Errorf("extra space: %v", err)
	}
}
