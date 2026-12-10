package verify_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/system"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/verify"
)

// execute puts a real signed transfer on the fake network and records it, the
// way the executor does. mutRec changes the record before it is stored.
func (w *world) execute(lamports uint64, to string, mutRec func(map[string]any)) solana.PublicKey {
	w.t.Helper()
	key := solana.NewWallet().PrivateKey
	dst := solana.MustPublicKeyFromBase58(to)
	bh, _ := w.chain.LatestBlockhash(ctx)
	tx, err := solana.NewTransaction([]solana.Instruction{system.NewTransferInstruction(lamports, key.PublicKey(), dst).Build()},
		bh, solana.TransactionPayer(key.PublicKey()))
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := tx.Sign(func(solana.PublicKey) *solana.PrivateKey { return &key }); err != nil {
		w.t.Fatal(err)
	}
	sig, err := w.chain.Send(ctx, tx)
	if err != nil {
		w.t.Fatal(err)
	}
	intent := w.decision.Body["intent"].(map[string]any)
	body := map[string]any{
		"decision_id": w.decision.ID, "decision_hash": w.decision.Hash, "status": "CONFIRMED",
		"signature": sig.String(), "slot": int64(1), "from": key.PublicKey().String(),
		"destination": intent["destination"], "lamports": intent["amount_base_units"], "cluster": "devnet",
	}
	if mutRec != nil {
		mutRec(body)
	}
	rec, err := evidence.New(anchor.ExecutionID(w.decision.ID), anchor.TypeExecution, w.now, "", body)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.st.AppendEvidence(ctx, rec); err != nil {
		w.t.Fatal(err)
	}
	return key.PublicKey()
}

func (w *world) intent() (uint64, string) {
	w.t.Helper()
	in := w.decision.Body["intent"].(map[string]any)
	n, err := strconv.ParseUint(fmt.Sprint(in["amount_base_units"]), 10, 64)
	if err != nil {
		w.t.Fatal(err)
	}
	return n, in["destination"].(string)
}

// The block time of the transfer is the decision instant, as on a real network.
func execWorld(t *testing.T, o opts) *world {
	w := newWorld(t, o)
	at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(w.decision.Body["decided_at"]))
	if err != nil {
		w.t.Fatal(err)
	}
	w.chain.Now = func() time.Time { return at.Add(5 * time.Second) }
	return w
}

func TestExecutionVerifies(t *testing.T) {
	w := execWorld(t, opts{})
	n, to := w.intent()
	from := w.execute(n, to, nil)
	o := w.online()
	o.Executor = from
	r := w.verify(w.decision.ID, o)
	if status(r, "execution_record") != verify.OK || status(r, "execution_chain") != verify.OK {
		t.Fatal(dump(r))
	}
}

func TestExecutionRecordTampering(t *testing.T) {
	cases := map[string]func(map[string]any){
		"another recipient": func(b map[string]any) { b["destination"] = "11111111111111111111111111111112" },
		"another amount":    func(b map[string]any) { b["lamports"] = int64(1) },
		"another decision":  func(b map[string]any) { b["decision_hash"] = "0000" },
		"another id":        func(b map[string]any) { b["decision_id"] = "dec_x" },
		"unknown status":    func(b map[string]any) { b["status"] = "MAYBE" },
		"bad signature":     func(b map[string]any) { b["signature"] = "x" },
	}
	for name, mut := range cases {
		w := execWorld(t, opts{})
		n, to := w.intent()
		w.execute(n, to, mut)
		r := w.verify(w.decision.ID, w.online())
		if r.Verdict() != verify.Failed || status(r, "execution_record") != verify.Fail {
			t.Errorf("%s: %s", name, dump(r))
		}
	}
}

func TestExecutionOnChainMismatch(t *testing.T) {
	cases := map[string]struct {
		lamports uint64 // added to the real transfer
		mut      func(map[string]any)
	}{
		"the network moved another amount":    {lamports: 1},
		"signature the network does not know": {mut: func(b map[string]any) { b["signature"] = solana.Signature{1}.String() }},
		"claims another sender":               {mut: func(b map[string]any) { b["from"] = solana.NewWallet().PublicKey().String() }},
		"says FAILED, network says success":   {mut: func(b map[string]any) { b["status"] = "FAILED" }},
	}
	for name, c := range cases {
		w := execWorld(t, opts{})
		n, to := w.intent()
		w.execute(n+c.lamports, to, c.mut)
		r := w.verify(w.decision.ID, w.online())
		if r.Verdict() != verify.Failed || status(r, "execution_chain") != verify.Fail {
			t.Errorf("%s: %s", name, dump(r))
		}
	}
}

func TestTransferRecordedForABlockedDecision(t *testing.T) {
	w := execWorld(t, opts{block: true})
	n, to := w.intent()
	w.execute(n, to, nil)
	r := w.verify(w.decision.ID, w.online())
	if status(r, "execution_record") != verify.Fail {
		t.Error(dump(r))
	}
}

func TestExecutionOutsideTheApprovalWindow(t *testing.T) {
	w := execWorld(t, opts{})
	late := w.now.Add(24 * time.Hour)
	w.chain.Now = func() time.Time { return late }
	n, to := w.intent()
	w.execute(n, to, nil)
	r := w.verify(w.decision.ID, w.online())
	if status(r, "execution_chain") != verify.Fail {
		t.Error(dump(r))
	}
}

func TestWithoutExecutionTheCheckDoesNotApply(t *testing.T) {
	w := newWorld(t, opts{})
	r := w.verify(w.decision.ID, w.online())
	if status(r, "execution_record") != verify.NA || status(r, "execution_chain") != "absent" {
		t.Error(dump(r))
	}
}
