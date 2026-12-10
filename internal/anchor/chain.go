package anchor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/rpc"
	"github.com/solana-foundation/solana-go/v2/rpc/jsonrpc"
)

// ErrTxNotFound: the network does not know the transaction.
var ErrTxNotFound = errors.New("anchor: transaction not found on the network")

// ErrRPCURL: RPC URL refused.
var ErrRPCURL = errors.New("anchor: RPC URL refused")

// TxStatus is the confirmation state of a signature.
type TxStatus struct {
	Confirmation string // processed, confirmed or finalized
	Slot         uint64
	Err          any
}

// TxInfo is the transaction as the network returns it.
type TxInfo struct {
	Tx        *solana.Transaction
	Slot      uint64
	BlockTime *time.Time
	Err       any
}

// Chain is everything the project needs from the network. The production
// implementation is RPCChain; the tests use a fake network that really signs.
type Chain interface {
	LatestBlockhash(ctx context.Context) (solana.Hash, error)
	Simulate(ctx context.Context, tx *solana.Transaction) error
	Send(ctx context.Context, tx *solana.Transaction) (solana.Signature, error)
	// Status returns (nil, nil) when the network does not know the signature yet.
	Status(ctx context.Context, sig solana.Signature) (*TxStatus, error)
	Transaction(ctx context.Context, sig solana.Signature) (*TxInfo, error)
}

// RPCChain talks to a Solana RPC node.
type RPCChain struct {
	c       *rpc.Client
	secrets []string // URL pieces that must never appear in an error
}

// CheckRPCURL only accepts https (http only on loopback, for tests), without
// user and password. The URL may carry the provider key (path or query): that is
// why it is never logged or stored, and it is removed from errors.
func CheckRPCURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid URL", ErrRPCURL)
	}
	if u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("%w: no user, password or fragment", ErrRPCURL)
	}
	host := u.Hostname()
	loop := host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
	if u.Scheme != "https" && !(loop && u.Scheme == "http") {
		return nil, fmt.Errorf("%w: https only (http only on loopback)", ErrRPCURL)
	}
	return u, nil
}

// NewRPCChain validates the URL and builds the client, without following redirects.
func NewRPCChain(raw string) (*RPCChain, error) {
	u, err := CheckRPCURL(raw)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") },
	}
	cl := rpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts(raw, &jsonrpc.RPCClientOpts{HTTPClient: hc}))
	secrets := []string{raw}
	if u.RawQuery != "" {
		secrets = append(secrets, u.RawQuery)
	}
	if len(u.Path) > 1 {
		secrets = append(secrets, strings.Trim(u.Path, "/"))
	}
	return &RPCChain{c: cl, secrets: secrets}, nil
}

func (r *RPCChain) redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	changed := false
	for _, s := range r.secrets {
		if s != "" && strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[rpc-url]")
			changed = true
		}
	}
	if changed {
		return errors.New(msg)
	}
	return err
}

// LatestBlockhash implements Chain.
func (r *RPCChain) LatestBlockhash(ctx context.Context) (solana.Hash, error) {
	out, err := r.c.GetLatestBlockhash(ctx, rpc.CommitmentFinalized)
	if err != nil {
		return solana.Hash{}, r.redact(err)
	}
	return out.Value.Blockhash, nil
}

// Simulate implements Chain: it only passes if the simulation returns no error.
func (r *RPCChain) Simulate(ctx context.Context, tx *solana.Transaction) error {
	sim, err := r.c.SimulateTransactionWithOpts(ctx, tx, &rpc.SimulateTransactionOpts{SigVerify: true, Commitment: rpc.CommitmentConfirmed})
	if err != nil {
		return r.redact(err)
	}
	if sim.Value.Err != nil {
		return fmt.Errorf("anchor: simulation refused: %v", sim.Value.Err)
	}
	return nil
}

// Send implements Chain.
func (r *RPCChain) Send(ctx context.Context, tx *solana.Transaction) (solana.Signature, error) {
	sig, err := r.c.SendTransactionWithOpts(ctx, tx, rpc.TransactionOpts{PreflightCommitment: rpc.CommitmentConfirmed})
	return sig, r.redact(err)
}

// Status implements Chain.
func (r *RPCChain) Status(ctx context.Context, sig solana.Signature) (*TxStatus, error) {
	out, err := r.c.GetSignatureStatuses(ctx, true, sig)
	if err != nil {
		return nil, r.redact(err)
	}
	if len(out.Value) == 0 || out.Value[0] == nil {
		return nil, nil
	}
	v := out.Value[0]
	return &TxStatus{Confirmation: string(v.ConfirmationStatus), Slot: v.Slot, Err: v.Err}, nil
}

// Transaction implements Chain, asking for the binary form (base64) so the
// signatures can be verified locally.
func (r *RPCChain) Transaction(ctx context.Context, sig solana.Signature) (*TxInfo, error) {
	v0 := uint64(0)
	out, err := r.c.GetTransaction(ctx, sig, &rpc.GetTransactionOpts{
		Encoding: solana.EncodingBase64, Commitment: rpc.CommitmentConfirmed, MaxSupportedTransactionVersion: &v0,
	})
	if err != nil {
		if errors.Is(err, rpc.ErrNotFound) {
			return nil, ErrTxNotFound
		}
		return nil, r.redact(err)
	}
	if out.Transaction == nil {
		return nil, ErrTxNotFound
	}
	tx, err := out.Transaction.GetTransaction()
	if err != nil || tx == nil {
		return nil, fmt.Errorf("anchor: decoding transaction: %v", err)
	}
	info := &TxInfo{Tx: tx, Slot: out.Slot}
	if out.Meta != nil {
		info.Err = out.Meta.Err
	}
	if out.BlockTime != nil {
		t := out.BlockTime.Time().UTC()
		info.BlockTime = &t
	}
	return info, nil
}

// GenesisHash identifies the cluster behind the RPC URL. The executor uses it
// to refuse anything that is not devnet, whatever the URL claims to be.
func (r *RPCChain) GenesisHash(ctx context.Context) (solana.Hash, error) {
	h, err := r.c.GetGenesisHash(ctx)
	return h, r.redact(err)
}
