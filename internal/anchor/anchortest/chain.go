// Package anchortest e uma rede Solana falsa para testes. As transacoes sao
// assinadas e verificadas de verdade (ed25519); so a rede e simulada.
// Nao use fora de testes.
package anchortest

import (
	"context"
	"errors"
	"sync"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
)

// Chain implementa anchor.Chain em memoria.
type Chain struct {
	mu   sync.Mutex
	txs  map[solana.Signature]*anchor.TxInfo
	slot uint64

	FailBlockhash error
	FailSimulate  error
	FailSend      error
	StatusError   error // erro de rede ao consultar status
	TxError       error // erro de rede ao consultar a transacao (nao e "nao encontrada")
	OnChainErr    any   // erro de execucao devolvido para toda transacao
	ConfirmAfter  int   // quantas consultas de status retornam "nao conhecida" antes de confirmar
	NeverConfirm  bool  // fica para sempre em "processed"

	Sent        int // transacoes enviadas
	StatusCalls int
	polls       map[solana.Signature]int
}

// New cria a rede falsa.
func New() *Chain {
	return &Chain{txs: map[solana.Signature]*anchor.TxInfo{}, polls: map[solana.Signature]int{}, slot: 1000}
}

// LatestBlockhash implementa anchor.Chain.
func (c *Chain) LatestBlockhash(context.Context) (solana.Hash, error) {
	if c.FailBlockhash != nil {
		return solana.Hash{}, c.FailBlockhash
	}
	return solana.MustHashFromBase58("11111111111111111111111111111111"), nil
}

// Simulate implementa anchor.Chain: confere as assinaturas como a rede faria.
func (c *Chain) Simulate(_ context.Context, tx *solana.Transaction) error {
	if c.FailSimulate != nil {
		return c.FailSimulate
	}
	return tx.VerifySignatures()
}

// Send implementa anchor.Chain.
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
	cp := *tx
	c.txs[tx.Signatures[0]] = &anchor.TxInfo{Tx: &cp, Slot: c.slot, BlockTime: &t, Err: c.OnChainErr}
	return tx.Signatures[0], nil
}

// Status implementa anchor.Chain.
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

// Transaction implementa anchor.Chain.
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

// Tamper altera uma transacao ja "gravada" na rede falsa, para simular uma
// rede que mente ou uma transacao adulterada. f recebe o registro guardado.
func (c *Chain) Tamper(sig solana.Signature, f func(*anchor.TxInfo)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, ok := c.txs[sig]
	if !ok {
		return errors.New("anchortest: assinatura desconhecida")
	}
	f(info)
	return nil
}
