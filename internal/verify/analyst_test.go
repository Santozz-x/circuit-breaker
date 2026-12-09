package verify_test

import (
	"errors"
	"strings"
	"testing"

	"circuitbreaker/internal/verify"
)

var analystChecks = []string{"analyst_policy", "analyst_consistent", "analyst_facts", "analyst_output"}

func allOK(t *testing.T, r verify.Report) {
	t.Helper()
	for _, name := range analystChecks {
		if s := status(r, name); s != verify.OK {
			t.Errorf("%s: %s%s", name, s, dump(r))
		}
	}
}

func TestAnalystNoObjectionVerifiesEndToEnd(t *testing.T) {
	w := newWorld(t, opts{analyst: true})
	if w.decision.Body["verdict"] != "APPROVE" {
		t.Fatalf("expected APPROVE: %v", w.decision.Body["reasons"])
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	allOK(t, r)
	t.Log(dump(r))
}

func TestAnalystObjectionBlockedVerifies(t *testing.T) {
	out := `{"verdict":"BLOCK","findings":[{"evidence_id":"cg_test_0001","field":"price_usd","value":"59.97","note":"odd"}],"summary":"objection on 59.97"}`
	w := newWorld(t, opts{analyst: true, analystOut: out})
	if w.decision.Body["verdict"] != "BLOCK" {
		t.Fatalf("expected BLOCK: %v", w.decision.Body)
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	allOK(t, r)
}

func TestAnalystInvalidAndUnavailableBlockedVerify(t *testing.T) {
	for name, o := range map[string]opts{
		"invalid":     {analyst: true, analystOut: `{"verdict":"APPROVE","findings":[],"summary":""}`},
		"tampered":    {analyst: true, analystOut: strings.Replace(analystOKOutput, `"value":"59.97"`, `"value":"10.00"`, 1)},
		"unavailable": {analyst: true, analystErr: errors.New("503")},
	} {
		w := newWorld(t, o)
		if w.decision.Body["verdict"] != "BLOCK" {
			t.Fatalf("%s: expected BLOCK: %v", name, w.decision.Body)
		}
		r := w.verify(w.decision.ID, w.online())
		expect(t, r, verify.Verified)
		if s := status(r, "analyst_consistent"); s != verify.OK {
			t.Errorf("%s: analyst_consistent %s%s", name, s, dump(r))
		}
	}
}

func TestWithoutAnalystInThePolicyTheChecksDoNotApply(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if s := status(r, "analyst_policy"); s != verify.NA {
		t.Errorf("analyst_policy: %s", s)
	}
	if status(r, "analyst_output") != "absent" {
		t.Error("no further analyst checks without the requirement")
	}
}

func TestAnalystBlockWithoutPriceNeverGotThere(t *testing.T) {
	w := newWorld(t, opts{analyst: true, block: true})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if s := status(r, "analyst_policy"); s != verify.NA {
		t.Errorf("analyst_policy: %s", s)
	}
}

func TestAttackerDeletesTheAnalystOfAnApprove(t *testing.T) {
	w := newWorld(t, opts{analyst: true})
	w.rewrite(w.decision.ID, func(b map[string]any) { delete(b, "analyst") })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_policy")
}

func TestAnalystOnADecisionOfAPolicyThatDoesNotRequireIt(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["analyst"] = map[string]any{"status": "OK", "verdict": "NO_OBJECTION", "output": analystOKOutput}
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_policy")
}

func approveOver(b map[string]any) {
	b["verdict"] = "APPROVE"
	b["reasons"] = []any{}
	b["expires_at"] = "2026-12-08T12:02:00.000Z"
}

func TestAttackerApprovesWhatTheAnalystObjectedTo(t *testing.T) {
	out := `{"verdict":"BLOCK","findings":[],"summary":"no"}`
	w := newWorld(t, opts{analyst: true, analystOut: out})
	w.rewrite(w.decision.ID, approveOver)
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_consistent")
}

func TestAttackerApprovesAnUnavailableOrInvalidReview(t *testing.T) {
	for name, o := range map[string]opts{
		"unavailable": {analyst: true, analystErr: errors.New("503")},
		"invalid":     {analyst: true, analystOut: "not json"},
	} {
		w := newWorld(t, o)
		w.rewrite(w.decision.ID, approveOver)
		r := w.verify(w.decision.ID, w.offline())
		if s := status(r, "analyst_consistent"); s != verify.Fail {
			t.Errorf("%s: analyst_consistent %s%s", name, s, dump(r))
		}
	}
}

// The analyst only runs over a decision every other rule approved, so "no
// objection" next to a refusal for another reason cannot be genuine.
func TestNoObjectionNextToAnotherRefusalIsInconsistent(t *testing.T) {
	w := newWorld(t, opts{analyst: true})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "BLOCK"
		b["reasons"] = []any{map[string]any{"code": "LIMIT_DAILY_EXCEEDED", "detail": "x"}}
		delete(b, "expires_at")
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_consistent")
}

func TestAttackerFlipsTheRecordedVerdictButNotTheOutput(t *testing.T) {
	out := `{"verdict":"BLOCK","findings":[],"summary":"no"}`
	w := newWorld(t, opts{analyst: true, analystOut: out})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		approveOver(b)
		b["analyst"].(map[string]any)["verdict"] = "NO_OBJECTION"
	})
	// The decision and the recorded verdict agree now; the stored output does not.
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_output")
}

func TestAttackerChangesTheStoredOutputToCiteAFabricatedNumber(t *testing.T) {
	w := newWorld(t, opts{analyst: true})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["analyst"].(map[string]any)["output"] = strings.Replace(analystOKOutput, `"value":"59.97"`, `"value":"1.00"`, 1)
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_output")
}

func TestAttackerMarksAnInvalidReviewAsValidOutputOrViceVersa(t *testing.T) {
	// OK review, output removed.
	w := newWorld(t, opts{analyst: true})
	w.rewrite(w.decision.ID, func(b map[string]any) { delete(b["analyst"].(map[string]any), "output") })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_output")

	// Recorded as INVALID, but the stored output is perfectly valid.
	w = newWorld(t, opts{analyst: true, analystOut: "not json"})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["analyst"].(map[string]any)["output"] = analystOKOutput })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_output")
}

func TestAttackerChangesTheFactsTheModelWasShown(t *testing.T) {
	w := newWorld(t, opts{analyst: true})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["analyst"].(map[string]any)["facts_sha256"] = strings.Repeat("0", 64) })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_facts")

	// Or changes a fact of the decision after the review: the hash no longer matches.
	w = newWorld(t, opts{analyst: true})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["intent"].(map[string]any)["destination"] = "11111111111111111111111111111111"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_facts")
}

func TestAnalystUnknownStatusOrVerdict(t *testing.T) {
	for name, mut := range map[string]func(a map[string]any){
		"status":  func(a map[string]any) { a["status"] = "MAYBE" },
		"verdict": func(a map[string]any) { a["verdict"] = "APPROVE" },
	} {
		w := newWorld(t, opts{analyst: true})
		w.rewrite(w.decision.ID, func(b map[string]any) { mut(b["analyst"].(map[string]any)) })
		expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_consistent")
		_ = name
	}
}

// The requirement comes from the registered policy, not from the record.
func TestAnalystRequirementComesFromTheRegisteredPolicy(t *testing.T) {
	w := newWorld(t, opts{analyst: true})
	// Forge the registered policy so it no longer requires the analyst.
	w.rewrite(w.polID, func(b map[string]any) { delete(b, "analyst_required") })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "analyst_policy")
}
