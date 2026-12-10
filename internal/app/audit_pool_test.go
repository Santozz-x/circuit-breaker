package app

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"circuitbreaker/internal/verify"
)

const auditPoolYAML = `audit:
  max_divergence_bps: 150
  pools:
    SOL: ` + solPool + `
`

func auditPoolFixture(t *testing.T, poolPrice string) *fixture {
	t.Helper()
	f, fm := breakerFixture(t)
	fm.poolPrice = poolPrice
	body, err := os.ReadFile(f.cfg.PolicyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.cfg.PolicyPath, append(body, auditPoolYAML...), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAuditUsesThePinnedPoolAndVerifyChecksIt(t *testing.T) {
	a, out := decideWith(t, auditPoolFixture(t, "60.1"))
	if out["verdict"] != "APPROVE" {
		t.Fatal(out)
	}
	rec, err := a.Store.GetEvidence(context.Background(), decID)
	if err != nil {
		t.Fatal(err)
	}
	au := rec.Body["audit"].(map[string]any)
	if au["second_source"] != "coingecko_onchain_pool_price" || au["second_pool"] != solPool || au["second_price_usd"] != "60.1" {
		t.Errorf("%v", au)
	}
	r := report(a)
	for _, n := range []string{"audit_policy", "audit_raw", "audit_matches_raw", "audit_recomputed"} {
		if checkOf(r, n) != verify.OK {
			t.Errorf("%s: %+v", n, r.Checks)
		}
	}
	// The record cannot swap the source or the pool.
	for name, mut := range map[string]func(map[string]any){
		"aggregated source": func(au map[string]any) { au["second_source"] = "coingecko_onchain_token_price" },
		"another pool":      func(au map[string]any) { au["second_pool"] = "11111111111111111111111111111112" },
		"another price":     func(au map[string]any) { au["second_price_usd"] = "60" },
	} {
		forged := rewritten{a.Store, t, func(b map[string]any) { mut(b["audit"].(map[string]any)) }}
		r := verify.Verify(context.Background(), forged, decID, verify.Options{})
		if checkOf(r, "audit_matches_raw") != verify.Fail {
			t.Errorf("%s: %+v", name, r.Checks)
		}
	}
}

func TestAuditPoolDivergenceBlocks(t *testing.T) {
	a, out := decideWith(t, auditPoolFixture(t, "62")) // 333 bps away from 60
	if out["verdict"] != "BLOCK" || !strings.Contains(fmt.Sprint(out["reasons"]), "PRICE_DIVERGENCE") {
		t.Fatal(out)
	}
	if r := report(a); r.Verdict() == verify.Failed {
		t.Errorf("%+v", r.Checks)
	}
}

func TestAuditPoolWithoutAPriceBlocks(t *testing.T) {
	a, out := decideWith(t, auditPoolFixture(t, "")) // INJECTED FAILURE
	if out["verdict"] != "BLOCK" || !strings.Contains(fmt.Sprint(out["reasons"]), "AUDIT_UNAVAILABLE") {
		t.Fatal(out)
	}
	if r := report(a); r.Verdict() == verify.Failed {
		t.Errorf("%+v", r.Checks)
	}
}
