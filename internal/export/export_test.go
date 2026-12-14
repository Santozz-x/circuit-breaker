package export

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

const (
	gateway  = "ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw"
	stranger = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	solMint  = "So11111111111111111111111111111111111111112"
)

var base = time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)

type fixture struct {
	t  *testing.T
	st *store.Store
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &fixture{t: t, st: st}
}

func (f *fixture) put(id, typ string, at time.Time, body map[string]any) *evidence.Record {
	f.t.Helper()
	rec, err := evidence.New(id, typ, at, "", body)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.AppendEvidence(context.Background(), rec); err != nil {
		f.t.Fatal(err)
	}
	return rec
}

// quote stores the raw call the decision priced from and returns its id.
func (f *fixture) quote(id string, price string) {
	f.t.Helper()
	body := []byte(`{"` + solMint + `":{"usd":` + price + `,"last_updated_at":1796845924}}`)
	sum := sha256.Sum256(body)
	err := f.st.RecordCall(context.Background(), coingecko.CallRecord{
		ID: id, Endpoint: "/simple/token_price/solana",
		Params:    map[string]string{"contract_addresses": solMint, "vs_currencies": "usd"},
		FetchedAt: base, Status: 200, Attempts: 1, Body: body, BodySHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// operation stores a full approved, anchored and executed decision.
func (f *fixture) operation(name string, at time.Time) *evidence.Record {
	f.t.Helper()
	callID := "cg_" + name
	f.quote(callID, "61.11")
	decision := f.put("dec_"+name, "decision", at, map[string]any{
		"verdict":   "APPROVE",
		"intent":    map[string]any{"asset": "SOL", "amount_base_units": int64(2000000), "destination": gateway},
		"valuation": map[string]any{"price_usd": "61.11", "quote_call_id": callID},
	})
	f.anchorOf(decision, gateway)
	execution := f.put(anchor.ExecutionID(decision.ID), "execution", at.Add(time.Minute), map[string]any{
		"decision_id": decision.ID, "decision_hash": decision.Hash, "status": "CONFIRMED",
		"signature": "3VbbHgZqBRf1Uo4PKcGtF9sNmfQiJ2LD8UGw9Pfk6hnRy7pNfxXuoiyZqVoCxRbpfV9gdB9mi2CxEUkeyw1HsdWV",
	})
	f.anchorOf(execution, gateway)
	return decision
}

func (f *fixture) anchorOf(rec *evidence.Record, signer string) *evidence.Record {
	f.t.Helper()
	memo, err := anchor.MemoText(rec.Hash, rec.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.put(anchor.AnchorID(rec.ID), "anchor", base.Add(time.Hour), map[string]any{
		"anchored_id": rec.ID, "anchored_type": rec.Type, "anchored_hash": rec.Hash, "memo": memo,
		"signer": signer, "cluster": "devnet", "signature": "sig", "slot": int64(1), "confirmation": "finalized",
	})
}

func (f *fixture) build(opt Options) Bundle {
	f.t.Helper()
	if opt.Gateway == "" {
		opt.Gateway = gateway
	}
	opt.Now = func() time.Time { return base.Add(24 * time.Hour) }
	bundle, err := Build(context.Background(), f.st, opt)
	if err != nil {
		f.t.Fatal(err)
	}
	return bundle
}

func reasons(b Bundle) map[string]string {
	out := map[string]string{}
	for _, s := range b.Skipped {
		out[s.DecisionID] = s.Reason
	}
	return out
}

func TestAnApprovedExecutedAnchoredDecisionIsExported(t *testing.T) {
	f := newFixture(t)
	f.operation("a", base)
	bundle := f.build(Options{})

	if bundle.Format != FormatVersion || bundle.GatewayPubkey != gateway || len(bundle.Operations) != 1 || len(bundle.Skipped) != 0 {
		t.Fatalf("bundle = %+v", bundle)
	}
	op := bundle.Operations[0]
	for name, raw := range map[string]json.RawMessage{"decision": op.Decision, "decision_anchor": op.DecisionAnchor, "execution": op.Execution, "execution_anchor": op.ExecutionAnchor} {
		if _, err := evidence.ParseAndVerify(raw); err != nil {
			t.Fatalf("%s does not verify: %v", name, err)
		}
	}
	if op.QuoteCall.ID != "cg_a" || op.QuoteCall.Endpoint != "/simple/token_price/solana" || op.QuoteCall.Status != 200 {
		t.Fatalf("quote call = %+v", op.QuoteCall)
	}
	sum := sha256.Sum256(op.QuoteCall.Body)
	if hex.EncodeToString(sum[:]) != op.QuoteCall.BodySHA256 {
		t.Fatal("the body in the bundle is not the one the hash is of")
	}
}

func TestTheRecordsAreTheStoredBytesNotARewrite(t *testing.T) {
	f := newFixture(t)
	decision := f.operation("a", base)
	stored, err := f.st.GetEvidenceBytes(context.Background(), decision.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.build(Options{}).Operations[0].Decision; !bytes.Equal(got, stored) {
		t.Fatalf("decision was rewritten:\n%s\n%s", got, stored)
	}
}

func TestEveryDecisionIsExportedOrSkippedWithAReason(t *testing.T) {
	f := newFixture(t)
	f.operation("ok", base)

	// Blocked: nothing to transfer.
	f.put("dec_blocked", "decision", base.Add(time.Minute), map[string]any{"verdict": "BLOCK", "reasons": []any{"STALE_DATA"}})
	// Approved but never executed.
	f.quote("cg_wait", "61.11")
	f.put("dec_wait", "decision", base.Add(2*time.Minute), map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_wait"}})
	// Executed but its decision was never anchored.
	f.quote("cg_free", "61.11")
	free := f.put("dec_free", "decision", base.Add(3*time.Minute), map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_free"}})
	f.put(anchor.ExecutionID(free.ID), "execution", base.Add(4*time.Minute), map[string]any{"decision_id": free.ID, "decision_hash": free.Hash})
	// Anchored by someone else.
	f.quote("cg_other", "61.11")
	other := f.put("dec_other", "decision", base.Add(5*time.Minute), map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_other"}})
	f.anchorOf(other, stranger)
	f.put(anchor.ExecutionID(other.ID), "execution", base.Add(6*time.Minute), map[string]any{"decision_id": other.ID, "decision_hash": other.Hash})
	// An execution that belongs to another record of the decision.
	f.quote("cg_swap", "61.11")
	swap := f.put("dec_swap", "decision", base.Add(7*time.Minute), map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_swap"}})
	f.anchorOf(swap, gateway)
	f.put(anchor.ExecutionID(swap.ID), "execution", base.Add(8*time.Minute), map[string]any{"decision_id": swap.ID, "decision_hash": strings.Repeat("0", 64)})
	// The raw call is gone.
	nocall := f.put("dec_nocall", "decision", base.Add(9*time.Minute), map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_missing"}})
	f.anchorOf(nocall, gateway)
	f.put(anchor.ExecutionID(nocall.ID), "execution", base.Add(10*time.Minute), map[string]any{"decision_id": nocall.ID, "decision_hash": nocall.Hash})

	bundle := f.build(Options{})
	if len(bundle.Operations) != 1 || bundle.Operations[0].DecisionID != "dec_ok" {
		t.Fatalf("exported = %+v", bundle.Operations)
	}
	want := map[string]string{
		"dec_blocked": ReasonNotApproved,
		"dec_wait":    ReasonNotExecuted,
		"dec_free":    ReasonNotAnchored,
		"dec_other":   ReasonAnchorSigner,
		"dec_swap":    ReasonExecutionNotBound,
		"dec_nocall":  ReasonQuoteMissing,
	}
	got := reasons(bundle)
	for id, reason := range want {
		if got[id] != reason {
			t.Errorf("%s: reason = %q, want %q (all: %v)", id, got[id], reason, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("skipped = %v", got)
	}
}

func TestAnAnchorThatDoesNotNameTheDecisionIsRefused(t *testing.T) {
	f := newFixture(t)
	decision := f.put("dec_x", "decision", base, map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_x"}})
	f.quote("cg_x", "61.11")
	f.put(anchor.AnchorID(decision.ID), "anchor", base, map[string]any{
		"anchored_id": decision.ID, "anchored_hash": strings.Repeat("a", 64), "memo": "scb1:" + strings.Repeat("a", 64) + ":" + decision.ID, "signer": gateway,
	})
	f.put(anchor.ExecutionID(decision.ID), "execution", base, map[string]any{"decision_id": decision.ID, "decision_hash": decision.Hash})
	if got := reasons(f.build(Options{}))["dec_x"]; got != ReasonAnchorNotBound {
		t.Fatalf("reason = %q", got)
	}
}

func TestAnExecutionWithoutItsOwnAnchorIsStillExported(t *testing.T) {
	f := newFixture(t)
	decision := f.put("dec_y", "decision", base, map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_y"}})
	f.quote("cg_y", "61.11")
	f.anchorOf(decision, gateway)
	f.put(anchor.ExecutionID(decision.ID), "execution", base, map[string]any{"decision_id": decision.ID, "decision_hash": decision.Hash})
	bundle := f.build(Options{})
	if len(bundle.Operations) != 1 || bundle.Operations[0].ExecutionAnchor != nil {
		t.Fatalf("bundle = %+v", bundle)
	}
}

func TestSinceAndDecisionNarrowTheExport(t *testing.T) {
	f := newFixture(t)
	f.operation("old", base)
	f.operation("new", base.Add(48*time.Hour))

	if got := f.build(Options{Since: base.Add(24 * time.Hour)}); len(got.Operations) != 1 || got.Operations[0].DecisionID != "dec_new" {
		t.Fatalf("since: %+v", got.Operations)
	}
	if got := f.build(Options{DecisionID: "dec_old"}); len(got.Operations) != 1 || got.Operations[0].DecisionID != "dec_old" || len(got.Skipped) != 0 {
		t.Fatalf("decision: %+v", got)
	}
	if got := f.build(Options{DecisionID: "dec_nothing"}); len(got.Operations) != 0 || len(got.Skipped) != 0 {
		t.Fatalf("unknown decision: %+v", got)
	}
}

func TestAnInvalidGatewayKeyIsRefused(t *testing.T) {
	f := newFixture(t)
	for _, key := range []string{"", "not a key", "0OIl"} {
		if _, err := Build(context.Background(), f.st, Options{Gateway: key}); err == nil {
			t.Fatalf("gateway %q was accepted", key)
		}
	}
}

func TestTheOutputIsStableAndNeverEmptyLists(t *testing.T) {
	f := newFixture(t)
	f.operation("a", base)
	first, err := Marshal(f.build(Options{}))
	if err != nil {
		t.Fatal(err)
	}
	second, _ := Marshal(f.build(Options{}))
	if !bytes.Equal(first, second) {
		t.Fatal("two exports of the same database differ")
	}
	empty, err := Marshal(newFixture(t).build(Options{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"operations": []`, `"skipped": []`} {
		if !strings.Contains(string(empty), field) {
			t.Fatalf("%s missing from %s", field, empty)
		}
	}
}

func TestATamperedRecordStopsTheExport(t *testing.T) {
	f := newFixture(t)
	f.operation("a", base)
	if _, err := f.st.GetEvidenceBytes(context.Background(), "dec_a"); err != nil {
		t.Fatal(err)
	}
	broken := tamperedStore{Store: f.st}
	if _, err := Build(context.Background(), broken, Options{Gateway: gateway}); err == nil {
		t.Fatal("a record that does not verify was exported")
	}
}

// tamperedStore returns decision bytes whose body was edited after hashing.
type tamperedStore struct{ *store.Store }

func (s tamperedStore) GetEvidenceBytes(ctx context.Context, id string) ([]byte, error) {
	data, err := s.Store.GetEvidenceBytes(ctx, id)
	if err != nil || !strings.HasPrefix(id, "dec_") {
		return data, err
	}
	return bytes.Replace(data, []byte("61.11"), []byte("99.99"), 1), nil
}

func (s tamperedStore) ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error) {
	return s.Store.ListEvidenceByTypeSince(ctx, typ, since)
}

// Each field of the binding is checked on its own: the others being right
// must not save a record that is wrong in one.
func TestEachFieldOfTheBindingCountsOnItsOwn(t *testing.T) {
	cases := map[string]struct {
		anchorBody    func(rec *evidence.Record, memo string) map[string]any
		executionBody func(rec *evidence.Record) map[string]any
		want          string
	}{
		"anchored_hash differs, memo right": {
			anchorBody: func(rec *evidence.Record, memo string) map[string]any {
				return map[string]any{"anchored_id": rec.ID, "anchored_hash": strings.Repeat("b", 64), "memo": memo, "signer": gateway}
			},
			want: ReasonAnchorNotBound,
		},
		"anchored_id differs": {
			anchorBody: func(rec *evidence.Record, memo string) map[string]any {
				return map[string]any{"anchored_id": "dec_other", "anchored_hash": rec.Hash, "memo": memo, "signer": gateway}
			},
			want: ReasonAnchorNotBound,
		},
		"execution names another decision": {
			executionBody: func(rec *evidence.Record) map[string]any {
				return map[string]any{"decision_id": "dec_other", "decision_hash": rec.Hash}
			},
			want: ReasonExecutionNotBound,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.quote("cg_z", "61.11")
			decision := f.put("dec_z", "decision", base, map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_z"}})
			memo, _ := anchor.MemoText(decision.Hash, decision.ID)
			anchorBody := map[string]any{"anchored_id": decision.ID, "anchored_hash": decision.Hash, "memo": memo, "signer": gateway}
			if tc.anchorBody != nil {
				anchorBody = tc.anchorBody(decision, memo)
			}
			f.put(anchor.AnchorID(decision.ID), "anchor", base, anchorBody)
			executionBody := map[string]any{"decision_id": decision.ID, "decision_hash": decision.Hash}
			if tc.executionBody != nil {
				executionBody = tc.executionBody(decision)
			}
			f.put(anchor.ExecutionID(decision.ID), "execution", base, executionBody)
			if got := reasons(f.build(Options{}))["dec_z"]; got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestARecordThatIsNotAnAnchorDoesNotCountAsOne(t *testing.T) {
	f := newFixture(t)
	f.quote("cg_t", "61.11")
	decision := f.put("dec_t", "decision", base, map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_t"}})
	memo, _ := anchor.MemoText(decision.Hash, decision.ID)
	f.put(anchor.AnchorID(decision.ID), "policy_change", base, map[string]any{"anchored_id": decision.ID, "anchored_hash": decision.Hash, "memo": memo, "signer": gateway})
	f.put(anchor.ExecutionID(decision.ID), "execution", base, map[string]any{"decision_id": decision.ID, "decision_hash": decision.Hash})
	if got := reasons(f.build(Options{}))["dec_t"]; got != ReasonAnchorNotBound {
		t.Fatalf("reason = %q", got)
	}
}

func TestAnExecutionAnchorFromAnotherKeyIsLeftOut(t *testing.T) {
	f := newFixture(t)
	f.quote("cg_e", "61.11")
	decision := f.put("dec_e", "decision", base, map[string]any{"verdict": "APPROVE", "valuation": map[string]any{"quote_call_id": "cg_e"}})
	f.anchorOf(decision, gateway)
	execution := f.put(anchor.ExecutionID(decision.ID), "execution", base, map[string]any{"decision_id": decision.ID, "decision_hash": decision.Hash})
	f.anchorOf(execution, stranger)
	bundle := f.build(Options{})
	if len(bundle.Operations) != 1 || bundle.Operations[0].ExecutionAnchor != nil {
		t.Fatalf("an execution anchor signed by another key was kept: %+v", bundle.Operations)
	}
}

// The sample bundle is the export of the sample database, so it cannot drift.
func TestTheSampleBundleIsTheExportOfTheSampleDatabase(t *testing.T) {
	data, err := os.ReadFile("../../samples/evidence.db")
	if err != nil {
		t.Skip("no sample database")
	}
	path := filepath.Join(t.TempDir(), "evidence.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	stored, err := os.ReadFile("../../samples/evidence-bundle.json")
	if err != nil {
		t.Fatal(err)
	}
	var want Bundle
	if err := json.Unmarshal(stored, &want); err != nil {
		t.Fatal(err)
	}
	got, err := Build(context.Background(), st, Options{Gateway: want.GatewayPubkey, Now: func() time.Time { return time.Time{} }})
	if err != nil {
		t.Fatal(err)
	}
	got.ExportedAt, want.ExportedAt = "", ""
	a, _ := Marshal(got)
	b, _ := Marshal(want)
	if !bytes.Equal(a, b) {
		t.Fatal("samples/evidence-bundle.json is stale: rerun cbctl export on samples/evidence.db")
	}
}
