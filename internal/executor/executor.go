// Package executor moves the money. It is the only code that reads the executor
// key, and it runs as its own process (cmd/executor): the gateway, the agents
// and the LLM never see that key.
//
// It trusts nothing it reads from the shared database on its own. A transfer
// happens only when all of this holds:
//   - the decision is APPROVE, inside its validity window, for SOL on devnet;
//   - cbctl's own verification of it is VERIFIED, which includes a Memo on the
//     network, signed by the gateway key, carrying the hash of exactly this
//     record. That memo is the signed authorization: without the gateway key
//     there is no way to forge one, and changing any field changes the hash;
//   - the executor's own limits and destination list allow it, independently of
//     the policy;
//   - the decision was never taken before (journal).
//
// It builds the transaction from the record's fields (it never accepts a ready
// one), checks it, simulates it, records the signature, and only then sends.
package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/system"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
)

// DevnetGenesis is the genesis hash of Solana devnet. The executor refuses any
// other cluster, mainnet included, whatever the RPC URL looks like.
const DevnetGenesis = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG"

// TypeExecution is the evidence type of a finished transfer.
const TypeExecution = anchor.TypeExecution

// ErrRefused: the decision may not be executed. Nothing was sent.
var ErrRefused = errors.New("executor: refused")

// ErrUnknownOutcome: the transfer may or may not have happened. It is never
// retried; Reconcile settles it by its signature.
var ErrUnknownOutcome = errors.New("executor: outcome unknown, run reconcile")

// Chain is the network as the executor needs it.
type Chain interface {
	anchor.Chain
	GenesisHash(ctx context.Context) (solana.Hash, error)
}

// Evidence is what the executor reads and writes in the shared database.
type Evidence interface {
	verify.Store
	GetEvidence(ctx context.Context, id string) (*evidence.Record, error)
	AppendEvidence(ctx context.Context, r *evidence.Record) error
	LoadBreakerState(ctx context.Context, asset string) ([]byte, error)
	SaveBreakerState(ctx context.Context, asset string, data []byte) error
}

// Limits are the executor's own, set apart from the policy.
type Limits struct {
	MaxLamports   uint64
	DailyLamports uint64
	Destinations  []solana.PublicKey
}

func (l Limits) allows(to solana.PublicKey) bool {
	for _, d := range l.Destinations {
		if d.Equals(to) {
			return true
		}
	}
	return false
}

// Executor holds the key. Fill every field except the durations, then call
// Check before using it.
type Executor struct {
	Chain      Chain
	Key        solana.PrivateKey
	GatewayKey solana.PublicKey // trust root: who must have signed the anchor
	Evidence   Evidence
	Journal    *Journal
	Limits     Limits

	Now            func() time.Time
	Sleep          func(ctx context.Context, d time.Duration) error
	ConfirmTimeout time.Duration
	PollEvery      time.Duration
	// ExpiredAfter is how long a signed transfer that the network does not know
	// waits before it is declared dead. A blockhash lives about 90 seconds.
	ExpiredAfter time.Duration
}

func (e *Executor) defaults() {
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Sleep == nil {
		e.Sleep = func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		}
	}
	if e.ConfirmTimeout == 0 {
		e.ConfirmTimeout = 45 * time.Second
	}
	if e.PollEvery == 0 {
		e.PollEvery = 700 * time.Millisecond
	}
	if e.ExpiredAfter == 0 {
		e.ExpiredAfter = 3 * time.Minute
	}
}

// Check validates the setup. It must pass before anything is signed.
func (e *Executor) Check(ctx context.Context) error {
	e.defaults()
	switch {
	case e.Chain == nil || e.Evidence == nil || e.Journal == nil:
		return errors.New("executor: incomplete configuration")
	case len(e.Key) != 64:
		return errors.New("executor: key missing")
	case e.GatewayKey.IsZero():
		return errors.New("executor: gateway public key missing")
	case e.Key.PublicKey().Equals(e.GatewayKey):
		return errors.New("executor: the executor key must not be the gateway key")
	case e.Limits.MaxLamports == 0 || e.Limits.DailyLamports == 0 || len(e.Limits.Destinations) == 0:
		return errors.New("executor: limits and destinations are required")
	}
	g, err := e.Chain.GenesisHash(ctx)
	if err != nil {
		return fmt.Errorf("executor: could not identify the cluster: %w", err)
	}
	if g.String() != DevnetGenesis {
		return fmt.Errorf("executor: the RPC is not devnet (genesis %s); refused", g)
	}
	return nil
}

