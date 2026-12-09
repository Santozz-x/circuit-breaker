//go:build integration

package verify_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
)

// Ancora de verdade na devnet e verifica de volta pela rede. Custa so a taxa
// (5000 lamports). Recusa rodar se o RPC nao for devnet: nunca gasta na mainnet.
func TestDevnetAncoraEVerifica(t *testing.T) {
	rpcURL, keyPath := os.Getenv("SOLANA_RPC_URL"), os.Getenv("GATEWAY_KEYPAIR_PATH")
	if rpcURL == "" || keyPath == "" {
		t.Skip("SOLANA_RPC_URL e GATEWAY_KEYPAIR_PATH nao definidos")
	}
	u, err := anchor.CheckRPCURL(rpcURL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u.Hostname(), "devnet") && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
		t.Fatal("o RPC nao e devnet; recusado para nao gastar na mainnet")
	}
	key, err := anchor.LoadKeypair(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := os.Getenv("CB_ANCHOR_PUBKEY"); want != "" && key.PublicKey().String() != want {
		t.Fatal("o keypair nao e o de CB_ANCHOR_PUBKEY")
	}
	chain, err := anchor.NewRPCChain(rpcURL)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "i.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id := fmt.Sprintf("pol_integ_%d", time.Now().UnixMilli())
	rec, err := evidence.New(id, "policy_change", time.Now().UTC(), "", map[string]any{"note": "teste de integracao devnet"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvidence(ctx, rec); err != nil {
		t.Fatal(err)
	}
	svc := &anchor.Service{Chain: chain, Signer: key, Ledger: st, Cluster: "devnet"}
	anc, err := svc.AnchorRecord(ctx, rec)
	if err != nil {
		t.Fatalf("ancorar: %v", err)
	}
	t.Logf("ancorado: assinatura %v slot %v confirmacao %v", anc.Body["signature"], anc.Body["slot"], anc.Body["confirmation"])

	// A rede pode levar um instante para servir a transacao ja confirmada.
	var rep verify.Report
	for i := 0; i < 10; i++ {
		rep = verify.Verify(ctx, st, id, verify.Options{Chain: chain, Signer: key.PublicKey()})
		if rep.Verdict() != verify.Incomplete {
			break
		}
		time.Sleep(2 * time.Second)
	}
	for _, c := range rep.Checks {
		t.Logf("[%s] %s: %s", c.Status, c.Name, c.Detail)
	}
	if rep.Verdict() != verify.Verified {
		t.Fatalf("veredito %s", rep.Verdict())
	}
}
