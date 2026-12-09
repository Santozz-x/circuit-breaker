package policy

import (
	"errors"
	"strings"
	"testing"

	"circuitbreaker/internal/market"
)

func TestAuditPoolsInThePolicyFile(t *testing.T) {
	plain := mustPolicy(t, yamlBase+"audit: {max_divergence_bps: 150}\n")
	pinned := mustPolicy(t, yamlBase+"audit: {max_divergence_bps: 150, pools: {USDC: "+testPool+", SOL: "+testPool+"}}\n")
	if plain.Hash() == pinned.Hash() {
		t.Error("the pool must be part of the policy hash")
	}
	if pinned.AuditPools()["USDC"] != testPool || len(plain.AuditPools()) != 0 {
		t.Error(pinned.AuditPools(), plain.AuditPools())
	}
	for name, pools := range map[string]string{
		"empty":             "{}",
		"asset without one": "{BONK: " + testPool + "}",
		"not a key":         "{USDC: abc, SOL: " + testPool + "}",
		"extra":             "{USDC: " + testPool + ", SOL: " + testPool + ", BONK: " + testPool + "}",
	} {
		if _, err := Parse([]byte(yamlBase + "audit: {max_divergence_bps: 150, pools: " + pools + "}\n")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEngineRequiresThePinnedPoolAsSecondSource(t *testing.T) {
	p := mustPolicy(t, yamlBase+"audit: {max_divergence_bps: 150, pools: {USDC: "+testPool+", SOL: "+testPool+"}}\n")
	second := func(source, pool string) *market.Audit {
		return &market.Audit{Second: &market.Quote{Source: source, Pool: pool, MainnetMint: usdcMain, PriceUSD: "1", CallID: "b"}}
	}
	for name, c := range map[string]struct {
		au *market.Audit
		ok bool
	}{
		"pinned pool":       {second(market.SourcePool, testPool), true},
		"aggregated price":  {second(market.SourceOnchain, ""), false},
		"labelled with it":  {second(market.SourceOnchain, testPool), false},
		"another pool":      {second(market.SourcePool, "11111111111111111111111111111112"), false},
		"pool not declared": {second(market.SourcePool, ""), false},
	} {
		in := good()
		in.Audit = c.au
		d := p.Evaluate(in)
		if c.ok != (d.Verdict == Approve) || (!c.ok && !strings.Contains(codes(d), CodeAuditUnavailable)) {
			t.Errorf("%s: %s %v", name, d.Verdict, d.Reasons)
		}
	}
}
