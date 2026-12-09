package verify_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/memo"

	"circuitbreaker/internal/analyst"
	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/anchor/anchortest"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/policy"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
)

var ctx = context.Background()

const (
	destA = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	wSOL  = "So11111111111111111111111111111111111111112"
)

const policyYAML = `schema_version: 1
name: test
version: 1
limits:
  per_operation_usd: "50"
  daily_usd: "200"
assets: [SOL]
destinations: [` + destA + `]
data:
  max_age_seconds: 60
  max_future_skew_seconds: 5
authorization:
  validity_seconds: 120
`

type world struct {
	t        *testing.T
	path     string
	st       *store.Store
	chain    *anchortest.Chain
	key      solana.PrivateKey
	now      time.Time
	decision *evidence.Record
	call     coingecko.CallRecord
	call2    coingecko.CallRecord // second source (only with audit)
	polID    string
}

type opts struct {
	skipPolicy bool
	skipAnchor bool
	block      bool   // BLOCK decision from a data failure (no price)
	auditBps   int    // > 0: policy with audit at this tolerance (the real onchain response of 2026-12-08 gives 86.37 bps)
	auditErr   bool   // with audit: the second source fails (INJECTED FAILURE)
	secondUSD  string // with audit: second source price in place of the real REPLAY
	priorPol   bool   // registers a different policy first (another hash, another tolerance)
	analyst    bool   // policy requires the analyst review
	analystOut string // model output ("" = a valid review without objection)
	analystErr error  // the model call fails (INJECTED FAILURE)
}

