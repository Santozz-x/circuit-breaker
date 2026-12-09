package anchor_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/memo"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/anchor/anchortest"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

var ctx = context.Background()

const h64 = "246bf3519238d78ce65b8b31df18370ea5b4d81c918ac069af9d4f5c93b26004"

// ---------- formato do memo ----------

func TestMemoIdaEVolta(t *testing.T) {
	m, err := anchor.MemoText(h64, "dec_agente-a_req-00000001")
	if err != nil || m != "scb1:"+h64+":dec_agente-a_req-00000001" {
		t.Fatalf("%q %v", m, err)
	}
	h, id, err := anchor.ParseMemo(m)
	if err != nil || h != h64 || id != "dec_agente-a_req-00000001" {
		t.Fatalf("%q %q %v", h, id, err)
	}
	// O maior id permitido cabe com folga no teto.
	long := strings.Repeat("a", 200)
	if m, err := anchor.MemoText(h64, long); err != nil || len(m) > anchor.MaxMemoBytes {
		t.Fatalf("id maximo: %d %v", len(m), err)
	}
}

func TestMemoRecusaFormatosRuins(t *testing.T) {
	for _, c := range []struct{ h, id string }{
		{"abc", "x"}, {strings.ToUpper(h64), "x"}, {h64, ""}, {h64, "a:b"}, {h64, "a b"},
		{h64, strings.Repeat("a", 201)}, {h64, "-x"}, {h64, "x\n"}, {h64, "é"},
	} {
		if _, err := anchor.MemoText(c.h, c.id); !errors.Is(err, anchor.ErrMemo) {
			t.Errorf("%+v: esperava ErrMemo, veio %v", c, err)
		}
	}
	for _, s := range []string{"", "scb1", "scb1:x:y", "scb2:" + h64 + ":x", "scb1:" + h64 + ":x:y", "scb1:" + h64 + ":", " scb1:" + h64 + ":x", "scb1:" + h64 + ":x "} {
		if _, _, err := anchor.ParseMemo(s); !errors.Is(err, anchor.ErrMemo) {
			t.Errorf("%q: esperava ErrMemo, veio %v", s, err)
		}
	}
}

// ---------- keypair ----------

func TestKeypairExigePermissaoFechada(t *testing.T) {
	dir := t.TempDir()
	key, _ := solana.NewRandomPrivateKey()
	write := func(name string, mode os.FileMode, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode)
		return p
	}
	nums := make([]string, len(key))
	for i, b := range key {
		nums[i] = fmt.Sprint(b)
	}
	content := "[" + strings.Join(nums, ",") + "]"

	if k, err := anchor.LoadKeypair(write("ok.json", 0o600, content)); err != nil || !k.PublicKey().Equals(key.PublicKey()) {
		t.Fatalf("0600: %v", err)
	}
	for nome, mode := range map[string]os.FileMode{"grupo": 0o640, "outros": 0o604, "aberto": 0o644} {
		_, err := anchor.LoadKeypair(write(nome+".json", mode, content))
		if !errors.Is(err, anchor.ErrKeypair) {
			t.Errorf("%s: esperava ErrKeypair, veio %v", nome, err)
		}
	}
	_, err := anchor.LoadKeypair(write("lixo.json", 0o600, "nao e keypair"))
	if !errors.Is(err, anchor.ErrKeypair) || strings.Contains(err.Error(), "nao e keypair") {
		t.Errorf("formato invalido: %v", err)
	}
	if _, err := anchor.LoadKeypair(filepath.Join(dir, "nao-existe.json")); !errors.Is(err, anchor.ErrKeypair) {
		t.Errorf("inexistente: %v", err)
	}
	if _, err := anchor.LoadKeypair(dir); !errors.Is(err, anchor.ErrKeypair) {
		t.Errorf("pasta: %v", err)
	}
	// A mensagem de erro nunca contem bytes da chave.
	_, err = anchor.LoadKeypair(write("aberto2.json", 0o644, content))
	if err != nil && strings.Contains(err.Error(), nums[0]+","+nums[1]) {
		t.Error("erro vazou conteudo do keypair")
	}
}

// ---------- URL do RPC ----------

func TestURLDoRPC(t *testing.T) {
	for _, bad := range []string{"", "x", "http://api.devnet.solana.com", "ftp://x.com", "https://user:pw@x.com", "https://x.com/#frag", "https://"} { // secrets-scan:allow
		if _, err := anchor.CheckRPCURL(bad); !errors.Is(err, anchor.ErrRPCURL) {
			t.Errorf("%q deveria ser recusada: %v", bad, err)
		}
	}
	for _, ok := range []string{"https://api.devnet.solana.com", "https://provedor.example/v2/CHAVE?x=1", "http://127.0.0.1:8899", "http://localhost:8899", "http://[::1]:8899"} {
		if _, err := anchor.CheckRPCURL(ok); err != nil {
			t.Errorf("%q deveria passar: %v", ok, err)
		}
	}
}

