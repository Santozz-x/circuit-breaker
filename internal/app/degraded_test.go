package app

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"circuitbreaker/internal/verify"
)

const degradedYAML = `  degraded:
    max_usd: "5"
    coin_ids:
      SOL: solana
`

const (
	small = "10000000"  // 0.01 SOL = 0.60 USD
	big6  = "100000000" // 0.1 SOL = 6 USD, above the degraded ceiling
)

// degradedFixture: breaker with degraded mode, pool candles 40 minutes late.
func degradedFixture(t *testing.T) (*fixture, *fakeMarket) {
	t.Helper()
	f, fm := breakerFixture(t)
	body, err := os.ReadFile(f.cfg.PolicyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.cfg.PolicyPath, append(body, degradedYAML...), 0o600); err != nil {
		t.Fatal(err)
	}
	fm.candleLag = 2400
	return f, fm
}

func decideAmount(t *testing.T, f *fixture, amount string) (*App, map[string]any) {
	t.Helper()
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Store.Close() })
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(srv.Close)
	code, out := post(t, srv.URL, f.token, solBody("req-00000001", amount))
	if code != 200 {
		t.Fatal(code, out)
	}
	return a, out
}

func TestDegradedApprovesASmallOperationAndVerifies(t *testing.T) {
	f, _ := degradedFixture(t)
	a, out := decideAmount(t, f, small)
	if out["verdict"] != "APPROVE" {
		t.Fatal(out)
	}
	rec, err := a.Store.GetEvidence(context.Background(), decID)
	if err != nil {
		t.Fatal(err)
	}
	br := rec.Body["breaker"].(map[string]any)
	if br["mode"] != "degraded" || br["series_coin_id"] != "solana" || br["degraded_reason"] == "" || br["volume_1h_usd"] != nil {
		t.Errorf("%v", br)
	}
	r := report(a)
	for _, n := range []string{"breaker_policy", "breaker_raw", "breaker_degraded", "breaker_recomputed"} {
		if checkOf(r, n) != verify.OK {
			t.Errorf("%s: %+v", n, r.Checks)
		}
	}
}

func TestDegradedBlocks(t *testing.T) {
	for name, c := range map[string]struct {
		amount, want string
		mut          func(*fakeMarket)
	}{
		"above the ceiling": {big6, "[BREAKER_DEGRADED_LIMIT]", func(*fakeMarket) {}},
		"series down":       {small, "[BREAKER_UNAVAILABLE]", func(m *fakeMarket) { m.series = "" }},
		"crash in series":   {small, "[BREAKER_OPEN]", func(m *fakeMarket) { m.series = "55" }},
		"pool down":         {small, "[BREAKER_UNAVAILABLE]", func(m *fakeMarket) { m.poolDown = true }},
	} {
		f, fm := degradedFixture(t)
		c.mut(fm)
		a, out := decideAmount(t, f, c.amount)
		if out["verdict"] != "BLOCK" || fmt.Sprint(out["reasons"]) != c.want {
			t.Errorf("%s: %v", name, out)
		}
		if r := report(a); r.Verdict() == verify.Failed {
			t.Errorf("%s: %+v", name, r.Checks)
		}
	}
}

func TestVerifyCatchesAForgedDegradedDecision(t *testing.T) {
	br := func(b map[string]any) map[string]any { return b["breaker"].(map[string]any) }
	approve := func(b map[string]any) { b["verdict"], b["reasons"] = "APPROVE", []any{} }
	forged := func(a *App, mut func(map[string]any)) verify.Report {
		return verify.Verify(context.Background(), rewritten{a.Store, t, mut}, decID, verify.Options{})
	}

	f, _ := degradedFixture(t)
	a, _ := decideAmount(t, f, small)
	for name, mut := range map[string]func(map[string]any){
		"another price move": func(b map[string]any) { br(b)["change_1h_pct"] = "0.0001" },
		"another coin":       func(b map[string]any) { br(b)["series_coin_id"] = "bitcoin" },
		"another call":       func(b map[string]any) { br(b)["series_call_id"] = br(b)["pool_call_id"] },
		"series removed":     func(b map[string]any) { delete(br(b), "series_call_id") },
		"mode removed":       func(b map[string]any) { delete(br(b), "mode") },
		"candles were fresh": func(b map[string]any) {
			b["decided_at"] = time.Now().Add(-40 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
		},
	} {
		r := forged(a, mut)
		if r.Verdict() != verify.Failed {
			t.Errorf("%s: %s", name, r.Verdict())
		}
		if name == "candles were fresh" && checkOf(r, "breaker_degraded") != verify.Fail {
			t.Errorf("%s: %+v", name, r.Checks)
		}
	}

	// The ceiling cannot be forged away: the value is above it.
	g, _ := degradedFixture(t)
	over, _ := decideAmount(t, g, big6)
	if r := forged(over, approve); checkOf(r, "breaker_degraded") != verify.Fail {
		t.Errorf("%+v", r.Checks)
	}

	// A policy without the mode cannot claim it.
	h, _ := breakerFixture(t)
	plain, _ := decideAmount(t, h, small)
	if r := forged(plain, func(b map[string]any) { br(b)["mode"] = "degraded" }); checkOf(r, "breaker_degraded") != verify.Fail {
		t.Errorf("%+v", r.Checks)
	}
}
