// Package anchortest is a fake Solana network for tests. Transactions are
// really signed and verified (ed25519); only the network is simulated.
// Do not use outside tests.
package anchortest

import (
	"context"
	"errors"
	"sync"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
)

// Chain implements anchor.Chain in memory.
type Chain struct {
	mu   sync.Mutex
	txs  map[solana.Signature]*anchor.TxInfo
	slot uint64

	FailBlockhash error
	FailSimulate  error
	FailSend      error
	StatusError   error // network error when querying status
	TxError       error // network error when querying the transaction (not "not found")
	OnChainErr    any   // execution error returned for every transaction
	ConfirmAfter  int   // how many status queries return "unknown" before confirming
	NeverConfirm  bool  // stays "processed" forever

	Sent int // transactions sent
	// Now stamps the block time of sent transactions; nil = a fixed instant.
	Now         func() time.Time
	StatusCalls int
	polls       map[solana.Signature]int
}

// New creates the fake network.
func New() *Chain {
	return &Chain{txs: map[solana.Signature]*anchor.TxInfo{}, polls: map[solana.Signature]int{}, slot: 1000}
}

// LatestBlockhash implements anchor.Chain.
func (c *Chain) LatestBlockhash(context.Context) (solana.Hash, error) {
	if c.FailBlockhash != nil {
		return solana.Hash{}, c.FailBlockhash
	}
	return solana.MustHashFromBase58("11111111111111111111111111111111"), nil
}

// Simulate implements anchor.Chain: it checks the signatures as the network would.
func (c *Chain) Simulate(_ context.Context, tx *solana.Transaction) error {
	if c.FailSimulate != nil {
		return c.FailSimulate
	}
	return tx.VerifySignatures()
}

// Send implements anchor.Chain.
func (c *Chain) Send(_ context.Context, tx *solana.Transaction) (solana.Signature, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.FailSend != nil {
		return solana.Signature{}, c.FailSend
	}
	if err := tx.VerifySignatures(); err != nil {
		return solana.Signature{}, err
	}
	c.Sent++
	c.slot++
	t := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if c.Now != nil {
		t = c.Now().UTC()
	}
	cp := *tx
	c.txs[tx.Signatures[0]] = &anchor.TxInfo{Tx: &cp, Slot: c.slot, BlockTime: &t, Err: c.OnChainErr}
	return tx.Signatures[0], nil
}

// Status implements anchor.Chain.
func (c *Chain) Status(_ context.Context, sig solana.Signature) (*anchor.TxStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.StatusCalls++
	if c.StatusError != nil {
		return nil, c.StatusError
	}
	info, ok := c.txs[sig]
	if !ok {
		return nil, nil
	}
	c.polls[sig]++
	if c.polls[sig] <= c.ConfirmAfter {
		return nil, nil
	}
	if c.NeverConfirm {
		return &anchor.TxStatus{Confirmation: "processed", Slot: info.Slot}, nil
	}
	return &anchor.TxStatus{Confirmation: "finalized", Slot: info.Slot, Err: info.Err}, nil
}

// Transaction implements anchor.Chain.
func (c *Chain) Transaction(_ context.Context, sig solana.Signature) (*anchor.TxInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.TxError != nil {
		return nil, c.TxError
	}
	info, ok := c.txs[sig]
	if !ok {
		return nil, anchor.ErrTxNotFound
	}
	cp := *info
	return &cp, nil
}

// Tamper alters a transaction already "stored" in the fake network, to
// simulate a network that lies or a tampered transaction. f receives the
// stored record.
func (c *Chain) Tamper(sig solana.Signature, f func(*anchor.TxInfo)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, ok := c.txs[sig]
	if !ok {
		return errors.New("anchortest: unknown signature")
	}
	f(info)
	return nil
}
