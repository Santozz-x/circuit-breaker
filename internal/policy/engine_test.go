package policy

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

var (
	t0       = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	usdcMain = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	devUSDC  = "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr"
)

// Test asset with 6 decimal places and price 1: amount in minimum units =
// micro-USD, which makes the exact limits easy to check.
func usdc() market.Asset {
	return market.Asset{Symbol: "USDC", DevnetMint: devUSDC, MainnetMint: usdcMain, Decimals: 6}
}

func quoteAt(age time.Duration, price string) *market.Quote {
	st := t0.Add(-age)
	return &market.Quote{Source: market.SourceSimple, MainnetMint: usdcMain, PriceUSD: price,
		SourceTime: &st, ObservedAt: t0, CallID: "cg_test"}
}

func good() Inputs {
	return Inputs{
		Intent:        Intent{RequestID: "req-1", Agent: "agent-a", Symbol: "USDC", Amount: 10_000_000, Destination: destA},
		Asset:         usdc(),
		Quote:         quoteAt(5*time.Second, "1"),
		DailySpentUSD: big.NewRat(0, 1),
		Now:           t0,
	}
}

func codes(d Decision) string {
	var c []string
	for _, r := range d.Reasons {
		c = append(c, r.Code)
	}
	return strings.Join(c, ",")
}

func TestApproves(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	d := p.Evaluate(good())
	if d.Verdict != Approve || len(d.Reasons) != 0 {
		t.Fatalf("%s %v", d.Verdict, d.Reasons)
	}
	if d.ValueUSD == nil || d.ValueUSD.Cmp(big.NewRat(10, 1)) != 0 {
		t.Errorf("value: %v", d.ValueUSD)
	}
	if d.ExpiresAt == nil || !d.ExpiresAt.Equal(t0.Add(120*time.Second)) {
		t.Errorf("validity: %v", d.ExpiresAt)
	}
	if d.PolicyHash != p.Hash() || d.PolicyName != "test" || d.PolicyVersion != 1 {
		t.Errorf("policy in the decision: %+v", d)
	}
}

func TestRules(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	cases := []struct {
		name string
		mut  func(in *Inputs)
		want string // expected codes, in order; "" = APPROVE
	}{
		{"exact per-operation limit passes", func(in *Inputs) { in.Intent.Amount = 50_000_000 }, ""},
		{"per-operation limit + 1 micro blocks", func(in *Inputs) { in.Intent.Amount = 50_000_001 }, CodeLimitPerOperation},
		{"exact daily limit passes", func(in *Inputs) { in.Intent.Amount = 50_000_000; in.DailySpentUSD = big.NewRat(150, 1) }, ""},
		{"daily limit + 1 micro blocks", func(in *Inputs) {
			in.Intent.Amount = 50_000_000
			in.DailySpentUSD = new(big.Rat).SetFrac64(150_000_001, 1_000_000)
		}, CodeLimitDaily},
		{"daily and per-operation together", func(in *Inputs) { in.Intent.Amount = 60_000_000; in.DailySpentUSD = big.NewRat(150, 1) },
			CodeLimitPerOperation + "," + CodeLimitDaily},
		{"zero amount", func(in *Inputs) { in.Intent.Amount = 0 }, CodeAmountInvalid},
		{"amount above the safe limit", func(in *Inputs) { in.Intent.Amount = 1 << 53 }, CodeAmountInvalid},
		{"asset outside the policy", func(in *Inputs) { in.Intent.Symbol = "DOGE"; in.Asset.Symbol = "DOGE" }, CodeAssetNotAllowed},
		{"resolved asset differs from the requested one", func(in *Inputs) { in.Asset.Symbol = "SOL" }, CodeAssetNotAllowed},
		{"destination outside the allowlist", func(in *Inputs) { in.Intent.Destination = "11111111111111111111111111111111" }, CodeDestinationNotAllow},
		{"destination is not a key", func(in *Inputs) { in.Intent.Destination = "xxx" }, CodeDestinationInvalid},
		{"data with age exactly at the maximum", func(in *Inputs) { in.Quote = quoteAt(60*time.Second, "1") }, ""},
		{"data 1 ms beyond the maximum", func(in *Inputs) { in.Quote = quoteAt(60*time.Second+time.Millisecond, "1") }, market.ReasonStaleData},
		{"data without a source timestamp", func(in *Inputs) { q := quoteAt(0, "1"); q.SourceTime = nil; in.Quote = q }, market.ReasonMissingTimestamp},
		{"data from the future", func(in *Inputs) { in.Quote = quoteAt(-6*time.Second, "1") }, market.ReasonFutureTimestamp},
		{"price of another mint", func(in *Inputs) {
			q := quoteAt(0, "1")
			q.MainnetMint = "So11111111111111111111111111111111111111112"
			in.Quote = q
		}, CodeQuoteMismatch},
		{"no coverage", func(in *Inputs) { in.Quote = nil; in.QuoteErr = fmt.Errorf("x: %w", market.ErrNoCoverage) }, market.ReasonNoCoverage},
	}
	for _, c := range cases {
		in := good()
		c.mut(&in)
		d := p.Evaluate(in)
		want := c.want
		if want == "" {
			if d.Verdict != Approve {
				t.Errorf("%s: expected APPROVE, got %s (%s)", c.name, d.Verdict, codes(d))
			}
			continue
		}
		if d.Verdict != Block || codes(d) != want {
			t.Errorf("%s: expected BLOCK[%s], got %s[%s]", c.name, want, d.Verdict, codes(d))
		}
		if d.ExpiresAt != nil || d.Authorized(t0) {
			t.Errorf("%s: BLOCK cannot have a validity or authorize", c.name)
		}
	}
}