func newWorld(t *testing.T, o opts) *world {
	t.Helper()
	w := &world{t: t, path: filepath.Join(t.TempDir(), "w.db"), chain: anchortest.New()}
	var err error
	if w.st, err = store.Open(w.path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.st.Close() })
	w.key, _ = solana.NewRandomPrivateKey()
	// Clock right after the source time of the captured real response (REPLAY).
	w.now = time.Unix(1796734503+5, 0).UTC()

	yamlDoc := policyYAML
	if o.auditBps > 0 {
		yamlDoc += fmt.Sprintf("audit:\n  max_divergence_bps: %d\n", o.auditBps)
	}
	if o.analyst {
		yamlDoc += "analyst:\n  required: true\n"
	}
	pol, err := policy.Parse([]byte(yamlDoc))
	if err != nil {
		t.Fatal(err)
	}
	w.polID = "pol_" + pol.Hash()[:16]
	if o.priorPol {
		other, err := policy.Parse([]byte(policyYAML + "audit:\n  max_divergence_bps: 1\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := policy.Register(ctx, w.st, other, "pol_prior", w.now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if !o.skipPolicy {
		if _, err := policy.Register(ctx, w.st, pol, w.polID, w.now); err != nil {
			t.Fatal(err)
		}
	}

	body, err := os.ReadFile("../market/testdata/replay_simple_token_price_2026-12-08.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	w.call = coingecko.CallRecord{ID: "cg_test_0001", Endpoint: "/simple/token_price/solana",
		Params: map[string]string{"contract_addresses": wSOL}, FetchedAt: w.now, Status: 200, Attempts: 1,
		Body: body, BodySHA256: hex.EncodeToString(sum[:]), DurationMs: 10}
	if err := w.st.RecordCall(ctx, w.call); err != nil {
		t.Fatal(err)
	}

	in := policy.Inputs{
		Intent:        policy.Intent{RequestID: "req-00000001", Agent: "agent-a", Symbol: "SOL", Amount: 500_000_000, Destination: destA},
		Asset:         market.Asset{Symbol: "SOL", Native: true, MainnetMint: wSOL, Decimals: 9},
		DailySpentUSD: new(bigRat).Rat(), Now: w.now,
	}
	if o.block {
		in.QuoteErr = errors.New("INJECTED FAILURE: Coingecko down")
	} else {
		q, err := market.ParseSimple(&w.call, wSOL)
		if err != nil {
			t.Fatal(err)
		}
		in.Quote = q
	}
	if o.auditBps > 0 && !o.block {
		if o.auditErr {
			in.Audit = &market.Audit{Err: errors.New("INJECTED FAILURE: second source down")}
		} else {
			body2, err := os.ReadFile("../market/testdata/replay_onchain_token_price_2026-12-08.json")
			if err != nil {
				t.Fatal(err)
			}
			if o.secondUSD != "" {
				body2 = []byte(`{"data":{"id":"x","type":"simple_token_price","attributes":{"token_prices":{"` + wSOL + `":"` + o.secondUSD + `"}}}}`)
			}
			sum2 := sha256.Sum256(body2)
			w.call2 = coingecko.CallRecord{ID: "cg_test_0002", Endpoint: "/onchain/simple/networks/solana/token_price/" + wSOL,
				FetchedAt: w.now, Status: 200, Attempts: 1, Body: body2, BodySHA256: hex.EncodeToString(sum2[:]), DurationMs: 10}
			if err := w.st.RecordCall(ctx, w.call2); err != nil {
				t.Fatal(err)
			}
			in.Audit = market.AuditPrice(ctx, replayGetter{&w.call2}, in.Asset, in.Quote, "")
		}
	}
	if o.analyst && !o.block {
		out := o.analystOut
		if out == "" {
			out = analystOKOutput
		}
		if d0 := pol.EvaluateBase(in); d0.Verdict == policy.Approve {
			in.Analyst = (&analyst.Analyst{Model: stubModel{out, o.analystErr}}).Review(ctx, analyst.FactsFromBody(d0.Body()))
		}
	}
	d := pol.Evaluate(in)
	if w.decision, err = d.Record("dec_agent-a_req-00000001", ""); err != nil {
		t.Fatal(err)
	}
	if err := w.st.AppendEvidence(ctx, w.decision); err != nil {
		t.Fatal(err)
	}
	if !o.skipAnchor {
		w.anchorAll()
	}
	return w
}

// analystOKOutput cites a fact that exists in the REPLAY decision.
const analystOKOutput = `{"verdict":"NO_OBJECTION","findings":[{"evidence_id":"cg_test_0001","field":"price_usd","value":"59.97","note":"price looks normal"}],"summary":"nothing to object"}`

type stubModel struct {
	out string
	err error
}

func (stubModel) Name() string { return "stub-model" }
func (s stubModel) Complete(context.Context, string, string) (string, error) {
	return s.out, s.err
}

// replayGetter always returns the same recorded response (REPLAY).
type replayGetter struct{ rec *coingecko.CallRecord }

func (g replayGetter) Get(context.Context, string, map[string]string) (*coingecko.CallRecord, error) {
	return g.rec, nil
}

func (w *world) svc() *anchor.Service {
	return &anchor.Service{Chain: w.chain, Signer: w.key, Ledger: w.st, Now: func() time.Time { return w.now },
		Sleep: func(context.Context, time.Duration) error { return nil }}
}

func (w *world) anchorAll() {
	w.t.Helper()
	if _, err := w.svc().AnchorPending(ctx); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) online() verify.Options {
	return verify.Options{Chain: w.chain, Signer: w.key.PublicKey()}
}
func (w *world) offline() verify.Options { return verify.Options{Signer: w.key.PublicKey()} }

func (w *world) verify(id string, o verify.Options) verify.Report {
	return verify.Verify(ctx, w.st, id, o)
}

// attacker opens a second connection: it is the attacker with access to the file.
func (w *world) attacker() *sql.DB {
	w.t.Helper()
	db, err := sql.Open("sqlite", "file:"+w.path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { db.Close() })
	for _, tr := range []string{"evidence_no_update", "api_calls_no_update", "evidence_no_delete", "api_calls_no_delete"} {
		if _, err := db.Exec("DROP TRIGGER IF EXISTS " + tr); err != nil {
			w.t.Fatal(err)
		}
	}
	return db
}

// rewrite alters the body of a record and REDOES the hash (the clever attacker).
func (w *world) rewrite(id string, mutate func(body map[string]any)) {
	w.t.Helper()
	data, err := w.st.GetEvidenceBytes(ctx, id)
	if err != nil {
		w.t.Fatal(err)
	}
	rec, err := evidence.Parse(data)
	if err != nil {
		w.t.Fatal(err)
	}
	mutate(rec.Body)
	if err := rec.Seal(); err != nil {
		w.t.Fatal(err)
	}
	out, err := rec.MarshalCanonical()
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.attacker().Exec(`UPDATE evidence SET record = ?, hash = ? WHERE id = ?`, out, rec.Hash, id); err != nil {
		w.t.Fatal(err)
	}
}

func status(r verify.Report, name string) verify.Status {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return "absent"
}

func dump(r verify.Report) string {
	var b strings.Builder
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "\n  [%s] %s: %s", c.Status, c.Name, c.Detail)
	}
	return b.String()
}

