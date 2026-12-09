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

// ---------- memo format ----------

func TestMemoRoundTrip(t *testing.T) {
	m, err := anchor.MemoText(h64, "dec_agent-a_req-00000001")
	if err != nil || m != "scb1:"+h64+":dec_agent-a_req-00000001" {
		t.Fatalf("%q %v", m, err)
	}
	h, id, err := anchor.ParseMemo(m)
	if err != nil || h != h64 || id != "dec_agent-a_req-00000001" {
		t.Fatalf("%q %q %v", h, id, err)
	}
	// The largest allowed id fits with room to spare under the ceiling.
	long := strings.Repeat("a", 200)
	if m, err := anchor.MemoText(h64, long); err != nil || len(m) > anchor.MaxMemoBytes {
		t.Fatalf("max id: %d %v", len(m), err)
	}
}

func TestMemoRefusesBadFormats(t *testing.T) {
	for _, c := range []struct{ h, id string }{
		{"abc", "x"}, {strings.ToUpper(h64), "x"}, {h64, ""}, {h64, "a:b"}, {h64, "a b"},
		{h64, strings.Repeat("a", 201)}, {h64, "-x"}, {h64, "x\n"}, {h64, "é"},
	} {
		if _, err := anchor.MemoText(c.h, c.id); !errors.Is(err, anchor.ErrMemo) {
			t.Errorf("%+v: expected ErrMemo, got %v", c, err)
		}
	}
	for _, s := range []string{"", "scb1", "scb1:x:y", "scb2:" + h64 + ":x", "scb1:" + h64 + ":x:y", "scb1:" + h64 + ":", " scb1:" + h64 + ":x", "scb1:" + h64 + ":x "} {
		if _, _, err := anchor.ParseMemo(s); !errors.Is(err, anchor.ErrMemo) {
			t.Errorf("%q: expected ErrMemo, got %v", s, err)
		}
	}
}

// ---------- keypair ----------

func TestKeypairRequiresClosedPermissions(t *testing.T) {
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
	for name, mode := range map[string]os.FileMode{"group": 0o640, "others": 0o604, "open": 0o644} {
		_, err := anchor.LoadKeypair(write(name+".json", mode, content))
		if !errors.Is(err, anchor.ErrKeypair) {
			t.Errorf("%s: expected ErrKeypair, got %v", name, err)
		}
	}
	_, err := anchor.LoadKeypair(write("junk.json", 0o600, "not a keypair"))
	if !errors.Is(err, anchor.ErrKeypair) || strings.Contains(err.Error(), "not a keypair") {
		t.Errorf("invalid format: %v", err)
	}
	if _, err := anchor.LoadKeypair(filepath.Join(dir, "does-not-exist.json")); !errors.Is(err, anchor.ErrKeypair) {
		t.Errorf("missing: %v", err)
	}
	if _, err := anchor.LoadKeypair(dir); !errors.Is(err, anchor.ErrKeypair) {
		t.Errorf("folder: %v", err)
	}
	// The error message never contains bytes of the key.
	_, err = anchor.LoadKeypair(write("open2.json", 0o644, content))
	if err != nil && strings.Contains(err.Error(), nums[0]+","+nums[1]) {
		t.Error("error leaked keypair content")
	}
}

// ---------- RPC URL ----------

func TestRPCURL(t *testing.T) {
	for _, bad := range []string{"", "x", "http://api.devnet.solana.com", "ftp://x.com", "https://user:pw@x.com", "https://x.com/#frag", "https://"} { // secrets-scan:allow
		if _, err := anchor.CheckRPCURL(bad); !errors.Is(err, anchor.ErrRPCURL) {
			t.Errorf("%q should be refused: %v", bad, err)
		}
	}
	for _, ok := range []string{"https://api.devnet.solana.com", "https://provider.example/v2/KEY?x=1", "http://127.0.0.1:8899", "http://localhost:8899", "http://[::1]:8899"} {
		if _, err := anchor.CheckRPCURL(ok); err != nil {
			t.Errorf("%q should pass: %v", ok, err)
		}
	}
}

// The provider key may be in the path or the query: it must never appear in an error.
func TestRPCErrorDoesNotLeakTheURL(t *testing.T) {
	c, err := anchor.NewRPCChain("http://127.0.0.1:1/secret-in-path-123?api-key=secret-in-query-456") // secrets-scan:allow
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := c.LatestBlockhash(cctx); err == nil {
		t.Fatal("expected a connection error")
	} else if s := err.Error(); strings.Contains(s, "secret-in-path-123") || strings.Contains(s, "secret-in-query-456") {
		t.Fatalf("the URL leaked in the error: %s", s)
	}
	if _, err := c.Transaction(cctx, solana.Signature{}); err == nil || strings.Contains(err.Error(), "secret-") {
		t.Fatalf("Transaction: %v", err)
	}
}

// ---------- service ----------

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

func TestAnchorStoresSignedMemoAndRecord(t *testing.T) {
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
		t.Errorf("anchor body: %+v", b)
	}
	// The transaction sent has exactly 1 Memo instruction with the text, signed by the gateway.
	sig := solana.MustSignatureFromBase58(b["signature"].(string))
	info, err := f.chain.Transaction(ctx, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := info.Tx.VerifySignatures(); err != nil {
		t.Fatal(err)
	}
	if !info.Tx.IsSigner(f.key.PublicKey()) || len(info.Tx.Message.Instructions) != 1 {
		t.Fatalf("unexpected transaction: %+v", info.Tx.Message)
	}
	ix := info.Tx.Message.Instructions[0]
	if !info.Tx.Message.AccountKeys[ix.ProgramIDIndex].Equals(memo.ProgramID) || string(ix.Data) != wantMemo {
		t.Errorf("instruction: program %s data %q", info.Tx.Message.AccountKeys[ix.ProgramIDIndex], ix.Data)
	}
	// The anchor record is valid evidence.
	got, err := f.st.GetEvidence(ctx, anc.ID)
	if err != nil || got.Hash != anc.Hash {
		t.Fatalf("%v", err)
	}
}