// A chave do provedor pode estar no path ou na query: nunca pode aparecer em erro.
func TestErroDeRPCNaoVazaAURL(t *testing.T) {
	c, err := anchor.NewRPCChain("http://127.0.0.1:1/segredo-no-path-123?api-key=segredo-na-query-456") // secrets-scan:allow
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := c.LatestBlockhash(cctx); err == nil {
		t.Fatal("esperava erro de conexao")
	} else if s := err.Error(); strings.Contains(s, "segredo-no-path-123") || strings.Contains(s, "segredo-na-query-456") {
		t.Fatalf("a URL vazou no erro: %s", s)
	}
	if _, err := c.Transaction(cctx, solana.Signature{}); err == nil || strings.Contains(err.Error(), "segredo-") {
		t.Fatalf("Transaction: %v", err)
	}
}

// ---------- servico ----------

type fixture struct {
	st    *store.Store
	chain *anchortest.Chain
	svc   *anchor.Service
	key   solana.PrivateKey
	now   *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key, _ := solana.NewRandomPrivateKey()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f := &fixture{st: st, chain: anchortest.New(), key: key, now: &now}
	f.svc = &anchor.Service{Chain: f.chain, Signer: key, Ledger: st,
		Now:   func() time.Time { return *f.now },
		Sleep: func(_ context.Context, d time.Duration) error { *f.now = f.now.Add(d); return nil }}
	return f
}