func expect(t *testing.T, r verify.Report, want verify.Verdict, fails ...string) {
	t.Helper()
	if got := r.Verdict(); got != want {
		t.Errorf("verdict %s, expected %s%s", got, want, dump(r))
	}
	for _, name := range fails {
		if s := status(r, name); s != verify.Fail {
			t.Errorf("check %s: %s, expected FAIL%s", name, s, dump(r))
		}
	}
}

// ---------- happy path ----------

func TestIntactDecisionVerifiesEndToEnd(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	for _, name := range []string{"record_hash", "verdict_consistent", "policy_registered", "quote_raw", "quote_matches_raw",
		"value_recomputed", "anchor_record", "anchor_binds_record", "anchor_signer", "chain_tx_succeeded", "chain_signature_valid",
		"chain_signer", "chain_memo", "chain_slot"} {
		if s := status(r, name); s != verify.OK {
			t.Errorf("%s: %s%s", name, s, dump(r))
		}
	}
	t.Log(dump(r))
}

func TestOfflineDoesNotPromiseWhatItDidNotCheck(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.VerifiedOffline)
	for _, n := range []string{"chain_tx_succeeded", "chain_signature_valid", "chain_signer", "chain_memo", "chain_slot"} {
		if status(r, n) != verify.Skip {
			t.Errorf("%s should be SKIP offline", n)
		}
	}
}

func TestPolicyChangeAlsoVerifies(t *testing.T) {
	w := newWorld(t, opts{})
	expect(t, w.verify(w.polID, w.online()), verify.Verified)
}

func TestDecisionBlockedByDataFailureVerifies(t *testing.T) {
	w := newWorld(t, opts{block: true})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Verified)
	if status(r, "quote_raw") != verify.NA || status(r, "value_recomputed") != "absent" {
		t.Errorf("without a price, the price checks do not apply%s", dump(r))
	}
}

func TestAnchorRecordOnlyVerifiesTheHash(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(anchor.AnchorID(w.decision.ID), w.online())
	expect(t, r, verify.Verified)
	if len(r.Checks) != 1 {
		t.Errorf("expected only record_hash:%s", dump(r))
	}
}

// ---------- absences ----------

func TestNotAnchoredIsIncomplete(t *testing.T) {
	w := newWorld(t, opts{skipAnchor: true})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Incomplete)
	if status(r, "anchor_record") != verify.Missing || status(r, "quote_matches_raw") != verify.OK {
		t.Errorf("%s", dump(r))
	}
}

func TestMissingRecordFails(t *testing.T) {
	w := newWorld(t, opts{})
	expect(t, w.verify("dec_does_not_exist_01", w.online()), verify.Failed, "record_exists")
}

// ---------- S5: tampering detected ----------

func TestTamperedBytesWithoutRedoingTheHash(t *testing.T) {
	w := newWorld(t, opts{})
	if _, err := w.attacker().Exec(`UPDATE evidence SET record = replace(record, '29.985', '2.985') WHERE id = ?`, w.decision.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "record_hash")
}

func TestAttackerRedoesTheHashAndChangesTheValue(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["valuation"].(map[string]any)["value_usd"] = "1.000000"
	})
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.Failed, "anchor_binds_record", "value_recomputed")
	if status(r, "record_hash") != verify.OK {
		t.Error("the redone hash closes; what gives it away is the anchor and the recomputation")
	}
}

func TestAttackerRedoesTheHashAndChangesThePrice(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		v := b["valuation"].(map[string]any)
		v["price_usd"] = "1"
		v["value_usd"] = "0.500000" // consistent with the fake price
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "quote_matches_raw", "anchor_binds_record")
}

