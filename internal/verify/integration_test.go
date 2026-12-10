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

// Anchors for real on devnet and verifies back through the network. It costs
// only the fee (5000 lamports). It refuses to run if the RPC is not devnet:
// it never spends on mainnet.
func TestDevnetAnchorsAndVerifies(t *testing.T) {
	rpcURL, keyPath := os.Getenv("SOLANA_RPC_URL"), os.Getenv("GATEWAY_KEYPAIR_PATH")
	if rpcURL == "" || keyPath == "" {
		t.Skip("SOLANA_RPC_URL and GATEWAY_KEYPAIR_PATH not set")
	}
	u, err := anchor.CheckRPCURL(rpcURL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u.Hostname(), "devnet") && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
		t.Fatal("the RPC is not devnet; refused so as not to spend on mainnet")
	}
	key, err := anchor.LoadKeypair(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := os.Getenv("CB_ANCHOR_PUBKEY"); want != "" && key.PublicKey().String() != want {
		t.Fatal("the keypair is not the one in CB_ANCHOR_PUBKEY")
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
	rec, err := evidence.New(id, "policy_change", time.Now().UTC(), "", map[string]any{"note": "devnet integration test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvidence(ctx, rec); err != nil {
		t.Fatal(err)
	}
	svc := &anchor.Service{Chain: chain, Signer: key, Ledger: st, Cluster: "devnet"}
	anc, err := svc.AnchorRecord(ctx, rec)
	if err != nil {
		t.Fatalf("anchoring: %v", err)
	}
	t.Logf("anchored: signature %v slot %v confirmation %v", anc.Body["signature"], anc.Body["slot"], anc.Body["confirmation"])

	// The network may take a moment to serve the already confirmed transaction.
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
		t.Fatalf("verdict %s", rep.Verdict())
	}
}
