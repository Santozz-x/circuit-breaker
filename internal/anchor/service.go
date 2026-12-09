package anchor

import (
	"context"
	"errors"
	"fmt"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/memo"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

// Record types involved.
const (
	TypeAnchor = "anchor"
	// TypeExecution is written by the executor; it is anchored like a decision.
	TypeExecution = "execution"
	idPrefix      = "anc_"
	exePrefix     = "exe_"
)

// AnchoredTypes are the record types the service anchors.
var AnchoredTypes = []string{"decision", "policy_change", TypeExecution, breaker.TypeTransition}

const timeLayout = "2006-01-02T15:04:05.000Z"

// ErrNotConfirmed: the network did not confirm the memo in time. No anchor
// record is stored: without confirmation there is no claim.
var ErrNotConfirmed = errors.New("anchor: memo not confirmed in time")

// Ledger is what the service needs from storage.
type Ledger interface {
	AppendEvidence(ctx context.Context, r *evidence.Record) error
	GetEvidence(ctx context.Context, id string) (*evidence.Record, error)
	ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error)
}

// Service anchors records. Signer is the gateway wallet: it signs the memo and
// pays the fee.
type Service struct {
	Chain          Chain
	Signer         solana.PrivateKey
	Ledger         Ledger
	Cluster        string // label stored in the record (e.g. "devnet")
	Now            func() time.Time
	Sleep          func(ctx context.Context, d time.Duration) error
	ConfirmTimeout time.Duration
	PollEvery      time.Duration
}

// ExecutionID is the id of the execution record of a decision.
func ExecutionID(decisionID string) string { return exePrefix + decisionID }

// AnchorID is the id of the anchor record of an evidence record.
func AnchorID(id string) string { return idPrefix + id }

func (s *Service) defaults() {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Sleep == nil {
		s.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if s.ConfirmTimeout == 0 {
		s.ConfirmTimeout = 45 * time.Second
	}
	if s.PollEvery == 0 {
		s.PollEvery = 700 * time.Millisecond
	}
	if s.Cluster == "" {
		s.Cluster = "devnet"
	}
}

// AnchorRecord anchors a record. Idempotent: if an anchor already exists for
// it, it returns the existing one without sending anything. It returns the
// anchor record.
func (s *Service) AnchorRecord(ctx context.Context, rec *evidence.Record) (*evidence.Record, error) {
	s.defaults()
	if err := rec.Verify(); err != nil {
		return nil, fmt.Errorf("anchor: record %s does not verify, it will not be anchored: %w", rec.ID, err)
	}
	if rec.Type == TypeAnchor {
		return nil, errors.New("anchor: anchor records are not anchored")
	}
	if existing, err := s.Ledger.GetEvidence(ctx, AnchorID(rec.ID)); err == nil {
		return existing, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	text, err := MemoText(rec.Hash, rec.ID)
	if err != nil {
		return nil, err
	}

	bh, err := s.Chain.LatestBlockhash(ctx)
	if err != nil {
		return nil, fmt.Errorf("anchor: blockhash: %w", err)
	}
	tx, err := solana.NewTransaction(
		[]solana.Instruction{memo.NewMemoInstruction([]byte(text), s.Signer.PublicKey()).Build()},
		bh, solana.TransactionPayer(s.Signer.PublicKey()))
	if err != nil {
		return nil, err
	}
	if _, err := tx.Sign(func(pk solana.PublicKey) *solana.PrivateKey {
		if pk.Equals(s.Signer.PublicKey()) {
			return &s.Signer
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("anchor: signing: %w", err)
	}
	if err := s.Chain.Simulate(ctx, tx); err != nil {
		return nil, err
	}
	sig, err := s.Chain.Send(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("anchor: sending: %w", err)
	}

	st, err := s.waitConfirmed(ctx, sig)
	if err != nil {
		return nil, err
	}

	body := map[string]any{
		"anchored_id":   rec.ID,
		"anchored_type": rec.Type,
		"anchored_hash": rec.Hash,
		"memo":          text,
		"signature":     sig.String(),
		"slot":          int64(st.Slot),
		"confirmation":  st.Confirmation,
		"signer":        s.Signer.PublicKey().String(),
		"program":       memo.ProgramID.String(),
		"cluster":       s.Cluster,
	}
	out, err := evidence.New(AnchorID(rec.ID), TypeAnchor, s.Now(), "", body)
	if err != nil {
		return nil, err
	}
	if err := s.Ledger.AppendEvidence(ctx, out); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			return s.Ledger.GetEvidence(ctx, AnchorID(rec.ID))
		}
		return nil, err
	}
	return out, nil
}

func (s *Service) waitConfirmed(ctx context.Context, sig solana.Signature) (*TxStatus, error) {
	deadline := s.Now().Add(s.ConfirmTimeout)
	for {
		st, err := s.Chain.Status(ctx, sig)
		if err != nil {
			return nil, fmt.Errorf("anchor: status: %w", err)
		}
		if st != nil {
			if st.Err != nil {
				return nil, fmt.Errorf("anchor: memo failed on the network: %v", st.Err)
			}
			if st.Confirmation == "confirmed" || st.Confirmation == "finalized" {
				return st, nil
			}
		}
		if !s.Now().Before(deadline) {
			return nil, ErrNotConfirmed
		}
		if err := s.Sleep(ctx, s.PollEvery); err != nil {
			return nil, err
		}
	}
}

// AnchorPending anchors, in order, the records of the anchorable types that
// do not have an anchor yet. It stops at the first error (a down network must
// not be hammered) and returns how many it anchored before it.
func (s *Service) AnchorPending(ctx context.Context) (int, error) {
	s.defaults()
	n := 0
	for _, typ := range AnchoredTypes {
		recs, err := s.Ledger.ListEvidenceByTypeSince(ctx, typ, time.Time{})
		if err != nil {
			return n, err
		}
		for _, rec := range recs {
			if _, err := s.Ledger.GetEvidence(ctx, AnchorID(rec.ID)); err == nil {
				continue
			} else if !errors.Is(err, store.ErrNotFound) {
				return n, err
			}
			if _, err := s.AnchorRecord(ctx, rec); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
