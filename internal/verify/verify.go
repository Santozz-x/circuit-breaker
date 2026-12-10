// Package verify checks a decision end to end, without trusting whoever
// stored it: the record hash, the raw Coingecko body, the numbers recomputed
// from it, the registered policy and the anchor on Solana (cryptographic
// signature included).
package verify

import (
	"context"
	"errors"
	"fmt"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/memo"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

// Status of a check.
type Status string

const (
	OK      Status = "OK"
	Fail    Status = "FAIL"
	Missing Status = "MISSING" // an artifact is missing or the network did not answer
	Skip    Status = "SKIP"    // skipped on purpose (offline mode)
	NA      Status = "N/A"     // does not apply to this record type
)

// Check is a check with its reason as text.
type Check struct {
	Name   string
	Status Status
	Detail string
}

// Verdict is the overall result.
type Verdict string

const (
	Verified        Verdict = "VERIFIED"
	VerifiedOffline Verdict = "VERIFIED_OFFLINE"
	Incomplete      Verdict = "INCOMPLETE"
	Failed          Verdict = "FAILED"
)

// Report is the result of verifying a record.
type Report struct {
	ID     string
	Checks []Check
}

// Verdict summarizes: any FAIL fails; a missing artifact makes it incomplete;
// only skipped by choice (offline) is VERIFIED_OFFLINE; otherwise VERIFIED.
func (r Report) Verdict() Verdict {
	v := Verified
	for _, c := range r.Checks {
		switch c.Status {
		case Fail:
			return Failed
		case Missing:
			v = Incomplete
		case Skip:
			if v == Verified {
				v = VerifiedOffline
			}
		}
	}
	return v
}

// Store is what the verification reads from storage.
type Store interface {
	GetEvidenceBytes(ctx context.Context, id string) ([]byte, error)
	GetCall(ctx context.Context, id string) (*coingecko.CallRecord, error)
	ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error)
}

// Options: a nil Chain means offline. Signer is the public key that MUST have
// signed the anchor (it comes from configuration, never from the record itself).
type Options struct {
	Chain  anchor.Chain
	Signer solana.PublicKey
	// Executor, when set, is the only wallet allowed to have sent the transfer.
	Executor solana.PublicKey
}

type run struct {
	rep *Report
}

func (r *run) add(name string, st Status, format string, a ...any) {
	r.rep.Checks = append(r.rep.Checks, Check{name, st, fmt.Sprintf(format, a...)})
}

// Verify checks the record `id`.
func Verify(ctx context.Context, st Store, id string, opt Options) Report {
	rep := Report{ID: id}
	r := &run{rep: &rep}

	data, err := st.GetEvidenceBytes(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			r.add("record_exists", Fail, "there is no record with id %q", id)
		} else {
			r.add("record_exists", Missing, "failed to read the record: %v", err)
		}
		return rep
	}
	rec, err := evidence.Parse(data)
	if err != nil {
		r.add("record_hash", Fail, "invalid record or outside the canonical form: %v", err)
		return rep
	}
	if err := rec.Verify(); err != nil {
		r.add("record_hash", Fail, "the stored hash is not the hash of the content (tampered record)")
		return rep
	}
	r.add("record_hash", OK, "sha256 %s", rec.Hash)

	if rec.Type == "decision" {
		r.checkDecision(ctx, st, rec)
		r.checkAudit(ctx, st, rec)
		r.checkBreaker(ctx, st, rec)
		r.checkAnalyst(ctx, st, rec)
		r.checkExecution(ctx, st, rec, opt)
	}
	if rec.Type == "decision" || rec.Type == "policy_change" || rec.Type == anchor.TypeExecution || rec.Type == breaker.TypeTransition {
		r.checkAnchor(ctx, st, rec, opt)
	}
	return rep
}

func m(v any) map[string]any { x, _ := v.(map[string]any); return x }
func str(v any) string       { s, _ := v.(string); return s }