func TestAttackerChangesTheDestinationAndRedoesTheHash(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["intent"].(map[string]any)["destination"] = "11111111111111111111111111111111"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "anchor_binds_record")
}

func TestForgedVerdictWithoutConsistency(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["verdict"] = "BLOCK" // says BLOCK but without a reason and with a validity
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "verdict_consistent", "anchor_binds_record")
}

// The complete attack: changes the decision, redoes the hash AND forges the
// anchor record to match. Offline this passes (the honest limit of offline
// mode); online the Memo on the network still has the old hash and the attack
// fails.
func TestCompleteAttackOnlyFailsWhenQueryingTheNetwork(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["intent"].(map[string]any)["destination"] = "11111111111111111111111111111111"
	})
	forged, _ := w.st.GetEvidenceBytes(ctx, w.decision.ID)
	rec, _ := evidence.Parse(forged)
	w.rewrite(anchor.AnchorID(w.decision.ID), func(b map[string]any) {
		b["anchored_hash"] = rec.Hash
		b["memo"] = "scb1:" + rec.Hash + ":" + rec.ID
	})
	off := w.verify(w.decision.ID, w.offline())
	if off.Verdict() != verify.VerifiedOffline {
		t.Errorf("documented: offline does not catch the complete attack; verdict %s%s", off.Verdict(), dump(off))
	}
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_memo")
}

func TestTamperedRawBody(t *testing.T) {
	w := newWorld(t, opts{})
	if _, err := w.attacker().Exec(`UPDATE api_calls SET body = replace(body, x'35392e3937', x'31302e3030') WHERE id = ?`, w.call.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "quote_raw")
}

func TestRawBodySwappedWithRedoneHash(t *testing.T) {
	w := newWorld(t, opts{})
	fake := []byte(strings.Replace(string(w.call.Body), `"usd":59.97`, `"usd":10.00`, 1))
	sum := sha256.Sum256(fake)
	if _, err := w.attacker().Exec(`UPDATE api_calls SET body = ?, body_sha256 = ? WHERE id = ?`, fake, hex.EncodeToString(sum[:]), w.call.ID); err != nil {
		t.Fatal(err)
	}
	r := w.verify(w.decision.ID, w.offline())
	expect(t, r, verify.Failed, "quote_matches_raw")
	if status(r, "quote_raw") != verify.OK {
		t.Error("with the hash redone the raw body closes; it is the recorded price that does not match")
	}
}

func TestDeletedRawCallFails(t *testing.T) {
	w := newWorld(t, opts{})
	if _, err := w.attacker().Exec(`DELETE FROM api_calls WHERE id = ?`, w.call.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "quote_raw")
}

func TestNeverRegisteredPolicyFails(t *testing.T) {
	w := newWorld(t, opts{skipPolicy: true})
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "policy_registered")
}

func TestTamperedAnchorRecord(t *testing.T) {
	w := newWorld(t, opts{})
	if _, err := w.attacker().Exec(`UPDATE evidence SET record = replace(record, 'finalized', 'processed') WHERE id = ?`, anchor.AnchorID(w.decision.ID)); err != nil {
		t.Fatal(err)
	}
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "anchor_record")
}

// ---------- tampering on the network / forged anchor ----------

func forgeAnchor(w *world, mutate func(b map[string]any)) {
	w.rewrite(anchor.AnchorID(w.decision.ID), mutate)
}

func TestAnchorCitesATransactionThatDoesNotExist(t *testing.T) {
	w := newWorld(t, opts{})
	forgeAnchor(w, func(b map[string]any) { b["signature"] = solana.Signature{1, 2, 3}.String() })
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_tx_succeeded")
}

