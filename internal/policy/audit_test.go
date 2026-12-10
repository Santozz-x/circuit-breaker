package policy

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

const wSOL = "So11111111111111111111111111111111111111112"

const yamlAudit = yamlBase + "audit:\n  max_divergence_bps: 50\n"

// Hash of the base policy computed with the code that predates T6.1: policies
// without audit must not change hash, otherwise the change would show up as a
// policy_change without anyone having touched the policy.
const hashBaseBeforeAudit = "39c17265ac48612b1736f8a4a8fb7e59379c810314450e71d4cc48ddf429066d"

func TestAuditDoesNotChangeTheHashOfWhoDoesNotUseIt(t *testing.T) {
	if got := mustPolicy(t, yamlBase).Hash(); got != hashBaseBeforeAudit {
		t.Fatalf("hash of the policy without audit changed: %s", got)
	}
}

func TestAuditChangesTheHash(t *testing.T) {
	base := mustPolicy(t, yamlBase).Hash()
	a50 := mustPolicy(t, yamlAudit).Hash()
	a51 := mustPolicy(t, strings.Replace(yamlAudit, "50", "51", 1)).Hash()
	if a50 == base || a51 == a50 || a51 == base {
		t.Fatal("enabling or changing the tolerance must change the hash")
	}
}

func TestAuditParse(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	if !p.AuditEnabled() || p.AuditMaxDivergenceBps() != 50 {
		t.Errorf("audit should be on with 50 bps: %v %d", p.AuditEnabled(), p.AuditMaxDivergenceBps())
	}
	if b := mustPolicy(t, yamlBase); b.AuditEnabled() || b.AuditMaxDivergenceBps() != 0 {
		t.Error("a policy without an audit block does not require an audit")
	}
	var nilPolicy *Policy
	if nilPolicy.AuditEnabled() || nilPolicy.AuditMaxDivergenceBps() != 0 {
		t.Error("a nil policy does not require an audit")
	}
	for name, y := range map[string]string{
		"zero":                 yamlBase + "audit:\n  max_divergence_bps: 0\n",
		"negative":             yamlBase + "audit:\n  max_divergence_bps: -5\n",
		"above 100%":           yamlBase + "audit:\n  max_divergence_bps: 10001\n",
		"empty block":          yamlBase + "audit: {}\n",
		"unknown field":        yamlBase + "audit:\n  max_divergence_bps: 50\n  extra: 1\n",
		"text":                 yamlBase + "audit:\n  max_divergence_bps: \"50\"\n",
		"decimal":              yamlBase + "audit:\n  max_divergence_bps: 50.5\n",
		"scientific":           yamlBase + "audit:\n  max_divergence_bps: 5e1\n",
		"integer as float":     yamlBase + "audit:\n  max_divergence_bps: 50.0\n",
		"data.max_age decimal": strings.Replace(yamlBase, "max_age_seconds: 60", "max_age_seconds: 60.5", 1),
		"version decimal":      strings.Replace(yamlBase, "version: 1", "version: 1.5", 1),
	} {
		if _, err := Parse([]byte(y)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: should be invalid: %v", name, err)
		}
	}
	for _, ok := range []string{"1", "50", "10000"} {
		if _, err := Parse([]byte(yamlBase + "audit:\n  max_divergence_bps: " + ok + "\n")); err != nil {
			t.Errorf("%s: should be valid: %v", ok, err)
		}
	}
}

func secondQuote(price string) *market.Quote {
	return &market.Quote{Source: market.SourceOnchain, MainnetMint: usdcMain, PriceUSD: price, ObservedAt: t0, CallID: "cg_second"}
}

func auditOf(price string) *market.Audit {
	q := secondQuote(price)
	div, _ := market.DivergenceBps("1", price)
	return &market.Audit{Second: q, DivergenceBps: div}
}

func withAudit(a *market.Audit) Inputs {
	in := good()
	in.Audit = a
	return in
}