func (r *run) checkDecision(ctx context.Context, st Store, rec *evidence.Record) {
	b := rec.Body
	verdict := str(b["verdict"])
	reasons, _ := b["reasons"].([]any)
	val := m(b["valuation"])

	// Structure: APPROVE has no refusal reason and has a validity and a value; BLOCK has a reason and no validity.
	switch verdict {
	case "APPROVE":
		if len(reasons) != 0 || b["expires_at"] == nil || val == nil || str(val["value_usd"]) == "" {
			r.add("verdict_consistent", Fail, "APPROVE with refusal reasons, without a validity or without a valuation")
		} else {
			r.add("verdict_consistent", OK, "APPROVE without reasons, with a validity and a value")
		}
	case "BLOCK":
		if len(reasons) == 0 || b["expires_at"] != nil {
			r.add("verdict_consistent", Fail, "BLOCK without a reason or with a validity")
		} else {
			r.add("verdict_consistent", OK, "BLOCK with %d reason(s) and no validity", len(reasons))
		}
	default:
		r.add("verdict_consistent", Fail, "unknown verdict")
	}

	// Policy: the decision only counts under a policy that was registered.
	pol := m(b["policy"])
	found := false
	if recs, err := st.ListEvidenceByTypeSince(ctx, "policy_change", time.Time{}); err != nil {
		r.add("policy_registered", Missing, "failed to list policies: %v", err)
	} else {
		for _, pc := range recs {
			if str(m(pc.Body["policy"])["hash"]) == str(pol["hash"]) && str(pol["hash"]) != "" {
				found = true
			}
		}
		if found {
			r.add("policy_registered", OK, "policy %s v%v hash %.12s registered", str(pol["name"]), pol["version"], str(pol["hash"]))
		} else {
			r.add("policy_registered", Fail, "decision under a policy that was never registered")
		}
	}

	callID := str(val["quote_call_id"])
	if val == nil || callID == "" {
		r.add("quote_raw", NA, "decision without a price (data failure or asset without coverage)")
		return
	}
	call, err := st.GetCall(ctx, callID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		r.add("quote_raw", Fail, "the decision points to call %s, which is not stored", callID)
		return
	case err != nil:
		r.add("quote_raw", Fail, "raw body of call %s does not match the stored hash: %v", callID, err)
		return
	}
	r.add("quote_raw", OK, "call %s: HTTP %d, %d bytes, sha256 %.12s", call.ID, call.Status, len(call.Body), call.BodySHA256)

	asset := m(b["asset"])
	q, err := market.ParseSimple(call, str(asset["mainnet_mint"]))
	if err != nil {
		r.add("quote_matches_raw", Fail, "the raw body does not produce the recorded price: %v", err)
		return
	}
	switch {
	case q.PriceUSD != str(val["price_usd"]):
		r.add("quote_matches_raw", Fail, "recorded price %q, but the raw body says %q", str(val["price_usd"]), q.PriceUSD)
	case q.SourceTime != nil && q.SourceTime.UTC().Format(timeLayout) != str(val["source_time"]):
		r.add("quote_matches_raw", Fail, "recorded source time %q, raw body says %s", str(val["source_time"]), q.SourceTime.UTC().Format(timeLayout))
	default:
		r.add("quote_matches_raw", OK, "price %s USD and source time match the raw body", q.PriceUSD)
	}

	if verdict == "APPROVE" || str(val["value_usd"]) != "" {
		in := m(b["intent"])
		amt, _ := in["amount_base_units"].(interface{ Int64() (int64, error) })
		dec, _ := asset["decimals"].(interface{ Int64() (int64, error) })
		if amt == nil || dec == nil {
			r.add("value_recomputed", Fail, "amount or decimals missing")
			return
		}
		a, e1 := amt.Int64()
		d, e2 := dec.Int64()
		if e1 != nil || e2 != nil || a < 0 {
			r.add("value_recomputed", Fail, "amount or decimals invalid")
			return
		}
		v, err := market.USDValue(uint64(a), int(d), q.PriceUSD)
		if err != nil {
			r.add("value_recomputed", Fail, "could not recompute: %v", err)
			return
		}
		if got := market.FormatUSD(v, 6); got != str(val["value_usd"]) {
			r.add("value_recomputed", Fail, "recorded value %s USD, recomputed %s USD", str(val["value_usd"]), got)
		} else {
			r.add("value_recomputed", OK, "%d units x %s = %s USD", a, q.PriceUSD, got)
		}
	}
}

const timeLayout = "2006-01-02T15:04:05.000Z"

