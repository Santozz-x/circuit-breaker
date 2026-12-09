package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/anchor/anchortest"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/store"
)

const secretURL = "https://rpc.example.invalid/v2/PROVIDER-SECRET-123"

type env struct {
	t     *testing.T
	dir   string
	db    string
	key   solana.PrivateKey
	kpath string
	chain *anchortest.Chain
	vars  map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), chain: anchortest.New()}
	e.db = filepath.Join(e.dir, "d.db")
	e.key, _ = solana.NewRandomPrivateKey()
	e.kpath = filepath.Join(e.dir, "gw.json")
	raw := make([]int, len(e.key))
	for i, b := range e.key {
		raw[i] = int(b)
	}
	data, _ := json.Marshal(raw)
	if err := os.WriteFile(e.kpath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(e.db)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := evidence.New("pol_abc", "policy_change", time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), "", map[string]any{"x": int64(1)})
	if err := st.AppendEvidence(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	st.Close()
	e.vars = map[string]string{"CB_DB": e.db, "SOLANA_RPC_URL": secretURL, "GATEWAY_KEYPAIR_PATH": e.kpath,
		"CB_ANCHOR_PUBKEY": e.key.PublicKey().String()}
	old := newChain
	newChain = func(string) (anchor.Chain, error) { return e.chain, nil }
	t.Cleanup(func() { newChain = old })
	return e
}

// hex returns the private key bytes in hexadecimal, to look for a leak.
func hex(k solana.PrivateKey) string { return fmt.Sprintf("%x", []byte(k)) }

func (e *env) run(args ...string) (int, string) {
	var out, errw bytes.Buffer
	code := run(context.Background(), args, func(k string) string { return e.vars[k] }, &out, &errw)
	all := out.String() + errw.String()
	if strings.Contains(all, secretURL) || strings.Contains(all, "PROVIDER-SECRET") || strings.Contains(all, hex(e.key)) || strings.Contains(all, e.key.String()) {
		e.t.Fatalf("output leaked the RPC URL or the private key:\n%s", all)
	}
	return code, all
}

func TestAnchorsAndVerifiesEndToEnd(t *testing.T) {
	e := newEnv(t)
	if code, out := e.run("anchor"); code != 0 || !strings.Contains(out, "anchors stored: 1") {
		t.Fatalf("anchor: %d\n%s", code, out)
	}
	// Idempotent: the second run does not anchor again.
	if code, out := e.run("anchor"); code != 0 || !strings.Contains(out, "anchors stored: 0") || e.chain.Sent != 1 {
		t.Fatalf("anchor 2: %d sent=%d\n%s", code, e.chain.Sent, out)
	}
	if code, out := e.run("verify", "pol_abc"); code != 0 || !strings.Contains(out, "verdict: VERIFIED") {
		t.Fatalf("verify online: %d\n%s", code, out)
	}
	code, out := e.run("verify", "pol_abc", "--offline")
	if code != 0 || !strings.Contains(out, "VERIFIED_OFFLINE") || !strings.Contains(out, "warning") {
		t.Fatalf("verify offline: %d\n%s", code, out)
	}
}

func TestVerifyWithoutAnchorIsIncomplete(t *testing.T) {
	e := newEnv(t)
	if code, out := e.run("verify", "pol_abc"); code != 2 || !strings.Contains(out, "INCOMPLETE") {
		t.Fatalf("%d\n%s", code, out)
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	e := newEnv(t)
	e.run("anchor")
	db, err := sql.Open("sqlite", "file:"+e.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tr := range []string{"evidence_no_update"} {
		if _, err := db.Exec("DROP TRIGGER " + tr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE evidence SET record = replace(record, '"x":1', '"x":2') WHERE id = 'pol_abc'`); err != nil {
		t.Fatal(err)
	}
	if code, out := e.run("verify", "pol_abc", "--offline"); code != 1 || !strings.Contains(out, "FAILED") {
		t.Fatalf("%d\n%s", code, out)
	}
}

func TestVerifyRequiresTheExpectedPublicKey(t *testing.T) {
	e := newEnv(t)
	delete(e.vars, "CB_ANCHOR_PUBKEY")
	if code, _ := e.run("verify", "pol_abc", "--offline"); code != 2 {
		t.Fatalf("without CB_ANCHOR_PUBKEY it should refuse, code %d", code)
	}
	e.vars["CB_ANCHOR_PUBKEY"] = "this-is-not-valid-base58-!!"
	if code, _ := e.run("verify", "pol_abc", "--offline"); code != 2 {
		t.Fatalf("an invalid key should refuse, code %d", code)
	}
}

func TestVerifyOnlineRequiresRPC(t *testing.T) {
	e := newEnv(t)
	delete(e.vars, "SOLANA_RPC_URL")
	if code, _ := e.run("verify", "pol_abc"); code != 2 {
		t.Fatalf("code %d", code)
	}
}

func TestAnchorRefusesKeypairWithOpenPermission(t *testing.T) {
	e := newEnv(t)
	if err := os.Chmod(e.kpath, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.run("anchor"); code != 1 || e.chain.Sent != 0 {
		t.Fatalf("code %d sent=%d", code, e.chain.Sent)
	}
}

func TestAnchorRefusesKeypairThatDoesNotMatchThePublicKey(t *testing.T) {
	e := newEnv(t)
	other, _ := solana.NewRandomPrivateKey()
	e.vars["CB_ANCHOR_PUBKEY"] = other.PublicKey().String()
	if code, _ := e.run("anchor"); code != 1 || e.chain.Sent != 0 {
		t.Fatalf("code %d sent=%d", code, e.chain.Sent)
	}
}

func TestDoesNotCreateADatabaseThatDoesNotExist(t *testing.T) {
	e := newEnv(t)
	e.vars["CB_DB"] = filepath.Join(e.dir, "does-not-exist.db")
	if code, _ := e.run("verify", "pol_abc", "--offline"); code != 2 {
		t.Fatalf("code %d", code)
	}
	if code, _ := e.run("anchor"); code != 1 {
		t.Fatalf("code %d", code)
	}
	if _, err := os.Stat(e.vars["CB_DB"]); err == nil {
		t.Fatal("the database was created by mistake")
	}
}

func TestUsage(t *testing.T) {
	e := newEnv(t)
	for _, a := range [][]string{{}, {"nothing"}, {"verify"}, {"verify", "a", "b"}, {"verify", "--x"}, {"anchor", "x"}, {"token"}} {
		if code, _ := e.run(a...); code != 2 {
			t.Errorf("%v: code %d", a, code)
		}
	}
}

func TestNewToken(t *testing.T) {
	e := newEnv(t)
	code, out := e.run("token", "new")
	if code != 0 || !strings.Contains(out, "token_sha256:") {
		t.Fatalf("%d\n%s", code, out)
	}
}