func TestAnchorOfAnotherRecordDoesNotWork(t *testing.T) {
	w := newWorld(t, opts{})
	// Legitimate anchor of ANOTHER record: the attacker reuses its signature.
	other, _ := evidence.New("dec_other_req-00000009", "decision", w.now, "", map[string]any{"x": int64(1)})
	if err := w.st.AppendEvidence(ctx, other); err != nil {
		t.Fatal(err)
	}
	oa, err := w.svc().AnchorRecord(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	forgeAnchor(w, func(b map[string]any) { b["signature"] = oa.Body["signature"] })
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Failed, "chain_memo")
	if status(r, "chain_signature_valid") != verify.OK {
		t.Error("the signature of the other transaction is valid; what fails is the memo text")
	}
}

func TestDifferentExpectedKeyFails(t *testing.T) {
	w := newWorld(t, opts{})
	other, _ := solana.NewRandomPrivateKey()
	r := w.verify(w.decision.ID, verify.Options{Chain: w.chain, Signer: other.PublicKey()})
	expect(t, r, verify.Failed, "anchor_signer", "chain_signer")
}

func TestOnlineWithoutExpectedKeyDoesNotVerify(t *testing.T) {
	w := newWorld(t, opts{})
	expect(t, w.verify(w.decision.ID, verify.Options{Chain: w.chain}), verify.Failed, "chain_signer")
}

func TestTransactionFailedOnTheNetwork(t *testing.T) {
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	w.chain.Tamper(sig, func(i *anchor.TxInfo) { i.Err = "InstructionError" })
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_tx_succeeded")
}

func (w *world) anchorBody(id string) map[string]any {
	rec, err := w.st.GetEvidence(ctx, anchor.AnchorID(id))
	if err != nil {
		w.t.Fatal(err)
	}
	return rec.Body
}

func TestTamperedMemoOnTheNetworkInvalidatesTheSignature(t *testing.T) {
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	w.chain.Tamper(sig, func(i *anchor.TxInfo) {
		i.Tx.Message.Instructions[0].Data = []byte("scb1:" + strings.Repeat("0", 64) + ":dec_agent-a_req-00000001")
	})
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_signature_valid", "chain_memo")
}

func TestTransactionNotSignedByTheKey(t *testing.T) {
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	w.chain.Tamper(sig, func(i *anchor.TxInfo) { i.Tx.Signatures[0] = solana.Signature{9, 9} })
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_signature_valid")
}

func TestDivergentSlotFails(t *testing.T) {
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	w.chain.Tamper(sig, func(i *anchor.TxInfo) { i.Slot += 5 })
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_slot")
}

func TestNetworkDownIsIncompleteNotApproved(t *testing.T) {
	w := newWorld(t, opts{})
	w.chain.TxError = errors.New("INJECTED FAILURE: network down")
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Incomplete)
	if status(r, "chain_tx_succeeded") != verify.Missing {
		t.Errorf("%s", dump(r))
	}
}

func TestMemoOnTheNetworkOnlyCountsWithTheMemoProgram(t *testing.T) {
	// A transaction of the right kind, with the right text, but on ANOTHER program does not count.
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	w.chain.Tamper(sig, func(i *anchor.TxInfo) {
		keys := i.Tx.Message.AccountKeys
		for n := range keys {
			if keys[n].Equals(memo.ProgramID) {
				keys[n] = solana.SystemProgramID
			}
		}
	})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Failed, "chain_memo")
}

func TestNetworkReturningAnEmptyTransactionDoesNotPanic(t *testing.T) {
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	w.chain.Tamper(sig, func(i *anchor.TxInfo) { i.Tx = nil })
	expect(t, w.verify(w.decision.ID, w.online()), verify.Failed, "chain_tx_succeeded")
}

// ---------- gaps found by mutation ----------

// Each anchor field is checked on its own: the anchor record re-sealed with
// ONE divergent field must fail.
func TestAnchorWithOneDivergentField(t *testing.T) {
	cases := map[string]func(b map[string]any){
		"anchored_hash": func(b map[string]any) { b["anchored_hash"] = strings.Repeat("0", 64) },
		"anchored_id":   func(b map[string]any) { b["anchored_id"] = "dec_other" },
		"memo":          func(b map[string]any) { b["memo"] = "scb1:" + strings.Repeat("0", 64) + ":dec_agent-a_req-00000001" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, opts{})
			forgeAnchor(w, mut)
			expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "anchor_binds_record")
		})
	}
}