func (r *run) checkAnchor(ctx context.Context, st Store, rec *evidence.Record, opt Options) {
	data, err := st.GetEvidenceBytes(ctx, anchor.AnchorID(rec.ID))
	if errors.Is(err, store.ErrNotFound) {
		r.add("anchor_record", Missing, "record not yet anchored on Solana")
		return
	}
	if err != nil {
		r.add("anchor_record", Missing, "failed to read the anchor: %v", err)
		return
	}
	anc, err := evidence.ParseAndVerify(data)
	if err != nil {
		r.add("anchor_record", Fail, "invalid or tampered anchor record: %v", err)
		return
	}
	r.add("anchor_record", OK, "anchor %s", anc.ID)

	want, err := anchor.MemoText(rec.Hash, rec.ID)
	switch {
	case err != nil:
		r.add("anchor_binds_record", Fail, "there is no valid memo for this record: %v", err)
		return
	case str(anc.Body["anchored_hash"]) != rec.Hash || str(anc.Body["anchored_id"]) != rec.ID || str(anc.Body["memo"]) != want:
		r.add("anchor_binds_record", Fail, "the record changed after being anchored: the anchor points to another hash")
		return
	default:
		r.add("anchor_binds_record", OK, "memo %s", want)
	}

	if opt.Signer.IsZero() {
		r.add("anchor_signer", Skip, "expected gateway key not provided")
	} else if str(anc.Body["signer"]) != opt.Signer.String() {
		r.add("anchor_signer", Fail, "the anchor says it was signed by a key other than the expected one")
	} else {
		r.add("anchor_signer", OK, "expected signer %s", opt.Signer)
	}

	if opt.Chain == nil {
		for _, n := range []string{"chain_tx_succeeded", "chain_signature_valid", "chain_signer", "chain_memo", "chain_slot"} {
			r.add(n, Skip, "offline mode")
		}
		return
	}
	if opt.Signer.IsZero() {
		r.add("chain_signer", Fail, "to check the network the expected gateway public key must be provided")
		return
	}
	sig, err := solana.SignatureFromBase58(str(anc.Body["signature"]))
	if err != nil {
		r.add("chain_tx_succeeded", Fail, "invalid anchor signature")
		return
	}
	info, err := opt.Chain.Transaction(ctx, sig)
	if errors.Is(err, anchor.ErrTxNotFound) {
		r.add("chain_tx_succeeded", Fail, "the anchor cites a transaction the network does not know")
		return
	}
	if err != nil {
		r.add("chain_tx_succeeded", Missing, "could not query the network: %v", err)
		return
	}
	if info == nil || info.Tx == nil {
		r.add("chain_tx_succeeded", Fail, "the network returned the transaction without content")
		return
	}
	if info.Err != nil {
		r.add("chain_tx_succeeded", Fail, "the transaction failed on the network: %v", info.Err)
	} else {
		when := ""
		if info.BlockTime != nil {
			when = " at " + info.BlockTime.Format(time.RFC3339)
		}
		r.add("chain_tx_succeeded", OK, "slot %d%s", info.Slot, when)
	}

	if len(info.Tx.Signatures) == 0 || info.Tx.Signatures[0] != sig {
		r.add("chain_signature_valid", Fail, "the first signature of the transaction is not the cited one")
	} else if err := info.Tx.VerifySignatures(); err != nil {
		r.add("chain_signature_valid", Fail, "invalid cryptographic signature: %v", err)
	} else {
		r.add("chain_signature_valid", OK, "ed25519 matches over the transaction message")
	}

	if !info.Tx.IsSigner(opt.Signer) {
		r.add("chain_signer", Fail, "the transaction was not signed by the expected gateway key")
	} else {
		r.add("chain_signer", OK, "signed by %s", opt.Signer)
	}

	memoOK := false
	keys := info.Tx.Message.AccountKeys
	for _, ix := range info.Tx.Message.Instructions {
		if int(ix.ProgramIDIndex) < len(keys) && keys[ix.ProgramIDIndex].Equals(memo.ProgramID) && string(ix.Data) == want {
			memoOK = true
		}
	}
	if memoOK {
		r.add("chain_memo", OK, "the on-chain Memo is exactly %s", want)
	} else {
		r.add("chain_memo", Fail, "no Memo of the transaction has the expected text for this hash")
	}

	if s, _ := anc.Body["slot"].(interface{ Int64() (int64, error) }); s != nil {
		if n, err := s.Int64(); err == nil && uint64(n) == info.Slot {
			r.add("chain_slot", OK, "slot %d", info.Slot)
		} else {
			r.add("chain_slot", Fail, "anchor slot differs from the network slot (%d)", info.Slot)
		}
	} else {
		r.add("chain_slot", Fail, "slot missing in the anchor")
	}
}
