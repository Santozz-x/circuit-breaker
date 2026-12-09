package verify

import (
	"context"
	"time"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/evidence"
)

// Reason codes the policy stores for the analyst (copied, like the audit ones,
// so verify does not depend on the engine it is checking).
const (
	reasonAnalystBlock       = "ANALYST_BLOCK"
	reasonAnalystInvalid     = "ANALYST_INVALID"
	reasonAnalystUnavailable = "ANALYST_UNAVAILABLE"
)

// registeredAnalystRequirement looks, among the registered policies, for the
// one with the decision hash and says whether it requires the analyst review.
func registeredAnalystRequirement(ctx context.Context, st Store, policyHash string) (required bool, err error) {
	recs, err := st.ListEvidenceByTypeSince(ctx, "policy_change", time.Time{})
	if err != nil {
		return false, err
	}
	for _, pc := range recs {
		if policyHash == "" || str(m(pc.Body["policy"])["hash"]) != policyHash {
			continue
		}
		v, _ := pc.Body["analyst_required"].(bool)
		return v, nil
	}
	return false, nil
}

// checkAnalyst checks the LLM review (T6.2, T6.3) of a decision:
//   - the requirement is the registered policy one, not what the record says;
//   - an APPROVE under that requirement carries an OK review without objection;
//   - the model was shown exactly the facts the record holds (hash recomputed);
//   - the stored model output passes the validator again and says what the
//     record says it said.
//
// It cannot prove what a model "meant"; it proves the decision is consistent
// with an output that cites only the evidence in the record.
func (r *run) checkAnalyst(ctx context.Context, st Store, rec *evidence.Record) {
	b := rec.Body
	verdict := str(b["verdict"])
	required, err := registeredAnalystRequirement(ctx, st, str(m(b["policy"])["hash"]))
	if err != nil {
		r.add("analyst_policy", Missing, "failed to list policies: %v", err)
		return
	}
	an := m(b["analyst"])
	reasons := map[string]bool{}
	if rs, ok := b["reasons"].([]any); ok {
		for _, x := range rs {
			reasons[str(m(x)["code"])] = true
		}
	}

	if an == nil {
		switch {
		case !required:
			r.add("analyst_policy", NA, "policy without an analyst review")
		case verdict == "APPROVE":
			r.add("analyst_policy", Fail, "the policy requires the analyst review and this APPROVE does not carry it")
		default:
			r.add("analyst_policy", NA, "BLOCK without an analyst review (another rule refused first)")
		}
		return
	}
	if !required {
		r.add("analyst_policy", Fail, "the decision carries an analyst review, but the registered policy does not require it")
		return
	}
	r.add("analyst_policy", OK, "the registered policy requires the analyst review and the decision carries it")

	status, recorded := str(an["status"]), str(an["verdict"])
	switch status {
	case analyst.StatusUnavailable:
		if verdict != "BLOCK" || !reasons[reasonAnalystUnavailable] {
			r.add("analyst_consistent", Fail, "analyst unavailable without a BLOCK for %s", reasonAnalystUnavailable)
			return
		}
	case analyst.StatusInvalid:
		if verdict != "BLOCK" || !reasons[reasonAnalystInvalid] {
			r.add("analyst_consistent", Fail, "invalid analyst output without a BLOCK for %s", reasonAnalystInvalid)
			return
		}
	case analyst.StatusOK:
		switch recorded {
		case analyst.VerdictBlock:
			if verdict != "BLOCK" || !reasons[reasonAnalystBlock] {
				r.add("analyst_consistent", Fail, "the analyst objected without a BLOCK for %s", reasonAnalystBlock)
				return
			}
		case analyst.VerdictNoObjection:
			if verdict != "APPROVE" {
				r.add("analyst_consistent", Fail, "no objection from the analyst, but the verdict is %s", verdict)
				return
			}
		default:
			r.add("analyst_consistent", Fail, "unknown analyst verdict %q", recorded)
			return
		}
	default:
		r.add("analyst_consistent", Fail, "unknown analyst status %q", status)
		return
	}
	r.add("analyst_consistent", OK, "analyst %s %s consistent with the verdict %s", status, recorded, verdict)

	facts := analyst.FactsFromBody(b)
	_, want := analyst.Prompt(facts)
	got := str(an["facts_sha256"])
	switch {
	case got == "" && status == analyst.StatusUnavailable:
		r.add("analyst_facts", NA, "the analyst was not reached, so there is no prompt to compare")
	case got != want:
		r.add("analyst_facts", Fail, "the model was shown facts with hash %.12s, the record holds facts with hash %.12s", got, want)
		return
	default:
		r.add("analyst_facts", OK, "the model was shown exactly the %d facts of the record (sha256 %.12s)", len(facts), want)
	}

	out := str(an["output"])
	if out == "" {
		if status == analyst.StatusOK {
			r.add("analyst_output", Fail, "an OK review without the stored model output")
		} else {
			r.add("analyst_output", NA, "no model output was stored")
		}
		return
	}
	rep, verr := analyst.ParseAndValidate(out, facts)
	switch {
	case status == analyst.StatusOK && verr != nil:
		r.add("analyst_output", Fail, "the stored output does not pass the validator: %v", verr)
	case status == analyst.StatusOK && rep.Verdict != recorded:
		r.add("analyst_output", Fail, "the record says %s, the stored output says %s", recorded, rep.Verdict)
	case status == analyst.StatusOK:
		r.add("analyst_output", OK, "the output passes the validator: %d finding(s), every number backed by a fact", len(rep.Findings))
	case status == analyst.StatusInvalid && verr == nil:
		r.add("analyst_output", Fail, "the review was recorded as invalid, but the stored output passes the validator")
	default:
		r.add("analyst_output", OK, "the stored output fails the validator, as recorded")
	}
}
