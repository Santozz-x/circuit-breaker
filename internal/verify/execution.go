package verify

import (
	"context"
	"errors"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

// blockSkew is the tolerance between the network clock and ours.
const blockSkew = 60 * time.Second

// checkExecution checks the transfer recorded for a decision, if there is one:
//   - only an APPROVE can have one, bound to the hash of this exact record;
//   - recipient and amount are the ones in the decision;
//   - on the network, the signature is one SOL transfer of exactly that, from
//     the sender in the record, inside the validity window.
func (r *run) checkExecution(ctx context.Context, st Store, rec *evidence.Record, opt Options) {
	data, err := st.GetEvidenceBytes(ctx, anchor.ExecutionID(rec.ID))
	if errors.Is(err, store.ErrNotFound) {
		r.add("execution_record", NA, "no transfer recorded for this decision")
		return
	}
	if err != nil {
		r.add("execution_record", Missing, "failed to read the execution record: %v", err)
		return
	}
	exe, err := evidence.ParseAndVerify(data)
	if err != nil {
		r.add("execution_record", Fail, "invalid or tampered execution record: %v", err)
		return
	}
	e, b := exe.Body, rec.Body
	in := m(b["intent"])
	status := str(e["status"])
	want, okW := asInt64(in["amount_base_units"])
	got, okG := asInt64(e["lamports"])
	switch {
	case exe.Type != anchor.TypeExecution || str(e["decision_id"]) != rec.ID || str(e["decision_hash"]) != rec.Hash:
		r.add("execution_record", Fail, "the execution record is not bound to this decision")
		return
	case str(b["verdict"]) != "APPROVE":
		r.add("execution_record", Fail, "a transfer was recorded for a decision that is not APPROVE")
		return
	case str(e["destination"]) != str(in["destination"]) || !okW || !okG || want != got || want <= 0:
		r.add("execution_record", Fail, "recipient or amount differ from the decision")
		return
	case status != "CONFIRMED" && status != "FAILED":
		r.add("execution_record", Fail, "unknown execution status %q", status)
		return
	}
	from, err1 := solana.PublicKeyFromBase58(str(e["from"]))
	to, err2 := solana.PublicKeyFromBase58(str(e["destination"]))
	sig, err3 := solana.SignatureFromBase58(str(e["signature"]))
	if err1 != nil || err2 != nil || err3 != nil {
		r.add("execution_record", Fail, "sender, recipient or signature unreadable")
		return
	}
	if !opt.Executor.IsZero() && !from.Equals(opt.Executor) {
		r.add("execution_record", Fail, "sent from %s, which is not the configured executor", from)
		return
	}
	r.add("execution_record", OK, "%s, %d lamports to %s", status, want, to)

	if opt.Chain == nil {
		r.add("execution_chain", Skip, "offline mode: the transfer was not checked on the network")
		return
	}
	info, err := opt.Chain.Transaction(ctx, sig)
	switch {
	case errors.Is(err, anchor.ErrTxNotFound):
		r.add("execution_chain", Fail, "the network does not know the recorded signature %s", sig)
		return
	case err != nil:
		r.add("execution_chain", Missing, "could not read the transaction: %v", err)
		return
	}
	if len(info.Tx.Signatures) == 0 || info.Tx.Signatures[0] != sig {
		r.add("execution_chain", Fail, "the network returned another transaction")
		return
	}
	if err := anchor.CheckTransfer(info.Tx, from, to, uint64(want)); err != nil {
		r.add("execution_chain", Fail, "%v", err)
		return
	}
	if (status == "CONFIRMED") != (info.Err == nil) {
		r.add("execution_chain", Fail, "the record says %s, the network says error=%v", status, info.Err)
		return
	}
	if info.BlockTime != nil {
		start, err1 := time.Parse(time.RFC3339Nano, str(b["decided_at"]))
		end, err2 := time.Parse(time.RFC3339Nano, str(b["expires_at"]))
		if err1 != nil || err2 != nil || info.BlockTime.Before(start.Add(-blockSkew)) || info.BlockTime.After(end.Add(blockSkew)) {
			r.add("execution_chain", Fail, "the transfer landed at %s, outside the approval window", info.BlockTime.UTC().Format(time.RFC3339))
			return
		}
	}
	r.add("execution_chain", OK, "signature %s confirmed in slot %d with exactly this transfer", sig, info.Slot)
}
