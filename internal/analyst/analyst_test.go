package analyst

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeModel struct {
	out   string
	err   error
	panic bool
	wait  time.Duration
	gotU  string
	gotS  string
}

func (f *fakeModel) Name() string { return "fake-model" }
func (f *fakeModel) Complete(ctx context.Context, system, user string) (string, error) {
	f.gotS, f.gotU = system, user
	if f.panic {
		panic("boom")
	}
	if f.wait > 0 {
		select {
		case <-time.After(f.wait):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return f.out, f.err
}

var facts = []Fact{
	{"intent", "asset", "SOL"},
	{"intent", "amount_base_units", "500000000"},
	{"cg_0001", "price_usd", "59.97"},
	{"valuation", "value_usd", "29.985000"},
	{"audit", "divergence_bps", "86.37"},
}

const okReport = `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"59.97","note":"price is consistent"}],"summary":"nothing found"}`

func review(m *fakeModel) *Outcome { return (&Analyst{Model: m}).Review(context.Background(), facts) }

func TestHappyPath(t *testing.T) {
	m := &fakeModel{out: okReport}
	o := review(m)
	if o.Status != StatusOK || o.Verdict != VerdictNoObjection || o.Model != "fake-model" || o.Report == nil || o.Err != nil {
		t.Fatalf("%+v", o)
	}
	if !strings.HasPrefix(m.gotU, "FACTS:\n[") || m.gotS != SystemPrompt {
		t.Errorf("prompt: %q", m.gotU)
	}
	if _, sum := Prompt(facts); o.FactsSHA256 != sum || len(sum) != 64 {
		t.Errorf("facts hash %q", o.FactsSHA256)
	}
}

func TestBlockWithEvidenceIsAccepted(t *testing.T) {
	out := `{"verdict":"BLOCK","findings":[{"evidence_id":"audit","field":"divergence_bps","value":"86.37","note":"high divergence 86.37"}],"summary":"divergence 86.37 is high"}`
	o := review(&fakeModel{out: out})
	if o.Status != StatusOK || o.Verdict != VerdictBlock {
		t.Fatalf("%+v", o)
	}
}

// T6.3: tampered or unbacked output is rejected.
func TestValidatorRejects(t *testing.T) {
	cases := map[string]string{
		"value differs from the evidence":  `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"60.00","note":""}],"summary":""}`,
		"unknown evidence id":              `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_9999","field":"price_usd","value":"59.97","note":""}],"summary":""}`,
		"empty evidence id":                `{"verdict":"BLOCK","findings":[{"evidence_id":"","field":"price_usd","value":"59.97","note":""}],"summary":""}`,
		"unknown field of a known id":      `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_0001","field":"volume","value":"59.97","note":""}],"summary":""}`,
		"number in the summary no finding": `{"verdict":"BLOCK","findings":[],"summary":"the price fell 12.5 percent"}`,
		"number in a note not cited":       `{"verdict":"BLOCK","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"59.97","note":"expected 61.2"}],"summary":""}`,
		"verdict APPROVE":                  `{"verdict":"APPROVE","findings":[],"summary":""}`,
		"verdict lowercase":                `{"verdict":"block","findings":[],"summary":""}`,
		"missing verdict":                  `{"findings":[],"summary":""}`,
		"unknown top-level field":          `{"verdict":"NO_OBJECTION","findings":[],"summary":"","approve":true}`,
		"unknown finding field":            `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"59.97","note":"","x":1}],"summary":""}`,
		"repeated key":                     `{"verdict":"BLOCK","verdict":"NO_OBJECTION","findings":[],"summary":""}`,
		"repeated key in a finding":        `{"verdict":"BLOCK","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"1","value":"59.97","note":""}],"summary":""}`,
		"trailing data":                    okReport + `{}`,
		"code fence":                       "```json\n" + okReport + "\n```",
		"prose before":                     "Sure! " + okReport,
		"array":                            `[]`,
		"empty":                            ``,
		"not json":                         `{"verdict":`,
		"verdict is a number":              `{"verdict":1,"findings":[],"summary":""}`,
		"findings is a string":             `{"verdict":"BLOCK","findings":"x","summary":""}`,
		"too many findings":                `{"verdict":"BLOCK","findings":[` + strings.TrimSuffix(strings.Repeat(`{"evidence_id":"cg_0001","field":"price_usd","value":"59.97","note":""},`, 11), ",") + `],"summary":""}`,
		"long summary":                     `{"verdict":"BLOCK","findings":[],"summary":"` + strings.Repeat("a", 501) + `"}`,
		"long note":                        `{"verdict":"BLOCK","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"59.97","note":"` + strings.Repeat("a", 201) + `"}],"summary":""}`,
	}
	for name, out := range cases {
		o := review(&fakeModel{out: out})
		if o.Status != StatusInvalid || o.Verdict != "" || o.Report != nil || !errors.Is(o.Err, ErrOutput) {
			t.Errorf("%s: %+v", name, o)
		}
	}
}

func TestValidatorAccepts(t *testing.T) {
	cases := map[string]string{
		"no findings, no numbers":           `{"verdict":"NO_OBJECTION","findings":[],"summary":"all good"}`,
		"null findings":                     `{"verdict":"NO_OBJECTION","findings":null,"summary":""}`,
		"surrounding whitespace":            "\n  " + okReport + "\n",
		"a cited number in the summary":     `{"verdict":"BLOCK","findings":[{"evidence_id":"audit","field":"divergence_bps","value":"86.37","note":""}],"summary":"divergence 86.37 bps, above what we like."}`,
		"an id in the text is not a number": `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_0001","field":"price_usd","value":"59.97","note":"see cg_0001"}],"summary":"call cg_0001 checked"}`,
	}
	for name, out := range cases {
		if o := review(&fakeModel{out: out}); o.Status != StatusOK {
			t.Errorf("%s: %+v", name, o)
		}
	}
}

// INJECTED FAILURE: the provider fails in every way. Never OK.
func TestModelFailuresAreNotOK(t *testing.T) {
	secret := "https://api.provider.example/v1?key=SECRET-KEY-123" // secrets-scan:allow
	cases := map[string]*fakeModel{
		"error":     {err: errors.New("503 from " + secret)},
		"timeout":   {wait: time.Second},
		"panic":     {panic: true},
		"oversized": {out: strings.Repeat("x", MaxOutputBytes+1)},
		"bad utf-8": {out: "{\"verdict\":\"BLOCK\",\"findings\":[],\"summary\":\"\xff\"}"},
	}
	for name, m := range cases {
		o := (&Analyst{Model: m, Timeout: 50 * time.Millisecond}).Review(context.Background(), facts)
		if o.Status == StatusOK || o.Verdict != "" || o.Err == nil {
			t.Errorf("%s: %+v", name, o)
		}
	}
	if o := (&Analyst{}).Review(context.Background(), facts); o.Status != StatusUnavailable {
		t.Errorf("no model: %+v", o)
	}
	var nilA *Analyst
	if o := nilA.Review(context.Background(), facts); o.Status != StatusUnavailable {
		t.Errorf("nil analyst: %+v", o)
	}
	if o := review(&fakeModel{panic: true}); o.Status != StatusUnavailable || o.FactsSHA256 == "" {
		t.Errorf("panic keeps the facts hash: %+v", o)
	}
}

func TestStoredOutputIsAlwaysValidUTF8AndBounded(t *testing.T) {
	// A multi-byte rune cut by the size limit must not leave invalid UTF-8.
	out := strings.Repeat("é", MaxOutputBytes)
	o := review(&fakeModel{out: out})
	if o.Status != StatusInvalid || len(o.Output) > MaxOutputBytes || strings.ToValidUTF8(o.Output, "") != o.Output {
		t.Errorf("%d bytes, status %s", len(o.Output), o.Status)
	}
	o = review(&fakeModel{out: "\xff\xfe"})
	if strings.ToValidUTF8(o.Output, "") != o.Output {
		t.Error("invalid UTF-8 kept in Output")
	}
}

func TestErrorTextIsBoundedAndErrorsHideNothingNew(t *testing.T) {
	o := review(&fakeModel{err: errors.New(strings.Repeat("e", 5000))})
	if len([]rune(o.Err.Error())) > 300 {
		t.Errorf("error too long: %d", len(o.Err.Error()))
	}
}

func TestPromptIsCanonical(t *testing.T) {
	a, sa := Prompt(facts)
	rev := append([]Fact(nil), facts...)
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	b, sb := Prompt(rev)
	if a != b || sa != sb {
		t.Error("the prompt depends on the order of the facts")
	}
	changed := append([]Fact(nil), facts...)
	changed[2].Value = "60.00"
	if _, sc := Prompt(changed); sc == sa {
		t.Error("changing a fact must change the hash")
	}
}