// intent is the transfer a decision authorizes, taken from the record.
type intent struct {
	to       solana.PublicKey
	lamports uint64
	expires  time.Time
}

func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRefused}, a...)...)
}

// readIntent reads and checks the fields the transfer is built from.
func readIntent(rec *evidence.Record, now time.Time) (intent, error) {
	var it intent
	b := rec.Body
	m := func(v any) map[string]any { x, _ := v.(map[string]any); return x }
	str := func(v any) string { s, _ := v.(string); return s }
	if rec.Type != "decision" {
		return it, refuse("%s is not a decision", rec.ID)
	}
	if str(b["verdict"]) != "APPROVE" {
		return it, refuse("the verdict is %q", str(b["verdict"]))
	}
	asset, in := m(b["asset"]), m(b["intent"])
	if str(in["asset"]) != "SOL" || str(asset["symbol"]) != "SOL" || str(asset["devnet_mint"]) != "" || str(asset["execution_network"]) != "devnet" {
		return it, refuse("only native SOL on devnet is executed")
	}
	n, ok := in["amount_base_units"].(interface{ Int64() (int64, error) })
	if !ok {
		return it, refuse("amount missing")
	}
	amount, err := n.Int64()
	if err != nil || amount <= 0 {
		return it, refuse("invalid amount")
	}
	it.lamports = uint64(amount)
	if it.to, err = solana.PublicKeyFromBase58(str(in["destination"])); err != nil {
		return it, refuse("invalid destination")
	}
	from, err1 := time.Parse(time.RFC3339Nano, str(b["decided_at"]))
	until, err2 := time.Parse(time.RFC3339Nano, str(b["expires_at"]))
	if err1 != nil || err2 != nil {
		return it, refuse("the approval has no validity window")
	}
	if now.Before(from) || now.After(until) {
		return it, refuse("the approval is outside its validity window (expires %s)", str(b["expires_at"]))
	}
	it.expires = until
	return it, nil
}

// Result describes one execution.
type Result struct {
	DecisionID string
	State      string
	Signature  string
	Detail     string
}

// Execute performs the transfer of one decision, at most once.
func (e *Executor) Execute(ctx context.Context, id string) (*Result, error) {
	e.defaults()
	rec, err := e.Evidence.GetEvidence(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, refuse("there is no decision %q", id)
		}
		return nil, refuse("the record does not verify: %v", err)
	}
	it, err := readIntent(rec, e.Now())
	if err != nil {
		return nil, err
	}
	// The independent verification, anchor on the network included.
	rep := verify.Verify(ctx, e.Evidence, id, verify.Options{Chain: e.Chain, Signer: e.GatewayKey})
	if v := rep.Verdict(); v != verify.Verified {
		var bad []string
		for _, c := range rep.Checks {
			if c.Status == verify.Fail || c.Status == verify.Missing {
				bad = append(bad, c.Name+": "+c.Detail)
			}
		}
		return nil, refuse("verification is %s (%s)", v, strings.Join(bad, "; "))
	}
	if it.lamports > e.Limits.MaxLamports {
		return nil, refuse("%d lamports is above the executor limit of %d", it.lamports, e.Limits.MaxLamports)
	}
	if !e.Limits.allows(it.to) {
		return nil, refuse("destination %s is not on the executor list", it.to)
	}
	from := e.Key.PublicKey()
	if it.to.Equals(from) {
		return nil, refuse("destination is the executor wallet itself")
	}

	if err := e.breakerAllows(ctx, rec); err != nil {
		return nil, err
	}

	if err := e.Journal.Reserve(ctx, id, it.to.String(), it.lamports, e.Limits.DailyLamports, e.Now()); err != nil {
		if errors.Is(err, ErrAlreadyExecuted) || errors.Is(err, ErrDailyLimit) {
			return nil, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		return nil, err
	}
	// From here on every exit leaves the journal telling the truth.
	abort := func(format string, a ...any) (*Result, error) {
		msg := clip(fmt.Sprintf(format, a...))
		if err := e.Journal.Move(context.WithoutCancel(ctx), id, StateReserved, StateFailed, "", msg, e.Now()); err != nil {
			return nil, err
		}
		return &Result{DecisionID: id, State: StateFailed, Detail: msg}, refuse("nothing was sent: %s", msg)
	}

	tx, err := e.build(ctx, it)
	if err != nil {
		return abort("building: %v", err)
	}
	if err := anchor.CheckTransfer(tx, from, it.to, it.lamports); err != nil {
		return abort("%v", err)
	}
	if err := e.Chain.Simulate(ctx, tx); err != nil {
		return abort("simulation: %v", err)
	}
	if e.Now().After(it.expires) {
		return abort("the approval expired while preparing")
	}
	sig := tx.Signatures[0]
	// The signature goes to disk BEFORE the transfer goes to the network.
	if err := e.Journal.Move(ctx, id, StateReserved, StateSigned, sig.String(), "", e.Now()); err != nil {
		return nil, err
	}
	res := &Result{DecisionID: id, State: StateSigned, Signature: sig.String()}
	if _, err := e.Chain.Send(ctx, tx); err != nil {
		// A send error does not prove the node did not broadcast it.
		res.Detail = clip("send: " + err.Error())
		return res, fmt.Errorf("%w: %s", ErrUnknownOutcome, res.Detail)
	}
	return e.settle(ctx, rec, it, sig, res, true)
}