func (f *fixture) record(t *testing.T, id, typ string) *evidence.Record {
	t.Helper()
	r, err := evidence.New(id, typ, *f.now, "", map[string]any{"n": int64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.AppendEvidence(ctx, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAncoraGravaMemoAssinadoERegistro(t *testing.T) {
	f := newFixture(t)
	rec := f.record(t, "dec_a_req-00000001", "decision")
	anc, err := f.svc.AnchorRecord(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if anc.ID != "anc_dec_a_req-00000001" || anc.Type != "anchor" {
		t.Fatalf("%+v", anc)
	}
	b := anc.Body
	wantMemo := "scb1:" + rec.Hash + ":" + rec.ID
	if b["memo"] != wantMemo || b["anchored_hash"] != rec.Hash || b["anchored_id"] != rec.ID ||
		b["signer"] != f.key.PublicKey().String() || b["cluster"] != "devnet" || b["program"] != memo.ProgramID.String() ||
		b["confirmation"] != "finalized" {
		t.Errorf("corpo da ancora: %+v", b)
	}
	// A transacao enviada tem exatamente 1 instrucao Memo com o texto, assinada pelo gateway.
	sig := solana.MustSignatureFromBase58(b["signature"].(string))
	info, err := f.chain.Transaction(ctx, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := info.Tx.VerifySignatures(); err != nil {
		t.Fatal(err)
	}
	if !info.Tx.IsSigner(f.key.PublicKey()) || len(info.Tx.Message.Instructions) != 1 {
		t.Fatalf("transacao inesperada: %+v", info.Tx.Message)
	}
	ix := info.Tx.Message.Instructions[0]
	if !info.Tx.Message.AccountKeys[ix.ProgramIDIndex].Equals(memo.ProgramID) || string(ix.Data) != wantMemo {
		t.Errorf("instrucao: programa %s dados %q", info.Tx.Message.AccountKeys[ix.ProgramIDIndex], ix.Data)
	}
	// O registro de ancora e evidencia valida.
	got, err := f.st.GetEvidence(ctx, anc.ID)
	if err != nil || got.Hash != anc.Hash {
		t.Fatalf("%v", err)
	}
}

func TestAncoraEIdempotente(t *testing.T) {
	f := newFixture(t)
	rec := f.record(t, "dec_a_req-00000001", "decision")
	a, _ := f.svc.AnchorRecord(ctx, rec)
	b, err := f.svc.AnchorRecord(ctx, rec)
	if err != nil || b.Hash != a.Hash || f.chain.Sent != 1 {
		t.Fatalf("segunda ancora nao pode enviar de novo: sent=%d %v", f.chain.Sent, err)
	}
}

func TestNaoAncoraRegistroAdulteradoNemAncora(t *testing.T) {
	f := newFixture(t)
	rec := f.record(t, "dec_a_req-00000001", "decision")
	rec.Body["n"] = int64(2) // mexeu depois de selar
	if _, err := f.svc.AnchorRecord(ctx, rec); err == nil || f.chain.Sent != 0 {
		t.Fatalf("registro adulterado nao pode ser ancorado: %v sent=%d", err, f.chain.Sent)
	}
	anc, _ := evidence.New("anc_x", anchor.TypeAnchor, *f.now, "", map[string]any{})
	if _, err := f.svc.AnchorRecord(ctx, anc); err == nil {
		t.Error("registro de ancora nao se ancora")
	}
}

func TestFalhasDeRedeNaoGravamAncora(t *testing.T) {
	cases := map[string]func(c *anchortest.Chain){
		"FALHA INJETADA: blockhash":     func(c *anchortest.Chain) { c.FailBlockhash = errors.New("rede fora") },
		"FALHA INJETADA: simulacao":     func(c *anchortest.Chain) { c.FailSimulate = errors.New("simulacao recusada") },
		"FALHA INJETADA: envio":         func(c *anchortest.Chain) { c.FailSend = errors.New("envio recusado") },
		"FALHA INJETADA: status":        func(c *anchortest.Chain) { c.StatusError = errors.New("status fora") },
		"FALHA INJETADA: erro on-chain": func(c *anchortest.Chain) { c.OnChainErr = "InstructionError" },
	}
	for nome, mut := range cases {
		f := newFixture(t)
		mut(f.chain)
		rec := f.record(t, "dec_a_req-00000001", "decision")
		if _, err := f.svc.AnchorRecord(ctx, rec); err == nil {
			t.Errorf("%s: esperava erro", nome)
		}
		if _, err := f.st.GetEvidence(ctx, anchor.AnchorID(rec.ID)); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: sem confirmacao nao pode haver registro de ancora (%v)", nome, err)
		}
	}
}

func TestSemConfirmacaoNoPrazoNaoGravaAncora(t *testing.T) {
	f := newFixture(t)
	f.chain.NeverConfirm = true
	rec := f.record(t, "dec_a_req-00000001", "decision")
	_, err := f.svc.AnchorRecord(ctx, rec)
	if !errors.Is(err, anchor.ErrNotConfirmed) {
		t.Fatalf("esperava ErrNotConfirmed, veio %v", err)
	}
	if _, err := f.st.GetEvidence(ctx, anchor.AnchorID(rec.ID)); !errors.Is(err, store.ErrNotFound) {
		t.Error("processed nao e confirmacao: nao pode gravar ancora")
	}
}

func TestEsperaAConfirmacaoComPolling(t *testing.T) {
	f := newFixture(t)
	f.chain.ConfirmAfter = 3
	rec := f.record(t, "dec_a_req-00000001", "decision")
	if _, err := f.svc.AnchorRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if f.chain.StatusCalls != 4 {
		t.Errorf("consultas de status: %d, esperado 4", f.chain.StatusCalls)
	}
}

func TestAncoraPendentesEmOrdemEParaNoErro(t *testing.T) {
	f := newFixture(t)
	f.record(t, "dec_a_req-00000001", "decision")
	f.record(t, "dec_a_req-00000002", "decision")
	f.record(t, "pol_0123456789abcdef", "policy_change")
	f.record(t, "outro_tipo_01", "execution") // nao ancoravel
	n, err := f.svc.AnchorPending(ctx)
	if err != nil || n != 3 || f.chain.Sent != 3 {
		t.Fatalf("n=%d sent=%d err=%v", n, f.chain.Sent, err)
	}
	if n, err := f.svc.AnchorPending(ctx); err != nil || n != 0 || f.chain.Sent != 3 {
		t.Fatalf("segunda rodada nao ancora de novo: n=%d sent=%d %v", n, f.chain.Sent, err)
	}
	// Novo registro com a rede fora: para no primeiro erro, sem martelar.
	f.record(t, "dec_a_req-00000003", "decision")
	f.record(t, "dec_a_req-00000004", "decision")
	f.chain.FailSend = errors.New("rede fora")
	if n, err := f.svc.AnchorPending(ctx); err == nil || n != 0 || f.chain.Sent != 3 {
		t.Fatalf("esperava parar no primeiro erro: n=%d err=%v", n, err)
	}
	f.chain.FailSend = nil
	if n, err := f.svc.AnchorPending(ctx); err != nil || n != 2 {
		t.Fatalf("recuperacao: n=%d %v", n, err)
	}
}

func TestKeypairQueNaoEArquivoRegularEhRecusado(t *testing.T) {
	dir := t.TempDir() // 0700: passa na checagem de permissao, entao so o tipo recusa
	_, err := anchor.LoadKeypair(dir)
	if !errors.Is(err, anchor.ErrKeypair) || !strings.Contains(err.Error(), "arquivo regular") {
		t.Fatalf("esperava recusa por tipo, veio %v", err)
	}
}
