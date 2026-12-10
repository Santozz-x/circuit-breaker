package verify_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"circuitbreaker/internal/verify"
)

// Fixtures: /simple 59.97 and onchain 60.488109884458140768923227499 (REPLAY of
// 2026-12-08) diverge by 86.37 bps. With tolerance 150 the decision approves;
// with 50 it blocks.

var auditChecks = []string{"audit_policy", "audit_consistent", "audit_raw", "audit_matches_raw", "audit_recomputed"}

func TestOKAuditVerifiesEndToEnd(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	if w.decision.Body["verdict"] != "APPROVE" {
		t.Fatalf("expected APPROVE: %v", w.decision.Body["reasons"])
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	for _, name := range auditChecks {
		if s := status(r, name); s != verify.OK {
			t.Errorf("%s: %s%s", name, s, dump(r))
		}
	}
	t.Log(dump(r))
}

func TestDivergentBlockedAuditVerifies(t *testing.T) {
	w := newWorld(t, opts{auditBps: 50})
	if w.decision.Body["verdict"] != "BLOCK" {
		t.Fatalf("expected BLOCK: %v", w.decision.Body)
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	for _, name := range auditChecks {
		if s := status(r, name); s != verify.OK {
			t.Errorf("%s: %s%s", name, s, dump(r))
		}
	}
}

func TestUnavailableBlockedAuditVerifies(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, auditErr: true})
	if w.decision.Body["verdict"] != "BLOCK" {
		t.Fatalf("expected BLOCK: %v", w.decision.Body)
	}
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if status(r, "audit_consistent") != verify.OK || status(r, "audit_raw") != "absent" {
		t.Errorf("unavailable has no second call to check:%s", dump(r))
	}
}

func TestWithoutAuditInThePolicyTheCheckDoesNotApply(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if s := status(r, "audit_policy"); s != verify.NA {
		t.Errorf("audit_policy: %s", s)
	}
}

func TestAuditBlockWithoutPriceNeverGotThere(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, block: true})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if s := status(r, "audit_policy"); s != verify.NA {
		t.Errorf("audit_policy: %s", s)
	}
}

func TestAttackerDeletesTheAuditOfAnApprove(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { delete(b, "audit") })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_policy")
}

func TestAttackerLoosensTheTolerance(t *testing.T) {
	// The divergent decision is redone as if the tolerance were 200 and the status OK.
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		a := b["audit"].(map[string]any)
		a["tolerance_bps"] = int64(200)
		a["status"] = "OK"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_policy")
}

func TestAttackerTurnedADivergentDecisionIntoAnApprove(t *testing.T) {
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "APPROVE"
		b["reasons"] = []any{}
		b["expires_at"] = "2026-12-08T12:02:00.000Z"
		b["audit"].(map[string]any)["status"] = "OK"
	})
	// The OK status does not match the recomputed divergence (86.37 > 50).
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_recomputed")
}

func TestAttackerKeepsDivergentStatusButApproves(t *testing.T) {
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "APPROVE"
		b["reasons"] = []any{}
		b["expires_at"] = "2026-12-08T12:02:00.000Z"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

func TestAttackerSwapsStatusToApproveWhatDiverged(t *testing.T) {
	// Approved under the right tolerance (150), but the record says DIVERGENT: inconsistent.
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["audit"].(map[string]any)["status"] = "DIVERGENT" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

func TestAttackerChangesTheRecordedDivergence(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["audit"].(map[string]any)["divergence_bps"] = "0.10" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_recomputed")
}

func TestAttackerChangesTheRecordedSecondPrice(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		a := b["audit"].(map[string]any)
		a["second_price_usd"] = "59.98"
		a["divergence_bps"] = "1.66"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_matches_raw")
}

func TestAttackerSwapsTheSecondSourceRawBodyWithRedoneHash(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	fake := []byte(strings.Replace(string(w.call2.Body), "60.488109884458140768923227499", "59.98", 1))
	sum := sha256.Sum256(fake)
	if _, err := w.attacker().Exec(`UPDATE api_calls SET body = ?, body_sha256 = ? WHERE id = ?`, fake, hex.EncodeToString(sum[:]), w.call2.ID); err != nil {
		t.Fatal(err)
	}
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.Failed, "audit_matches_raw")
	if status(r, "audit_raw") != verify.OK {
		t.Error("with the hash redone the raw body closes; it is the recorded price that does not match")
	}
}

func TestSecondSourceRawBodyTamperedWithoutRedoingTheHash(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	if _, err := w.attacker().Exec(`UPDATE api_calls SET body = replace(body, '60.4881', '59.9999') WHERE id = ?`, w.call2.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_raw")
}

func TestDeletedSecondSourceCallFails(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	if _, err := w.attacker().Exec(`DELETE FROM api_calls WHERE id = ?`, w.call2.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_raw")
}

func TestAuditInADecisionOfAPolicyThatDoesNotRequireIt(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["audit"] = map[string]any{"status": "OK", "tolerance_bps": int64(500), "divergence_bps": "1.00"}
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_policy")
}

func TestUnavailableAuditButApproved(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, auditErr: true})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "APPROVE"
		b["reasons"] = []any{}
		b["expires_at"] = "2026-12-08T12:02:00.000Z"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

func TestUnknownAuditState(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["audit"].(map[string]any)["status"] = "MAYBE" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

// 59.97 x 1.01 = 60.5697: divergence of exactly 100 bps against a tolerance of
// 100. A value equal to the limit passes, and verify has to agree.
func TestDivergenceExactlyAtTheTolerance(t *testing.T) {
	w := newWorld(t, opts{auditBps: 100, secondUSD: "60.5697"})
	if w.decision.Body["verdict"] != "APPROVE" {
		t.Fatalf("at the exact limit the policy approves: %v", w.decision.Body["reasons"])
	}
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.VerifiedOffline)
	if s := status(r, "audit_recomputed"); s != verify.OK {
		t.Errorf("audit_recomputed: %s%s", s, dump(r))
	}
}

func TestAttackerSwapsTheDivergenceReason(t *testing.T) {
	// BLOCK with status DIVERGENT, but without the PRICE_DIVERGENCE reason.
	w := newWorld(t, opts{auditBps: 50})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		for _, x := range b["reasons"].([]any) {
			x.(map[string]any)["code"] = "AMOUNT_INVALID"
		}
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "audit_consistent")
}

// The tolerance comes from the policy OF THE DECISION, not the first one registered.
func TestToleranceComesFromTheDecisionPolicy(t *testing.T) {
	w := newWorld(t, opts{auditBps: 150, priorPol: true})
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.VerifiedOffline)
	if s := status(r, "audit_policy"); s != verify.OK {
		t.Errorf("audit_policy: %s%s", s, dump(r))
	}
}