// ---------- INJECTED FAILURE: data, spend and policy failures ----------

func TestInjectedFailureNeverAuthorizes(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	failures := map[string]struct {
		pol  *Policy
		mut  func(in *Inputs)
		code string
	}{
		"INJECTED FAILURE: policy missing":  {nil, func(in *Inputs) {}, CodePolicyUnavailable},
		"INJECTED FAILURE: Coingecko down":  {p, func(in *Inputs) { in.Quote = nil; in.QuoteErr = errors.New("connection refused") }, CodeDataUnavailable},
		"INJECTED FAILURE: price missing":   {p, func(in *Inputs) { in.Quote = nil }, CodeDataUnavailable},
		"INJECTED FAILURE: error and price": {p, func(in *Inputs) { in.QuoteErr = errors.New("partial") }, CodeDataUnavailable},
		"INJECTED FAILURE: daily spend":     {p, func(in *Inputs) { in.SpentErr = errors.New("database down") }, CodeSpendUnknown},
		"INJECTED FAILURE: spend unknown":   {p, func(in *Inputs) { in.DailySpentUSD = nil }, CodeSpendUnknown},
		"INJECTED FAILURE: negative spend":  {p, func(in *Inputs) { in.DailySpentUSD = big.NewRat(-1, 1) }, CodeSpendUnknown},
		"INJECTED FAILURE: invalid price":   {p, func(in *Inputs) { in.Quote = quoteAt(0, "abc") }, CodeDataUnavailable},
		"INJECTED FAILURE: zeroed clock":    {p, func(in *Inputs) { in.Now = time.Time{} }, ""},
	}
	for name, f := range failures {
		in := good()
		f.mut(&in)
		d := f.pol.Evaluate(in)
		if d.Verdict != Block {
			t.Errorf("%s: got %s", name, d.Verdict)
			continue
		}
		if f.code != "" && !strings.Contains(codes(d), f.code) {
			t.Errorf("%s: missing %s in [%s]", name, f.code, codes(d))
		}
		if d.Authorized(t0) {
			t.Errorf("%s: authorized", name)
		}
		// Every refusal becomes a valid evidence record.
		rec, err := d.Record("dec-"+strings.ReplaceAll(name, " ", "_"), "")
		if err != nil {
			t.Errorf("%s: refusal without a record: %v", name, err)
		} else if err := rec.Verify(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestInjectedFailurePanicBecomesBlock(t *testing.T) {
	// An unvalidated policy (nil internal fields) makes the evaluation panic.
	d := (&Policy{assetSet: map[string]bool{"USDC": true}, destSet: map[string]bool{destA: true}}).Evaluate(good())
	if d.Verdict != Block || !strings.Contains(codes(d), CodeInternalError) {
		t.Fatalf("expected BLOCK with INTERNAL_ERROR, got %s [%s]", d.Verdict, codes(d))
	}
	if d.Authorized(t0) || d.ExpiresAt != nil || d.ValueUSD != nil {
		t.Error("a decision with a panic cannot authorize")
	}
}

// Property: under thousands of random inputs, APPROVE only appears with every
// input valid and every rule checked.
func TestPropertyApproveOnlyWhenEverythingIsValid(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	rng := rand.New(rand.NewSource(20261208))
	dests := []string{destA, destB, "11111111111111111111111111111111", "", "lixo"}
	syms := []string{"USDC", "SOL", "DOGE", ""}
	approves := 0
	for i := 0; i < 30000; i++ {
		in := good()
		if rng.Intn(4) == 0 {
			in.Intent.Amount = []uint64{0, 1, 49_999_999, 50_000_000, 50_000_001, 1 << 53, ^uint64(0)}[rng.Intn(7)]
		}
		if rng.Intn(4) == 0 {
			in.Intent.Destination = dests[rng.Intn(len(dests))]
		}
		if rng.Intn(4) == 0 {
			in.Intent.Symbol = syms[rng.Intn(len(syms))]
		}
		if rng.Intn(4) == 0 {
			in.Asset.Symbol = syms[rng.Intn(len(syms))]
		}
		switch rng.Intn(8) {
		case 0:
			in.Quote = nil
		case 1:
			in.QuoteErr = errors.New("x")
		case 2:
			in.Quote = quoteAt(time.Duration(rng.Intn(200))*time.Second-20*time.Second, "1")
		case 3:
			q := quoteAt(0, "1")
			q.SourceTime = nil
			in.Quote = q
		case 4:
			in.Quote = quoteAt(0, []string{"0", "-1", "", "x", "1.5", "0.5"}[rng.Intn(6)])
		}
		switch rng.Intn(6) {
		case 0:
			in.DailySpentUSD = nil
		case 1:
			in.SpentErr = errors.New("x")
		case 2:
			in.DailySpentUSD = big.NewRat(int64(rng.Intn(260)), 1)
		}
		d := p.Evaluate(in)
		if d.Verdict == Block {
			if d.Authorized(t0) {
				t.Fatalf("BLOCK authorized: %+v", in)
			}
			continue
		}
		approves++
		okAmount := in.Intent.Amount > 0 && in.Intent.Amount <= maxSafeAmount
		okQuote := in.Quote != nil && in.QuoteErr == nil && in.Quote.MainnetMint == usdcMain &&
			in.Quote.SourceTime != nil && p.fresh.Check(in.Quote, in.Now) == nil
		okSpent := in.SpentErr == nil && in.DailySpentUSD != nil && in.DailySpentUSD.Sign() >= 0
		// The engine trusts the Asset the caller resolved from the asset allowlist;
		// it checks that the symbol matches the request and is in the policy.
		okNames := in.Intent.Symbol == in.Asset.Symbol && (in.Intent.Symbol == "USDC" || in.Intent.Symbol == "SOL") &&
			(in.Intent.Destination == destA || in.Intent.Destination == destB)
		if !(okAmount && okQuote && okSpent && okNames) || len(d.Reasons) != 0 || d.ValueUSD == nil || d.ExpiresAt == nil {
			t.Fatalf("improper APPROVE: %+v -> %+v", in, d)
		}
		if d.ValueUSD.Cmp(big.NewRat(50, 1)) > 0 ||
			new(big.Rat).Add(in.DailySpentUSD, d.ValueUSD).Cmp(big.NewRat(200, 1)) > 0 {
			t.Fatalf("APPROVE above the limit: %v + %v", in.DailySpentUSD, d.ValueUSD)
		}
	}
	if approves < 500 {
		t.Fatalf("the generator almost never approves (%d); the property became weak", approves)
	}
	t.Logf("%d approvals verified over 30000 inputs", approves)
}

// ---------- authorization validity ----------

func TestAuthorizationExpiresAtTheBoundary(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	d := p.Evaluate(good())
	cases := []struct {
		at   time.Time
		want bool
	}{
		{t0, true},
		{t0.Add(120 * time.Second), true}, // exactly at the validity
		{t0.Add(120*time.Second + time.Millisecond), false},
		{t0.Add(-time.Millisecond), false}, // before being decided
	}
	for _, c := range cases {
		if got := d.Authorized(c.at); got != c.want {
			t.Errorf("at %v: got %v, want %v", c.at.Sub(t0), got, c.want)
		}
	}
	var nilD *Decision
	if nilD.Authorized(t0) || (&Decision{Verdict: Approve}).Authorized(t0) {
		t.Error("a nil decision or one without validity cannot authorize")
	}
}

// ---------- evidence ----------

func TestDecisionRecord(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	d := p.Evaluate(good())
	rec, err := d.Record("dec-1", "")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := rec.MarshalCanonical()
	if _, err := evidence.ParseAndVerify(data); err != nil {
		t.Fatal(err)
	}
	b := rec.Body
	asset := b["asset"].(map[string]any)
	if asset["execution_network"] != "devnet" || asset["valuation_network"] != "mainnet" || asset["mainnet_mint"] != usdcMain {
		t.Errorf("network labels: %+v", asset)
	}
	pol := b["policy"].(map[string]any)
	if pol["hash"] != p.Hash() || pol["version"] != int64(1) {
		t.Errorf("policy in the record: %+v", pol)
	}
	val := b["valuation"].(map[string]any)
	if val["value_usd"] != "10.000000" || val["price_usd"] != "1" || val["quote_call_id"] != "cg_test" {
		t.Errorf("valuation: %+v", val)
	}
	if b["verdict"] != "APPROVE" || b["expires_at"] != "2026-12-08T12:02:00.000Z" {
		t.Errorf("verdict/validity: %v %v", b["verdict"], b["expires_at"])
	}
}

// If the evidence cannot be stored, the decision cannot proceed: the error propagates.
func TestInvalidTextDoesNotBecomeSilentEvidence(t *testing.T) {
	in := good()
	in.Intent.Agent = "agent\xff"
	d := mustPolicy(t, yamlBase).Evaluate(in)
	if _, err := d.Record("dec-x", ""); !errors.Is(err, evidence.ErrInvalidUTF8) {
		t.Fatalf("expected ErrInvalidUTF8, got %v", err)
	}
}

func TestExternalErrorDetailIsSanitized(t *testing.T) {
	in := good()
	in.Quote, in.QuoteErr = nil, errors.New("truncated body "+string([]byte{0xe2, 0x82})+strings.Repeat("x", 500))
	d := mustPolicy(t, yamlBase).Evaluate(in)
	if _, err := d.Record("dec-y", ""); err != nil {
		t.Fatalf("detail with invalid UTF-8 broke the evidence: %v", err)
	}
	if len([]rune(d.Reasons[0].Detail)) > 304 {
		t.Errorf("detail too long: %d", len([]rune(d.Reasons[0].Detail)))
	}
}

// A startup that goes back to an earlier policy asks for the id that policy
// already used (the caller derives it from the hash). It must still start.
func TestRegisterPolicyGoingBackToAnEarlierOne(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	p1 := mustPolicy(t, yamlBase)
	p2 := mustPolicy(t, strings.Replace(yamlBase, `"50"`, `"60"`, 1))

	for i, p := range []*Policy{p1, p2, p1, p2, p1} {
		at := t0.Add(time.Duration(i) * time.Hour)
		if ch, err := Register(ctx, st, p, "pol_"+p.Hash()[:16], at); err != nil || !ch {
			t.Fatalf("startup %d: changed=%v err=%v", i, ch, err)
		}
		last, err := st.LastEvidenceOfType(ctx, TypePolicyChange)
		if err != nil {
			t.Fatal(err)
		}
		if got := last.Body["policy"].(map[string]any)["hash"]; got != p.Hash() {
			t.Fatalf("startup %d: last registered %v, want %s", i, got, p.Hash())
		}
	}
	all, _ := st.ListEvidence(ctx)
	if len(all) != 5 {
		t.Errorf("every change must stay on record, got %d", len(all))
	}
}

func TestRegisterPolicyStoresChange(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	p1 := mustPolicy(t, yamlBase)

	if ch, err := Register(ctx, st, p1, "pol-1", t0); err != nil || !ch {
		t.Fatalf("first: %v %v", ch, err)
	}
	if ch, err := Register(ctx, st, p1, "pol-2", t0); err != nil || ch {
		t.Fatalf("the same policy must not be stored again: %v %v", ch, err)
	}
	p2 := mustPolicy(t, strings.Replace(yamlBase, `"50"`, `"60"`, 1))
	if ch, err := Register(ctx, st, p2, "pol-3", t0.Add(time.Hour)); err != nil || !ch {
		t.Fatalf("change: %v %v", ch, err)
	}
	last, err := st.LastEvidenceOfType(ctx, TypePolicyChange)
	if err != nil {
		t.Fatal(err)
	}
	pol := last.Body["policy"].(map[string]any)
	if last.ID != "pol-3" || pol["hash"] != p2.Hash() || last.Body["previous_policy_hash"] != p1.Hash() {
		t.Errorf("change record: %+v", last)
	}
	all, _ := st.ListEvidence(ctx)
	if len(all) != 2 {
		t.Errorf("expected 2 records, got %d", len(all))
	}
}