// The network returns a VALID transaction, from the gateway, with the right
// memo, but which is not the one with the cited signature: only the check of
// the cited signature catches it.
func TestNetworkReturnsAnotherValidTransaction(t *testing.T) {
	w := newWorld(t, opts{})
	sig := solana.MustSignatureFromBase58(w.anchorBody(w.decision.ID)["signature"].(string))
	text, err := anchor.MemoText(w.decision.Hash, w.decision.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.chain.Tamper(sig, func(i *anchor.TxInfo) {
		tx, err := solana.NewTransaction([]solana.Instruction{memo.NewMemoInstruction([]byte(text), w.key.PublicKey()).Build()},
			solana.Hash{7}, solana.TransactionPayer(w.key.PublicKey()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Sign(func(pk solana.PublicKey) *solana.PrivateKey { return &w.key }); err != nil {
			t.Fatal(err)
		}
		i.Tx = tx
	})
	r := w.verify(w.decision.ID, w.online())
	expect(t, r, verify.Failed, "chain_signature_valid")
	if status(r, "chain_memo") != verify.OK || status(r, "chain_signer") != verify.OK {
		t.Errorf("the substitute transaction is valid; only the cited signature does not match%s", dump(r))
	}
}

func TestTamperedSourceTime(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) {
		b["valuation"].(map[string]any)["source_time"] = "2026-12-08T11:00:00.000Z"
	})
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "quote_matches_raw")
}

func TestVerdictStructure(t *testing.T) {
	approve := map[string]func(b map[string]any){
		"APPROVE with a refusal reason": func(b map[string]any) { b["reasons"] = []any{"LIMIT_DAILY_EXCEEDED"} },
		"APPROVE without a validity":    func(b map[string]any) { delete(b, "expires_at") },
		"APPROVE without a valuation":   func(b map[string]any) { delete(b, "valuation") },
	}
	for name, mut := range approve {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, opts{})
			w.rewrite(w.decision.ID, mut)
			expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "verdict_consistent")
		})
	}
	block := map[string]func(b map[string]any){
		"BLOCK without a reason": func(b map[string]any) { b["reasons"] = []any{} },
		"BLOCK with a validity":  func(b map[string]any) { b["expires_at"] = "2026-12-08T12:02:00.000Z" },
		"BLOCK becomes APPROVE":  func(b map[string]any) { b["verdict"] = "APPROVE" },
		"invented verdict":       func(b map[string]any) { b["verdict"] = "MAYBE" },
	}
	for name, mut := range block {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, opts{block: true})
			w.rewrite(w.decision.ID, mut)
			expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "verdict_consistent")
		})
	}
}

// An empty policy hash can never "match" an equally empty policy_change.
func TestPolicyWithoutHashDoesNotMatchPolicyWithoutHash(t *testing.T) {
	w := newWorld(t, opts{})
	w.rewrite(w.decision.ID, func(b map[string]any) { b["policy"].(map[string]any)["hash"] = "" })
	w.rewrite(w.polID, func(b map[string]any) { b["policy"].(map[string]any)["hash"] = "" })
	expect(t, w.verify(w.decision.ID, w.offline()), verify.Failed, "policy_registered")
}

// ---------- aggregation ----------

func TestVerdictAggregates(t *testing.T) {
	mk := func(sts ...verify.Status) verify.Report {
		var r verify.Report
		for _, s := range sts {
			r.Checks = append(r.Checks, verify.Check{Name: "x", Status: s})
		}
		return r
	}
	cases := []struct {
		r    verify.Report
		want verify.Verdict
	}{
		{mk(verify.OK, verify.OK, verify.NA), verify.Verified},
		{mk(verify.OK, verify.Skip), verify.VerifiedOffline},
		{mk(verify.OK, verify.Missing), verify.Incomplete},
		{mk(verify.Skip, verify.Missing), verify.Incomplete},
		{mk(verify.OK, verify.Fail, verify.Missing, verify.Skip), verify.Failed},
		{mk(), verify.Verified},
	}
	for i, c := range cases {
		if got := c.r.Verdict(); got != c.want {
			t.Errorf("case %d: %s, expected %s", i, got, c.want)
		}
	}
}