func TestAnchorIsIdempotent(t *testing.T) {
	f := newFixture(t)
	rec := f.record(t, "dec_a_req-00000001", "decision")
	a, _ := f.svc.AnchorRecord(ctx, rec)
	b, err := f.svc.AnchorRecord(ctx, rec)
	if err != nil || b.Hash != a.Hash || f.chain.Sent != 1 {
		t.Fatalf("a second anchor cannot send again: sent=%d %v", f.chain.Sent, err)
	}
}

func TestDoesNotAnchorATamperedRecordNorAnAnchor(t *testing.T) {
	f := newFixture(t)
	rec := f.record(t, "dec_a_req-00000001", "decision")
	rec.Body["n"] = int64(2) // modified after sealing
	if _, err := f.svc.AnchorRecord(ctx, rec); err == nil || f.chain.Sent != 0 {
		t.Fatalf("a tampered record cannot be anchored: %v sent=%d", err, f.chain.Sent)
	}
	anc, _ := evidence.New("anc_x", anchor.TypeAnchor, *f.now, "", map[string]any{})
	if _, err := f.svc.AnchorRecord(ctx, anc); err == nil {
		t.Error("an anchor record is not anchored")
	}
}

func TestNetworkFailuresDoNotStoreAnAnchor(t *testing.T) {
	cases := map[string]func(c *anchortest.Chain){
		"INJECTED FAILURE: blockhash":      func(c *anchortest.Chain) { c.FailBlockhash = errors.New("network down") },
		"INJECTED FAILURE: simulation":     func(c *anchortest.Chain) { c.FailSimulate = errors.New("simulation refused") },
		"INJECTED FAILURE: send":           func(c *anchortest.Chain) { c.FailSend = errors.New("send refused") },
		"INJECTED FAILURE: status":         func(c *anchortest.Chain) { c.StatusError = errors.New("status down") },
		"INJECTED FAILURE: on-chain error": func(c *anchortest.Chain) { c.OnChainErr = "InstructionError" },
	}
	for name, mut := range cases {
		f := newFixture(t)
		mut(f.chain)
		rec := f.record(t, "dec_a_req-00000001", "decision")
		if _, err := f.svc.AnchorRecord(ctx, rec); err == nil {
			t.Errorf("%s: expected an error", name)
		}
		if _, err := f.st.GetEvidence(ctx, anchor.AnchorID(rec.ID)); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: without confirmation there can be no anchor record (%v)", name, err)
		}
	}
}

func TestNoConfirmationInTimeDoesNotStoreAnAnchor(t *testing.T) {
	f := newFixture(t)
	f.chain.NeverConfirm = true
	rec := f.record(t, "dec_a_req-00000001", "decision")
	_, err := f.svc.AnchorRecord(ctx, rec)
	if !errors.Is(err, anchor.ErrNotConfirmed) {
		t.Fatalf("expected ErrNotConfirmed, got %v", err)
	}
	if _, err := f.st.GetEvidence(ctx, anchor.AnchorID(rec.ID)); !errors.Is(err, store.ErrNotFound) {
		t.Error("processed is not confirmation: it cannot store an anchor")
	}
}

func TestWaitsForConfirmationWithPolling(t *testing.T) {
	f := newFixture(t)
	f.chain.ConfirmAfter = 3
	rec := f.record(t, "dec_a_req-00000001", "decision")
	if _, err := f.svc.AnchorRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if f.chain.StatusCalls != 4 {
		t.Errorf("status queries: %d, expected 4", f.chain.StatusCalls)
	}
}

func TestAnchorPendingInOrderAndStopsOnError(t *testing.T) {
	f := newFixture(t)
	f.record(t, "dec_a_req-00000001", "decision")
	f.record(t, "dec_a_req-00000002", "decision")
	f.record(t, "pol_0123456789abcdef", "policy_change")
	f.record(t, "other_type_01", "execution") // not anchorable
	n, err := f.svc.AnchorPending(ctx)
	if err != nil || n != 3 || f.chain.Sent != 3 {
		t.Fatalf("n=%d sent=%d err=%v", n, f.chain.Sent, err)
	}
	if n, err := f.svc.AnchorPending(ctx); err != nil || n != 0 || f.chain.Sent != 3 {
		t.Fatalf("a second round does not anchor again: n=%d sent=%d %v", n, f.chain.Sent, err)
	}
	// New record with the network down: stops at the first error, without hammering.
	f.record(t, "dec_a_req-00000003", "decision")
	f.record(t, "dec_a_req-00000004", "decision")
	f.chain.FailSend = errors.New("network down")
	if n, err := f.svc.AnchorPending(ctx); err == nil || n != 0 || f.chain.Sent != 3 {
		t.Fatalf("expected to stop at the first error: n=%d err=%v", n, err)
	}
	f.chain.FailSend = nil
	if n, err := f.svc.AnchorPending(ctx); err != nil || n != 2 {
		t.Fatalf("recovery: n=%d %v", n, err)
	}
}

func TestKeypairThatIsNotARegularFileIsRefused(t *testing.T) {
	dir := t.TempDir() // 0700: passes the permission check, so only the type refuses
	_, err := anchor.LoadKeypair(dir)
	if !errors.Is(err, anchor.ErrKeypair) || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected refusal by type, got %v", err)
	}
}