func TestAuditRules(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	cases := []struct {
		name   string
		in     Inputs
		want   string // codes, "" = APPROVE
		status string
	}{
		{"agrees", withAudit(auditOf("1")), "", AuditOK},
		{"exactly at the limit passes (50 bps)", withAudit(auditOf("1.005")), "", AuditOK},
		{"1 micro above the limit blocks", withAudit(auditOf("1.005001")), CodePriceDivergence, AuditDivergent},
		{"diverges downward", withAudit(auditOf("0.99")), CodePriceDivergence, AuditDivergent},
		{"tampered quote", withAudit(auditOf("100")), CodePriceDivergence, AuditDivergent},
		{"audit not run", withAudit(nil), CodeAuditUnavailable, AuditUnavailable},
		{"second source with an error", withAudit(&market.Audit{Err: errors.New("network down")}), CodeAuditUnavailable, AuditUnavailable},
		{"no coverage on the second source", withAudit(&market.Audit{Err: market.ErrNoCoverage}), CodeAuditUnavailable, AuditUnavailable},
		{"no second price", withAudit(&market.Audit{}), CodeAuditUnavailable, AuditUnavailable},
		{"error even with a valid second price", withAudit(func() *market.Audit {
			a := auditOf("1")
			a.Err = errors.New("failure after measuring")
			return a
		}()), CodeAuditUnavailable, AuditUnavailable},
		{"second price of another mint", withAudit(func() *market.Audit {
			a := auditOf("1")
			a.Second.MainnetMint = wSOL
			return a
		}()), CodeAuditUnavailable, AuditUnavailable},
		{"second source equal to the primary", withAudit(func() *market.Audit {
			a := auditOf("1")
			a.Second.Source = market.SourceSimple
			return a
		}()), CodeAuditUnavailable, AuditUnavailable},
		{"second price unreadable", withAudit(&market.Audit{Second: secondQuote("abc")}), CodeAuditUnavailable, AuditUnavailable},
		{"second price zero", withAudit(&market.Audit{Second: secondQuote("0")}), CodeAuditUnavailable, AuditUnavailable},
	}
	for _, c := range cases {
		d := p.Evaluate(c.in)
		if got := codes(d); got != c.want {
			t.Errorf("%s: reasons %q, expected %q", c.name, got, c.want)
		}
		if (c.want == "") != (d.Verdict == Approve) {
			t.Errorf("%s: verdict %s", c.name, d.Verdict)
		}
		if d.AuditStatus != c.status || d.AuditToleranceBps != 50 {
			t.Errorf("%s: audit %q tol %d", c.name, d.AuditStatus, d.AuditToleranceBps)
		}
		if d.Verdict == Block && d.Authorized(t0) {
			t.Errorf("%s: BLOCK authorized", c.name)
		}
	}
}

// The divergence number the caller brings is not used: the engine recomputes
// it from the two prices.
func TestAuditIgnoresTheCallersDivergence(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	a := auditOf("100")
	a.DivergenceBps = big.NewRat(0, 1) // the caller says there is no divergence
	if d := p.Evaluate(withAudit(a)); codes(d) != CodePriceDivergence {
		t.Fatalf("the engine should recompute and block: %s %q", d.Verdict, codes(d))
	}
	b := auditOf("1")
	b.DivergenceBps = big.NewRat(99999, 1) // the caller says there is a lot of divergence
	if d := p.Evaluate(withAudit(b)); d.Verdict != Approve {
		t.Fatalf("the engine should recompute and approve: %s %q", d.Verdict, codes(d))
	}
}

func TestDisabledAuditIgnoresTheBlock(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	in := withAudit(auditOf("100"))
	d := p.Evaluate(in)
	if d.Verdict != Approve || d.AuditStatus != "" {
		t.Fatalf("without a requirement in the policy, the audit cannot block: %s %q %q", d.Verdict, codes(d), d.AuditStatus)
	}
	if _, ok := d.Body()["audit"]; ok {
		t.Error("a policy without audit does not store the audit block")
	}
}

