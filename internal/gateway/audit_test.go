package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
)

const policyAuditYAML = policyYAML + "audit:\n  max_divergence_bps: 50\n"

// fakeAudit returns a fixed second price (the first one is "1"), or an error.
type fakeAudit struct {
	calls  atomic.Int64
	second string
	err    error
	gotP   *market.Quote
}

func (f *fakeAudit) Audit(_ context.Context, a market.Asset, primary *market.Quote) *market.Audit {
	f.calls.Add(1)
	f.gotP = primary
	if f.err != nil {
		return &market.Audit{Err: fmt.Errorf("%w: %w", market.ErrAudit, f.err)}
	}
	q := &market.Quote{Source: market.SourceOnchain, MainnetMint: a.MainnetMint, PriceUSD: f.second,
		ObservedAt: primary.ObservedAt, CallID: "cg_second"}
	div, err := market.DivergenceBps(primary.PriceUSD, f.second)
	return &market.Audit{Second: q, DivergenceBps: div, Err: err}
}

func reasonCodes(r result) string { return fmt.Sprint(r.body["reasons"]) }

func TestAgreeingAuditApprovesAndStoresTheEvidence(t *testing.T) {
	au := &fakeAudit{second: "1.004"}
	e := newEnvWith(t, policyAuditYAML, au)
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	if r.code != 200 || r.body["verdict"] != "APPROVE" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	rec, err := e.st.GetEvidence(context.Background(), "dec_agent-a_req-00000001")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := rec.Body["audit"].(map[string]any)
	if a["status"] != "OK" || a["second_call_id"] != "cg_second" || a["divergence_bps"] != "40.00" {
		t.Errorf("audit evidence: %v", a)
	}
	if au.gotP == nil || au.gotP.CallID != "cg_fake" {
		t.Error("the audit must check the same price the decision used")
	}
}

func TestTamperedQuoteOnTheSecondSourceBlocks(t *testing.T) {
	e := newEnvWith(t, policyAuditYAML, &fakeAudit{second: "2"})
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	if r.code != 200 || r.body["verdict"] != "BLOCK" || reasonCodes(r) != "[PRICE_DIVERGENCE]" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if _, has := r.body["expires_at"]; has {
		t.Error("BLOCK with a validity")
	}
}

func TestSecondSourceDownBlocks(t *testing.T) {
	e := newEnvWith(t, policyAuditYAML, &fakeAudit{err: errors.New("503")})
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	if r.code != 200 || r.body["verdict"] != "BLOCK" || reasonCodes(r) != "[AUDIT_UNAVAILABLE]" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	rec, _ := e.st.GetEvidence(context.Background(), "dec_agent-a_req-00000001")
	a, _ := rec.Body["audit"].(map[string]any)
	if a["status"] != "UNAVAILABLE" || a["error"] == nil {
		t.Errorf("the failure must be in the evidence: %v", a)
	}
}

func TestNoPrimaryPriceDoesNotQueryTheSecondSource(t *testing.T) {
	au := &fakeAudit{second: "1"}
	e := newEnvWith(t, policyAuditYAML, au)
	e.quotes.err = errors.New("coingecko down")
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	if r.body["verdict"] != "BLOCK" || reasonCodes(r) != "[DATA_UNAVAILABLE]" {
		t.Fatalf("%s", r.raw)
	}
	if au.calls.Load() != 0 {
		t.Error("without a primary price there is nothing to check: no call is spent")
	}
}

func TestPolicyWithoutAuditDoesNotQueryTheSecondSource(t *testing.T) {
	au := &fakeAudit{second: "100"}
	e := newEnvWith(t, policyYAML, au)
	r := e.post(t, e.tokA, reqBody("req-00000001", "10000000", destA))
	if r.body["verdict"] != "APPROVE" || au.calls.Load() != 0 {
		t.Fatalf("without a requirement in the policy, no second query: %s (%d calls)", r.raw, au.calls.Load())
	}
}

func TestRepeatDoesNotQueryTheSecondSourceAgain(t *testing.T) {
	au := &fakeAudit{second: "1"}
	e := newEnvWith(t, policyAuditYAML, au)
	body := reqBody("req-00000001", "10000000", destA)
	e.post(t, e.tokA, body)
	e.post(t, e.tokA, body)
	if au.calls.Load() != 1 {
		t.Errorf("a repeated request returns the original decision without re-querying: %d calls", au.calls.Load())
	}
}

func TestPolicyWithAuditRequiresAConfiguredSource(t *testing.T) {
	defer func() {
		if recover() != nil {
			t.Fatal("should not panic")
		}
	}()
	// newEnvWith fails the test if New returns an error; here the error is expected.
	if _, err := newHandlerForTest(policyAuditYAML, nil); err == nil {
		t.Fatal("a policy with audit and no source must fail at startup")
	}
	if _, err := newHandlerForTest(policyAuditYAML, &fakeAudit{}); err != nil {
		t.Fatalf("with a source it should start: %v", err)
	}
	if _, err := newHandlerForTest(policyYAML, nil); err != nil {
		t.Fatalf("without audit in the policy no source is needed: %v", err)
	}
}

func newHandlerForTest(policyDoc string, audit AuditSource) (*Handler, error) {
	_, hashA, _ := GenerateToken()
	agents, err := ParseAgents([]byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agent-a\n    token_sha256: %q\n", hashA)))
	if err != nil {
		return nil, err
	}
	pol, err := policy.Parse([]byte(policyDoc))
	if err != nil {
		return nil, err
	}
	reg, err := market.ParseRegistry([]byte(assetsJSON))
	if err != nil {
		return nil, err
	}
	st, err := store.Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer st.Close()
	return New(Config{Agents: agents, Registry: reg, Policy: pol, Ledger: st, Quotes: &fakeQuotes{clk: &clock{t: t0}}, Audit: audit})
}