func (e *Executor) build(ctx context.Context, it intent) (*solana.Transaction, error) {
	from := e.Key.PublicKey()
	bh, err := e.Chain.LatestBlockhash(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := solana.NewTransaction(
		[]solana.Instruction{system.NewTransferInstruction(it.lamports, from, it.to).Build()},
		bh, solana.TransactionPayer(from))
	if err != nil {
		return nil, err
	}
	_, err = tx.Sign(func(pk solana.PublicKey) *solana.PrivateKey {
		if pk.Equals(from) {
			return &e.Key
		}
		return nil
	})
	return tx, err
}

// settle looks the signature up on the network, waiting for it when wait is
// true, and records the outcome. Anything short of confirmation stays "signed".
func (e *Executor) settle(ctx context.Context, rec *evidence.Record, it intent, sig solana.Signature, res *Result, wait bool) (*Result, error) {
	deadline := e.Now().Add(e.ConfirmTimeout)
	var st *anchor.TxStatus
	for {
		s, err := e.Chain.Status(ctx, sig)
		if err != nil {
			return res, fmt.Errorf("%w: status: %v", ErrUnknownOutcome, err)
		}
		if s != nil && (s.Err != nil || s.Confirmation == "confirmed" || s.Confirmation == "finalized") {
			st = s
			break
		}
		if !wait || !e.Now().Before(deadline) {
			return res, ErrUnknownOutcome
		}
		if err := e.Sleep(ctx, e.PollEvery); err != nil {
			return res, fmt.Errorf("%w: %v", ErrUnknownOutcome, err)
		}
	}
	if st.Err != nil {
		return e.finish(ctx, rec, it, res, st, StateFailed, clip(fmt.Sprintf("the network refused it: %v", st.Err)))
	}
	// Confirmed: what is on the network must be exactly what was meant.
	info, err := e.Chain.Transaction(ctx, sig)
	if err != nil {
		return res, fmt.Errorf("%w: reading the transaction: %v", ErrUnknownOutcome, err)
	}
	if info.Err != nil {
		return e.finish(ctx, rec, it, res, st, StateFailed, clip(fmt.Sprintf("the network refused it: %v", info.Err)))
	}
	if err := anchor.CheckTransfer(info.Tx, e.Key.PublicKey(), it.to, it.lamports); err != nil {
		return res, fmt.Errorf("%w: confirmed, but the network shows something else: %v", ErrUnknownOutcome, err)
	}
	return e.finish(ctx, rec, it, res, st, StateConfirmed, "")
}

// finish closes the journal row and writes the evidence record.
func (e *Executor) finish(ctx context.Context, rec *evidence.Record, it intent, res *Result, st *anchor.TxStatus, state, detail string) (*Result, error) {
	ctx = context.WithoutCancel(ctx)
	status := "CONFIRMED"
	if state == StateFailed {
		status = "FAILED"
	}
	body := map[string]any{
		"decision_id":   rec.ID,
		"decision_hash": rec.Hash,
		"status":        status,
		"signature":     res.Signature,
		"slot":          int64(st.Slot),
		"from":          e.Key.PublicKey().String(),
		"destination":   it.to.String(),
		"lamports":      int64(it.lamports),
		"cluster":       "devnet",
	}
	if detail != "" {
		body["detail"] = detail
	}
	out, err := evidence.New(anchor.ExecutionID(rec.ID), TypeExecution, e.Now(), "", body)
	if err != nil {
		return res, err
	}
	// Evidence first: if this fails the row stays "signed" and reconcile retries.
	if err := e.Evidence.AppendEvidence(ctx, out); err != nil && !errors.Is(err, store.ErrDuplicate) {
		return res, fmt.Errorf("%w: the transfer is on the network but the evidence was not stored: %v", ErrUnknownOutcome, err)
	}
	if err := e.Journal.Move(ctx, rec.ID, StateSigned, state, "", detail, e.Now()); err != nil {
		return res, err
	}
	res.State, res.Detail = state, detail
	if state == StateFailed {
		return res, fmt.Errorf("executor: %s", detail)
	}
	return res, nil
}

// Reconcile settles every open row: signed ones by their signature, and
// reserved ones (nothing was signed, so nothing was sent) once they are old
// enough that no execution can still be working on them. It never sends.
func (e *Executor) Reconcile(ctx context.Context) ([]Result, error) {
	e.defaults()
	open, err := e.Journal.Open(ctx)
	if err != nil {
		return nil, err
	}
	var out []Result
	for _, en := range open {
		old := e.Now().Sub(en.CreatedAt) >= e.ExpiredAfter
		res := &Result{DecisionID: en.DecisionID, State: en.State, Signature: en.Signature}
		if en.State == StateReserved {
			if old {
				res.State, res.Detail = StateFailed, "never signed, never sent"
				if err := e.Journal.Move(ctx, en.DecisionID, StateReserved, StateFailed, "", res.Detail, e.Now()); err != nil {
					return out, err
				}
			}
			out = append(out, *res)
			continue
		}
		rec, err := e.Evidence.GetEvidence(ctx, en.DecisionID)
		if err != nil {
			res.Detail = clip("decision unreadable: " + err.Error())
			out = append(out, *res)
			continue
		}
		sig, err := solana.SignatureFromBase58(en.Signature)
		if err != nil {
			return out, fmt.Errorf("executor: corrupt signature for %s", en.DecisionID)
		}
		to, err := solana.PublicKeyFromBase58(en.Destination)
		if err != nil {
			return out, fmt.Errorf("executor: corrupt destination for %s", en.DecisionID)
		}
		st, err := e.Chain.Status(ctx, sig)
		if err != nil {
			return out, fmt.Errorf("executor: status: %w", err)
		}
		if st == nil && old {
			res.State, res.Detail = StateFailed, "not found on the network after the blockhash expired"
			if err := e.Journal.Move(ctx, en.DecisionID, StateSigned, StateFailed, "", res.Detail, e.Now()); err != nil {
				return out, err
			}
		} else if st != nil {
			r, err := e.settle(ctx, rec, intent{to: to, lamports: en.Lamports}, sig, res, false)
			if err != nil && !errors.Is(err, ErrUnknownOutcome) && r.State != StateFailed {
				return out, err
			}
			res = r
		}
		out = append(out, *res)
	}
	return out, nil
}

// Pending lists the approvals that are still valid, already anchored and not
// yet taken, oldest first. It only selects: Execute checks everything again.
func (e *Executor) Pending(ctx context.Context) ([]string, error) {
	e.defaults()
	now := e.Now()
	recs, err := e.Evidence.ListEvidenceByTypeSince(ctx, "decision", now.Add(-time.Hour))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range recs {
		if _, err := readIntent(r, now); err != nil {
			continue
		}
		if en, err := e.Journal.Get(ctx, r.ID); err != nil {
			return nil, err
		} else if en != nil {
			continue
		}
		if _, err := e.Evidence.GetEvidence(ctx, anchor.AnchorID(r.ID)); errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func clip(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if r := []rune(s); len(r) > 300 {
		return string(r[:300]) + "..."
	}
	return s
}