// Without a usable primary price there is nothing to compare: the reason is the
// price one, with no audit noise.
func TestAuditAddsNoNoiseWithoutAPrimaryPrice(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	in := good()
	in.Quote = nil
	in.QuoteErr = errors.New("x")
	d := p.Evaluate(in)
	if codes(d) != CodeDataUnavailable || d.AuditStatus != "" {
		t.Fatalf("expected only %s: %q %q", CodeDataUnavailable, codes(d), d.AuditStatus)
	}
}

func TestAuditOnlyTightens(t *testing.T) {
	// For every input, the decision with audit can only be equal to or more
	// restrictive than the one without audit: it never approves what the base blocks.
	base := mustPolicy(t, yamlBase)
	aud := mustPolicy(t, yamlAudit)
	for _, a := range []*market.Audit{nil, auditOf("1"), auditOf("2"), {Err: errors.New("x")}} {
		for _, amount := range []uint64{0, 1, 10_000_000, 50_000_000, 50_000_001} {
			in := withAudit(a)
			in.Intent.Amount = amount
			b, w := base.Evaluate(in), aud.Evaluate(in)
			if b.Verdict == Block && w.Verdict == Approve {
				t.Fatalf("audit loosened: base BLOCK %q, with audit APPROVE", codes(b))
			}
			if len(w.Reasons) < len(b.Reasons) {
				t.Fatalf("audit lost reasons: %q -> %q", codes(b), codes(w))
			}
		}
	}
}

func TestAuditEvidence(t *testing.T) {
	p := mustPolicy(t, yamlAudit)
	d := p.Evaluate(withAudit(auditOf("1.01")))
	au, _ := d.Body()["audit"].(map[string]any)
	if au == nil {
		t.Fatal("audit block missing")
	}
	want := map[string]any{
		"status": AuditDivergent, "tolerance_bps": int64(50), "second_source": market.SourceOnchain,
		"second_price_usd": "1.01", "second_call_id": "cg_second", "divergence_bps": "100.00",
	}
	for k, v := range want {
		if au[k] != v {
			t.Errorf("audit.%s = %v (%T), expected %v", k, au[k], au[k], v)
		}
	}
	if _, err := d.Record("dec_x", ""); err != nil {
		t.Fatalf("the decision with audit should become a record: %v", err)
	}

	// Unavailable: stores the error, does not store a second price.
	u := p.Evaluate(withAudit(&market.Audit{Err: errors.New("network down")}))
	ua, _ := u.Body()["audit"].(map[string]any)
	if ua["status"] != AuditUnavailable || ua["error"] == nil || ua["second_price_usd"] != nil || ua["divergence_bps"] != nil {
		t.Errorf("unavailable audit stored wrongly: %v", ua)
	}
	if _, err := u.Record("dec_y", ""); err != nil {
		t.Fatalf("the unavailable decision should become a record: %v", err)
	}
}

func TestRegisteredPolicyCarriesTheTolerance(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := Register(ctx, st, mustPolicy(t, yamlAudit), "pol-a", t0); err != nil {
		t.Fatal(err)
	}
	last, _ := st.LastEvidenceOfType(ctx, TypePolicyChange)
	if got, _ := last.Body["audit_max_divergence_bps"].(interface{ Int64() (int64, error) }); got == nil {
		// the store parse returns json.Number
		t.Fatalf("policy_change should carry the tolerance: %v", last.Body)
	} else if v, _ := got.Int64(); v != 50 {
		t.Errorf("tolerance %d", v)
	}
	if _, err := Register(ctx, st, mustPolicy(t, yamlBase), "pol-b", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	last, _ = st.LastEvidenceOfType(ctx, TypePolicyChange)
	if _, ok := last.Body["audit_max_divergence_bps"]; ok {
		t.Error("a policy without audit does not store the tolerance")
	}
}
