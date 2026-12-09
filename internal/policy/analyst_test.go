package policy

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/store"
)

const yamlAnalyst = yamlBase + "analyst:\n  required: true\n"

func outcome(verdict string) *analyst.Outcome {
	return &analyst.Outcome{Status: analyst.StatusOK, Verdict: verdict, Model: "fake-model",
		FactsSHA256: strings.Repeat("c", 64), Output: `{"verdict":"` + verdict + `"}`,
		Report: &analyst.Report{Verdict: verdict, Findings: []analyst.Finding{}, Summary: "ok"}}
}

func TestAnalystDoesNotChangeTheHashOfWhoDoesNotUseIt(t *testing.T) {
	if got := mustPolicy(t, yamlBase).Hash(); got != hashBaseBeforeAudit {
		t.Fatalf("hash of the policy without analyst changed: %s", got)
	}
	if got := mustPolicy(t, yamlBase+"analyst:\n  required: false\n").Hash(); got != hashBaseBeforeAudit {
		t.Errorf("analyst.required=false must hash like no block: %s", got)
	}
	if mustPolicy(t, yamlAnalyst).Hash() == hashBaseBeforeAudit {
		t.Error("requiring the analyst must change the hash")
	}
}

func TestAnalystParse(t *testing.T) {
	if p := mustPolicy(t, yamlAnalyst); !p.AnalystRequired() {
		t.Error("analyst should be required")
	}
	if mustPolicy(t, yamlBase).AnalystRequired() || (*Policy)(nil).AnalystRequired() {
		t.Error("no block, no requirement")
	}
	for name, y := range map[string]string{
		"not a bool":    yamlBase + "analyst:\n  required: maybe\n",
		"unknown field": yamlBase + "analyst:\n  required: true\n  model: x\n",
		"a number":      yamlBase + "analyst:\n  required: 1\n",
	} {
		if _, err := Parse([]byte(y)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnalystRules(t *testing.T) {
	req := mustPolicy(t, yamlAnalyst)
	cases := []struct {
		name string
		an   *analyst.Outcome
		want string // codes, "" = APPROVE
	}{
		{"no objection", outcome(analyst.VerdictNoObjection), ""},
		{"objection", outcome(analyst.VerdictBlock), CodeAnalystBlock},
		{"not run", nil, CodeAnalystUnavailable},
		{"unavailable", &analyst.Outcome{Status: analyst.StatusUnavailable, Err: errors.New("503")}, CodeAnalystUnavailable},
		{"invalid", &analyst.Outcome{Status: analyst.StatusInvalid, Err: errors.New("bad json")}, CodeAnalystInvalid},
		{"OK without a report", &analyst.Outcome{Status: analyst.StatusOK, Verdict: analyst.VerdictNoObjection}, CodeAnalystInvalid},
		{"verdict differs from the report", &analyst.Outcome{Status: analyst.StatusOK, Verdict: analyst.VerdictNoObjection,
			Report: &analyst.Report{Verdict: analyst.VerdictBlock}}, CodeAnalystInvalid},
		{"unknown status", &analyst.Outcome{Status: "MAYBE", Verdict: analyst.VerdictNoObjection,
			Report: &analyst.Report{Verdict: analyst.VerdictNoObjection}}, CodeAnalystInvalid},
		{"unknown verdict", &analyst.Outcome{Status: analyst.StatusOK, Verdict: "APPROVE",
			Report: &analyst.Report{Verdict: "APPROVE"}}, CodeAnalystInvalid},
		{"empty outcome", &analyst.Outcome{}, CodeAnalystInvalid},
	}
	for _, c := range cases {
		in := good()
		in.Analyst = c.an
		d := req.Evaluate(in)
		if c.want == "" {
			if d.Verdict != Approve || !d.AnalystEvaluated {
				t.Errorf("%s: %s [%s]", c.name, d.Verdict, codes(d))
			}
			continue
		}
		if d.Verdict != Block || codes(d) != c.want || !d.AnalystEvaluated || d.Authorized(t0) || d.ExpiresAt != nil {
			t.Errorf("%s: %s [%s]", c.name, d.Verdict, codes(d))
		}
	}
}

func TestAnalystIsIgnoredWhenNotRequired(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	for _, o := range []*analyst.Outcome{nil, outcome(analyst.VerdictBlock), {Status: analyst.StatusUnavailable}} {
		in := good()
		in.Analyst = o
		if d := p.Evaluate(in); d.Verdict != Approve || d.AnalystEvaluated {
			t.Errorf("%+v: %s [%s]", o, d.Verdict, codes(d))
		}
	}
	d0 := p.Evaluate(good())
	if _, has := d0.Body()["analyst"]; has {
		t.Error("no analyst block without the requirement")
	}
}

// The analyst only reviews a decision everything else approved.
func TestAnalystAddsNoNoiseOverAnotherRefusal(t *testing.T) {
	req := mustPolicy(t, yamlAnalyst)
	in := good()
	in.Intent.Amount = 60_000_000 // above the per-operation limit
	in.Analyst = outcome(analyst.VerdictBlock)
	d := req.Evaluate(in)
	if d.Verdict != Block || codes(d) != CodeLimitPerOperation || d.AnalystEvaluated {
		t.Errorf("%s [%s] evaluated=%v", d.Verdict, codes(d), d.AnalystEvaluated)
	}
	if _, has := d.Body()["analyst"]; has {
		t.Error("an unreached analyst leaves no block")
	}
}

func TestEvaluateBaseSkipsTheAnalystStep(t *testing.T) {
	req := mustPolicy(t, yamlAnalyst)
	if d := req.EvaluateBase(good()); d.Verdict != Approve || d.AnalystEvaluated {
		t.Errorf("base: %s [%s]", d.Verdict, codes(d))
	}
	if d := req.Evaluate(good()); d.Verdict != Block || codes(d) != CodeAnalystUnavailable {
		t.Errorf("full without an outcome must block: %s [%s]", d.Verdict, codes(d))
	}
}

// Property: the analyst only tightens. Over random inputs, the decision with
// the analyst required is never more permissive than the one without it, and it
// keeps every reason the base decision had.
func TestAnalystOnlyTightens(t *testing.T) {
	base, req := mustPolicy(t, yamlBase), mustPolicy(t, yamlAnalyst)
	rng := rand.New(rand.NewSource(7))
	outs := []*analyst.Outcome{nil, outcome(analyst.VerdictNoObjection), outcome(analyst.VerdictBlock),
		{Status: analyst.StatusInvalid}, {Status: analyst.StatusUnavailable}, {}}
	approved := 0
	for i := 0; i < 5000; i++ {
		in := good()
		in.Intent.Amount = uint64(rng.Intn(80_000_000))
		if rng.Intn(5) == 0 {
			in.QuoteErr = errors.New("x")
		}
		in.Analyst = outs[rng.Intn(len(outs))]
		b, r := base.Evaluate(in), req.Evaluate(in)
		if b.Verdict == Block && r.Verdict == Approve {
			t.Fatalf("the analyst loosened: %+v", in.Intent)
		}
		for _, br := range b.Reasons {
			found := false
			for _, rr := range r.Reasons {
				found = found || rr == br
			}
			if !found {
				t.Fatalf("the analyst dropped %s", br.Code)
			}
		}
		if r.Verdict == Approve {
			approved++
			if in.Analyst == nil || in.Analyst.Verdict != analyst.VerdictNoObjection {
				t.Fatalf("approved without a no-objection outcome: %+v", in.Analyst)
			}
		}
	}
	if approved == 0 {
		t.Error("the generator never approves; the property is weak")
	}
}

func TestAnalystEvidence(t *testing.T) {
	req := mustPolicy(t, yamlAnalyst)
	in := good()
	in.Analyst = outcome(analyst.VerdictNoObjection)
	d := req.Evaluate(in)
	rec, err := d.Record("dec-an-1", "")
	if err != nil {
		t.Fatal(err)
	}
	an, _ := rec.Body["analyst"].(map[string]any)
	if an["status"] != "OK" || an["verdict"] != "NO_OBJECTION" || an["model"] != "fake-model" ||
		an["prompt_version"] != analyst.PromptVersion || an["facts_sha256"] != strings.Repeat("c", 64) || an["output"] == nil {
		t.Errorf("analyst evidence: %v", an)
	}
	if err := rec.Verify(); err != nil {
		t.Fatal(err)
	}

	// Unavailable: records the error, no verdict.
	in.Analyst = &analyst.Outcome{Status: analyst.StatusUnavailable, Model: "fake-model", Err: errors.New("503")}
	d = req.Evaluate(in)
	an, _ = d.Body()["analyst"].(map[string]any)
	if an["status"] != "UNAVAILABLE" || an["error"] == nil || an["verdict"] != nil {
		t.Errorf("unavailable evidence: %v", an)
	}
	// Not run at all: still a block with a status, never a silent gap.
	in.Analyst = nil
	d = req.Evaluate(in)
	an, _ = d.Body()["analyst"].(map[string]any)
	if an["status"] != "UNAVAILABLE" {
		t.Errorf("not run: %v", an)
	}
}

func TestRegisteredPolicyCarriesTheAnalystRequirement(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := Register(ctx, st, mustPolicy(t, yamlAnalyst), "pol-a", t0); err != nil {
		t.Fatal(err)
	}
	last, _ := st.LastEvidenceOfType(ctx, TypePolicyChange)
	if last.Body["analyst_required"] != true {
		t.Fatalf("policy_change should carry the requirement: %v", last.Body)
	}
	if _, err := Register(ctx, st, mustPolicy(t, yamlBase), "pol-b", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	last, _ = st.LastEvidenceOfType(ctx, TypePolicyChange)
	if _, ok := last.Body["analyst_required"]; ok {
		t.Error("a policy without analyst does not store the requirement")
	}
}
