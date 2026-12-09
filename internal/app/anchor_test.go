package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/anchor/anchortest"
	"circuitbreaker/internal/verify"
)

const rpcWithSecret = "https://rpc.example.invalid/v2/PROVIDER-SECRET-123"

func writeKeypair(t *testing.T, dir string, mode os.FileMode) (solana.PrivateKey, string) {
	t.Helper()
	key, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]int, len(key))
	for i, b := range key {
		raw[i] = int(b)
	}
	data, _ := json.Marshal(raw)
	p := filepath.Join(dir, "gw.json")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return key, p
}

func anchorEnv(key solana.PrivateKey, path string) map[string]string {
	return map[string]string{"COINGECKO_API_KEY": fakeKey, "CB_ANCHOR": "1", "SOLANA_RPC_URL": rpcWithSecret,
		"GATEWAY_KEYPAIR_PATH": path, "CB_ANCHOR_PUBKEY": key.PublicKey().String()}
}

func TestAnchoringOffByDefault(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"COINGECKO_API_KEY": fakeKey}))
	if err != nil || c.Anchor {
		t.Fatalf("anchor=%v err=%v", c.Anchor, err)
	}
}

func TestLoadConfigAnchoringRefuses(t *testing.T) {
	key, p := writeKeypair(t, t.TempDir(), 0o600)
	good := anchorEnv(key, p)
	if c, err := LoadConfig(env(good)); err != nil || !c.Anchor || c.AnchorEvery <= 0 {
		t.Fatalf("valid config refused: %v", err)
	}
	cases := map[string]func(m map[string]string){
		"invalid value":   func(m map[string]string) { m["CB_ANCHOR"] = "yes" },
		"no RPC":          func(m map[string]string) { delete(m, "SOLANA_RPC_URL") },
		"no keypair":      func(m map[string]string) { delete(m, "GATEWAY_KEYPAIR_PATH") },
		"no public key":   func(m map[string]string) { delete(m, "CB_ANCHOR_PUBKEY") },
		"bad public key":  func(m map[string]string) { m["CB_ANCHOR_PUBKEY"] = "xx" },
		"RPC without TLS": func(m map[string]string) { m["SOLANA_RPC_URL"] = "http://rpc.example.invalid/PROVIDER-SECRET-123" },
		"RPC with password": func(m map[string]string) {
			m["SOLANA_RPC_URL"] = "https://u:PROVIDER-SECRET-123@rpc.example.invalid" // secrets-scan:allow
		},
	}
	for name, mut := range cases {
		m := anchorEnv(key, p)
		mut(m)
		_, err := LoadConfig(env(m))
		if !errors.Is(err, ErrConfig) {
			t.Errorf("%s: expected ErrConfig, got %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), "PROVIDER-SECRET") {
			t.Errorf("%s: the error leaked the URL secret: %v", name, err)
		}
	}
}

func TestConfigWithAnchoringDoesNotPrintTheRPC(t *testing.T) {
	key, p := writeKeypair(t, t.TempDir(), 0o600)
	c, err := LoadConfig(env(anchorEnv(key, p)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{c.RPCURL.String(), strings.TrimSpace(fmtAll(c))} {
		if strings.Contains(s, "PROVIDER-SECRET") {
			t.Fatalf("Config printed the RPC URL: %s", s)
		}
	}
	if string(c.RPCURL) != rpcWithSecret {
		t.Error("the real value must remain accessible through the explicit conversion")
	}
}

func fmtAll(c Config) string {
	var b bytes.Buffer
	l := log.New(&b, "", 0)
	l.Printf("%v %+v %#v", c, c, c)
	return b.String()
}

func fakeChain(t *testing.T) *anchortest.Chain {
	t.Helper()
	ch := anchortest.New()
	old := newChain
	newChain = func(string) (anchor.Chain, error) { return ch, nil }
	t.Cleanup(func() { newChain = old })
	return ch
}

func TestStartupRefusesKeypairWithOpenPermission(t *testing.T) {
	f := newFixture(t)
	fakeChain(t)
	key, p := writeKeypair(t, f.dir, 0o644)
	f.cfg.Anchor, f.cfg.RPCURL, f.cfg.KeypairPath, f.cfg.AnchorPubkey = true, rpcWithSecret, p, key.PublicKey().String()
	if _, err := Build(context.Background(), f.cfg, quiet(), nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected refusal, got %v", err)
	}
}

func TestStartupRefusesKeypairThatDoesNotMatchThePublicKey(t *testing.T) {
	f := newFixture(t)
	fakeChain(t)
	_, p := writeKeypair(t, f.dir, 0o600)
	other, _ := solana.NewRandomPrivateKey()
	f.cfg.Anchor, f.cfg.RPCURL, f.cfg.KeypairPath, f.cfg.AnchorPubkey = true, rpcWithSecret, p, other.PublicKey().String()
	if _, err := Build(context.Background(), f.cfg, quiet(), nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("expected refusal, got %v", err)
	}
}

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *safeBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// The decision is born, the background loop anchors it, and verify checks it end to end.
func TestGatewayAnchorsInTheBackgroundAndVerifyChecksIt(t *testing.T) {
	f := newFixture(t)
	ch := fakeChain(t)
	key, p := writeKeypair(t, f.dir, 0o600)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	f.cfg.Listen = l.Addr().String()
	l.Close()
	f.cfg.Anchor, f.cfg.RPCURL, f.cfg.KeypairPath, f.cfg.AnchorPubkey = true, rpcWithSecret, p, key.PublicKey().String()
	f.cfg.AnchorEvery = 20 * time.Millisecond
	logs := &safeBuf{}
	a, err := Build(context.Background(), f.cfg, log.New(logs, "", 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()

	var code int
	var out map[string]any
	for i := 0; i < 100; i++ {
		code, out = postOnce(t, "http://"+f.cfg.Listen, f.token, solBody("req-00000001", "500000000"))
		if code != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code != 200 || out["verdict"] != "APPROVE" {
		t.Fatalf("%d %v", code, out)
	}
	decID := "dec_agent-a_req-00000001"
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := a.Store.GetEvidence(context.Background(), anchor.AnchorID(decID)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the anchor did not appear; logs:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not shut down with anchoring on")
	}
	rep := verify.Verify(context.Background(), a.Store, decID, verify.Options{Chain: ch, Signer: key.PublicKey()})
	if rep.Verdict() != verify.Verified {
		t.Fatalf("verdict %s: %+v", rep.Verdict(), rep.Checks)
	}
	if strings.Contains(logs.String(), "PROVIDER-SECRET") {
		t.Fatal("log leaked the RPC URL")
	}
}

// A network outage does not take the gateway down: the decision still counts and the anchor stays pending.
func TestNetworkOutageDoesNotTakeTheGatewayDown(t *testing.T) {
	f := newFixture(t)
	ch := fakeChain(t)
	ch.FailBlockhash = errors.New("INJECTED FAILURE: network down " + rpcWithSecret)
	key, p := writeKeypair(t, f.dir, 0o600)
	f.cfg.Anchor, f.cfg.RPCURL, f.cfg.KeypairPath, f.cfg.AnchorPubkey = true, rpcWithSecret, p, key.PublicKey().String()
	f.cfg.AnchorEvery = 20 * time.Millisecond
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	srv := httptest.NewServer(a.Handler)
	defer srv.Close()
	if code, r := post(t, srv.URL, f.token, solBody("req-00000001", "500000000")); code != 200 || r["verdict"] != "APPROVE" {
		t.Fatalf("%d %v", code, r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	a.anchorLoop(ctx) // several rounds, all fail, none takes it down
	if _, err := a.Store.GetEvidence(context.Background(), anchor.AnchorID("dec_agent-a_req-00000001")); err == nil {
		t.Fatal("there can be no anchor without confirmation")
	}
}

func TestLoadConfigRequestLimit(t *testing.T) {
	base := map[string]string{"COINGECKO_API_KEY": fakeKey}
	if c, err := LoadConfig(env(base)); err != nil || c.RatePerMinute != 0 {
		t.Fatalf("default: %v %v", c.RatePerMinute, err)
	}
	base["CB_RATE_PER_MINUTE"] = "120"
	if c, err := LoadConfig(env(base)); err != nil || c.RatePerMinute != 120 {
		t.Fatalf("120: %v %v", c.RatePerMinute, err)
	}
	for _, v := range []string{"0", "-5", "abc", "6001", "1.5", " "} {
		base["CB_RATE_PER_MINUTE"] = v
		_, err := LoadConfig(env(base))
		if v == " " {
			if err != nil {
				t.Errorf("a space counts as empty: %v", err)
			}
			continue
		}
		if !errors.Is(err, ErrConfig) {
			t.Errorf("%q should be refused, got %v", v, err)
		}
	}
}
