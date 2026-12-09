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

// ErrTxNotFound: a rede nao conhece a transacao.
var ErrTxNotFound = errors.New("anchor: transacao nao encontrada na rede")

// ErrRPCURL: URL de RPC recusada.
var ErrRPCURL = errors.New("anchor: URL de RPC recusada")

// TxStatus e o estado de confirmacao de uma assinatura.
type TxStatus struct {
	Confirmation string // processed, confirmed ou finalized
	Slot         uint64
	Err          any
}

// TxInfo e a transacao como a rede a devolve.
type TxInfo struct {
	Tx        *solana.Transaction
	Slot      uint64
	BlockTime *time.Time
	Err       any
}

// Chain e tudo que o projeto precisa da rede. A implementacao de producao e o
// RPCChain; os testes usam uma rede falsa que assina de verdade.
type Chain interface {
	LatestBlockhash(ctx context.Context) (solana.Hash, error)
	Simulate(ctx context.Context, tx *solana.Transaction) error
	Send(ctx context.Context, tx *solana.Transaction) (solana.Signature, error)
	// Status devolve (nil, nil) quando a rede ainda nao conhece a assinatura.
	Status(ctx context.Context, sig solana.Signature) (*TxStatus, error)
	Transaction(ctx context.Context, sig solana.Signature) (*TxInfo, error)
}

// RPCChain fala com um no RPC da Solana.
type RPCChain struct {
	c       *rpc.Client
	secrets []string // trechos da URL que nunca podem aparecer em erro
}

// CheckRPCURL so aceita https (http apenas em loopback, para teste), sem
// usuario e senha. A URL pode carregar chave do provedor (path ou query): por
// isso ela nunca e logada nem gravada, e some dos erros.
func CheckRPCURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: URL invalida", ErrRPCURL)
	}
	if u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("%w: sem usuario, senha ou fragmento", ErrRPCURL)
	}
	host := u.Hostname()
	loop := host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
	if u.Scheme != "https" && !(loop && u.Scheme == "http") {
		return nil, fmt.Errorf("%w: so https (http apenas em loopback)", ErrRPCURL)
	}
	return u, nil
}

// NewRPCChain valida a URL e monta o cliente, sem seguir redirecionamento.
func NewRPCChain(raw string) (*RPCChain, error) {
	u, err := CheckRPCURL(raw)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirecionamento recusado") },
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

// LatestBlockhash implementa Chain.
func (r *RPCChain) LatestBlockhash(ctx context.Context) (solana.Hash, error) {
	out, err := r.c.GetLatestBlockhash(ctx, rpc.CommitmentFinalized)
	if err != nil {
		return solana.Hash{}, r.redact(err)
	}
	return out.Value.Blockhash, nil
}

// Simulate implementa Chain: so passa se a simulacao nao der erro.
func (r *RPCChain) Simulate(ctx context.Context, tx *solana.Transaction) error {
	sim, err := r.c.SimulateTransactionWithOpts(ctx, tx, &rpc.SimulateTransactionOpts{SigVerify: true, Commitment: rpc.CommitmentConfirmed})
	if err != nil {
		return r.redact(err)
	}
	if sim.Value.Err != nil {
		return fmt.Errorf("anchor: simulacao recusada: %v", sim.Value.Err)
	}
	return nil
}

// Send implementa Chain.
func (r *RPCChain) Send(ctx context.Context, tx *solana.Transaction) (solana.Signature, error) {
	sig, err := r.c.SendTransactionWithOpts(ctx, tx, rpc.TransactionOpts{PreflightCommitment: rpc.CommitmentConfirmed})
	return sig, r.redact(err)
}

// Status implementa Chain.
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

// Transaction implementa Chain, pedindo a forma binaria (base64) para poder
// verificar as assinaturas localmente.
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
		return nil, fmt.Errorf("anchor: decodificar transacao: %v", err)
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
