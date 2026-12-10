package executor_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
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
	"circuitbreaker/internal/app"
	"circuitbreaker/internal/executor"
	"circuitbreaker/internal/gateway"
	"circuitbreaker/internal/store"
	"circuitbreaker/internal/verify"
)

const (
	cgKey = "CG-TEST-not-a-real-key-exe"
	dest  = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	dest2 = "11111111111111111111111111111112"
	wSOL  = "So11111111111111111111111111111111111111112"
)

const policyDoc = `schema_version: 1
name: demo
version: 1
limits:
  per_operation_usd: "50"
  daily_usd: "500"
assets:
  - SOL
destinations:
  - ` + dest + `
  - ` + dest2 + `
data:
  max_age_seconds: 60
  max_future_skew_seconds: 5
authorization:
  validity_seconds: 120
`

// devnet is the fake network with the devnet identity. The hooks inject the
// failures the executor has to survive.
type devnet struct {
	*anchortest.Chain
	genesis     string
	sendThenErr bool // the transaction lands, and the caller still gets an error
	dropSend    bool // Send "succeeds" but nothing reaches the network
	swap        func(*solana.Transaction)
}

func (d *devnet) GenesisHash(context.Context) (solana.Hash, error) {
	return solana.MustHashFromBase58(d.genesis), nil
}

func (d *devnet) Send(ctx context.Context, tx *solana.Transaction) (solana.Signature, error) {
	if d.dropSend {
		return tx.Signatures[0], nil
	}
	sig, err := d.Chain.Send(ctx, tx)
	if err == nil && d.sendThenErr {
		return solana.Signature{}, errors.New("connection reset")
	}
	if err == nil && d.swap != nil {
		d.Chain.Tamper(sig, func(i *anchor.TxInfo) {
			cp := *i.Tx
			d.swap(&cp)
			i.Tx = &cp
		})
	}
	return sig, err
}

type world struct {
	t     *testing.T
	ctx   context.Context
	app   *app.App
	srv   *httptest.Server
	token string
	chain *devnet
	gw    solana.PrivateKey
	svc   *anchor.Service
	ex    *executor.Executor
	skew  time.Duration // moves the executor clock
	n     int
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	cg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{%q:{"usd":60,"last_updated_at":%d}}`, wSOL, time.Now().Unix()-5)
	}))
	t.Cleanup(cg.Close)
	token, hash, _ := gateway.GenerateToken()
	cfg := app.Config{
		Listen: "127.0.0.1:0", DBPath: filepath.Join(dir, "data", "cb.db"),
		PolicyPath: filepath.Join(dir, "policy.yaml"), AssetsPath: filepath.Join(dir, "assets.json"),
		AgentsPath: filepath.Join(dir, "agents.yaml"), BaseURL: cg.URL, APIKey: app.Secret(cgKey),
	}
	assets, err := os.ReadFile("../../config/assets.example.json")
	if err != nil {
		t.Fatal(err)
	}
	for p, data := range map[string][]byte{
		cfg.PolicyPath: []byte(policyDoc), cfg.AssetsPath: assets,
		cfg.AgentsPath: []byte(fmt.Sprintf("schema_version: 1\nagents:\n  - id: agent-a\n    token_sha256: %q\n", hash)),
	} {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := app.Build(context.Background(), cfg, log.New(io.Discard, "", 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Store.Close() })
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(srv.Close)

	chain := &devnet{Chain: anchortest.New(), genesis: executor.DevnetGenesis}
	chain.Now = time.Now
	gw := solana.NewWallet().PrivateKey
	journal, err := executor.OpenJournal(filepath.Join(dir, "executor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })

	w := &world{t: t, ctx: context.Background(), app: a, srv: srv, token: token, chain: chain, gw: gw,
		svc: &anchor.Service{Chain: chain.Chain, Signer: gw, Ledger: a.Store}}
	w.ex = &executor.Executor{
		Chain: chain, Key: solana.NewWallet().PrivateKey, GatewayKey: gw.PublicKey(), Evidence: a.Store, Journal: journal,
		Limits:         executor.Limits{MaxLamports: 500_000_000, DailyLamports: 700_000_000, Destinations: []solana.PublicKey{solana.MustPublicKeyFromBase58(dest)}},
		Now:            func() time.Time { return time.Now().Add(w.skew) },
		Sleep:          func(context.Context, time.Duration) error { return nil },
		ConfirmTimeout: 50 * time.Millisecond,
	}
	if err := w.ex.Check(w.ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

// decide asks the gateway and returns the decision id (not anchored yet).
func (w *world) decide(lamports uint64, to, want string) string {
	w.t.Helper()
	w.n++
	req := fmt.Sprintf("req-%08d", w.n)
	body := fmt.Sprintf(`{"request_id":%q,"asset":"SOL","amount":"%d","destination":%q}`, req, lamports, to)
	r, err := http.NewRequest(http.MethodPost, w.srv.URL+"/v1/requests", strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+w.token)
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"verdict":"`+want+`"`) {
		w.t.Fatalf("decision: %d %s", resp.StatusCode, raw)
	}
	return "dec_agent-a_" + req
}

func (w *world) anchor() {
	w.t.Helper()
	if _, err := w.svc.AnchorPending(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

// approved is an anchored APPROVE of 0.5 SOL or the given amount.
func (w *world) approved(lamports uint64) string {
	w.t.Helper()
	id := w.decide(lamports, dest, "APPROVE")
	w.anchor()
	return id
}

func (w *world) state(id string) string {
	w.t.Helper()
	e, err := w.ex.Journal.Get(w.ctx, id)
	if err != nil {
		w.t.Fatal(err)
	}
	if e == nil {
		return ""
	}
	return e.State
}

// refusedWithoutSending runs Execute and requires a refusal that moved nothing.
func (w *world) refusedWithoutSending(id, wantInError string) {
	w.t.Helper()
	before := w.chain.Sent
	_, err := w.ex.Execute(w.ctx, id)
	if !errors.Is(err, executor.ErrRefused) || !strings.Contains(err.Error(), wantInError) {
		w.t.Errorf("want a refusal about %q, got %v", wantInError, err)
	}
	if w.chain.Sent != before {
		w.t.Errorf("something was sent")
	}
}

func (w *world) verify(id string) verify.Report {
	return verify.Verify(w.ctx, w.app.Store, id, verify.Options{Chain: w.chain, Signer: w.gw.PublicKey(), Executor: w.ex.Key.PublicKey()})
}

func check(r verify.Report, name string) verify.Status {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return "absent"
}

// ---------- the happy path ----------

func TestExecutesAnAnchoredApprovalExactlyOnce(t *testing.T) {
	w := newWorld(t)
	id := w.approved(500_000_000)
	if p, err := w.ex.Pending(w.ctx); err != nil || len(p) != 1 || p[0] != id {
		t.Fatalf("pending: %v %v", p, err)
	}
	before := w.chain.Sent
	res, err := w.ex.Execute(w.ctx, id)
	if err != nil || res.State != executor.StateConfirmed || res.Signature == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if w.chain.Sent != before+1 || w.state(id) != executor.StateConfirmed {
		t.Fatalf("sent %d, state %s", w.chain.Sent-before, w.state(id))
	}
	rec, err := w.app.Store.GetEvidence(w.ctx, "exe_"+id)
	if err != nil || rec.Body["status"] != "CONFIRMED" || rec.Body["signature"] != res.Signature {
		t.Fatalf("execution evidence: %v %v", rec, err)
	}
	// What went to the network is exactly the intent.
	info, err := w.chain.Transaction(w.ctx, solana.MustSignatureFromBase58(res.Signature))
	if err != nil {
		t.Fatal(err)
	}
	if err := anchor.CheckTransfer(info.Tx, w.ex.Key.PublicKey(), solana.MustPublicKeyFromBase58(dest), 500_000_000); err != nil {
		t.Fatal(err)
	}
	// Again: refused, nothing more sent.
	w.refusedWithoutSending(id, "already taken")
	if p, _ := w.ex.Pending(w.ctx); len(p) != 0 {
		t.Errorf("still pending: %v", p)
	}
	// The execution is anchored by the gateway wallet and both verify.
	w.anchor()
	for _, x := range []string{id, "exe_" + id} {
		if r := w.verify(x); r.Verdict() != verify.Verified {
			t.Errorf("%s: %s %+v", x, r.Verdict(), r.Checks)
		}
	}
	r := w.verify(id)
	if check(r, "execution_record") != verify.OK || check(r, "execution_chain") != verify.OK {
		t.Errorf("%+v", r.Checks)
	}
}

func TestConcurrentExecutionsSendOnce(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	before := w.chain.Sent
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.ex.Execute(w.ctx, id); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 || w.chain.Sent != before+1 {
		t.Errorf("successes %d, transfers %d", ok, w.chain.Sent-before)
	}
}

// ---------- refusals: nothing may move ----------

func TestRefusals(t *testing.T) {
	w := newWorld(t)
	notAnchored := w.decide(100_000_000, dest, "APPROVE")
	w.refusedWithoutSending(notAnchored, "not yet anchored")
	if p, _ := w.ex.Pending(w.ctx); len(p) != 0 {
		t.Errorf("an unanchored approval is not pending: %v", p)
	}

	blocked := w.decide(1_000_000_000, dest, "BLOCK") // 60 USD > 50
	w.anchor()
	w.refusedWithoutSending(blocked, "verdict")
	w.refusedWithoutSending("dec_agent-a_req-99999999", "no decision")
	w.refusedWithoutSending("pol_x", "no decision")

	// Policy allows dest2, the executor does not.
	other := w.decide(1_000_000, dest2, "APPROVE")
	w.anchor()
	w.refusedWithoutSending(other, "not on the executor list")

	big := w.approved(600_000_000) // 36 USD: the policy allows, the executor limit (0.5 SOL) does not
	w.refusedWithoutSending(big, "above the executor limit")

	expired := w.approved(100_000_000)
	w.skew = 10 * time.Minute
	w.refusedWithoutSending(expired, "validity window")
	w.skew = -10 * time.Minute
	w.refusedWithoutSending(expired, "validity window")
	w.skew = 0
	for _, id := range []string{notAnchored, blocked, other, big, expired} {
		if w.state(id) != "" {
			t.Errorf("%s: a refusal must not occupy the journal: %s", id, w.state(id))
		}
	}
}

// An anchor signed by someone else is not an authorization.
func TestAnchorByAnotherWalletIsRefused(t *testing.T) {
	w := newWorld(t)
	id := w.decide(100_000_000, dest, "APPROVE")
	w.svc.Signer = solana.NewWallet().PrivateKey
	w.anchor()
	w.refusedWithoutSending(id, "verification is FAILED")
}

func TestExecutorDailyLimitIsItsOwn(t *testing.T) {
	w := newWorld(t) // daily 0.7 SOL
	a, b, c := w.approved(400_000_000), w.approved(400_000_000), w.approved(300_000_000)
	if _, err := w.ex.Execute(w.ctx, a); err != nil {
		t.Fatal(err)
	}
	w.refusedWithoutSending(b, "daily limit")
	if _, err := w.ex.Execute(w.ctx, c); err != nil {
		t.Fatalf("0.4 + 0.3 is exactly the ceiling: %v", err)
	}
}

// ---------- failures in the middle ----------

func TestSimulationFailureSendsNothingAndIsFinal(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	w.chain.FailSimulate = errors.New("insufficient funds")
	before := w.chain.Sent
	res, err := w.ex.Execute(w.ctx, id)
	if !errors.Is(err, executor.ErrRefused) || res == nil || res.State != executor.StateFailed || w.chain.Sent != before {
		t.Fatalf("%+v %v", res, err)
	}
	w.chain.FailSimulate = nil
	w.refusedWithoutSending(id, "already taken")
}

// INJECTED FAILURE: the node broadcasts and then the connection dies.
func TestSendErrorAfterBroadcastIsNeverRetriedAndReconciles(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	w.chain.sendThenErr = true
	before := w.chain.Sent
	res, err := w.ex.Execute(w.ctx, id)
	if !errors.Is(err, executor.ErrUnknownOutcome) || res.State != executor.StateSigned || w.state(id) != executor.StateSigned {
		t.Fatalf("%+v %v", res, err)
	}
	w.chain.sendThenErr = false
	w.refusedWithoutSending(id, "already taken")
	out, err := w.ex.Reconcile(w.ctx)
	if err != nil || len(out) != 1 || out[0].State != executor.StateConfirmed {
		t.Fatalf("%+v %v", out, err)
	}
	if w.chain.Sent != before+1 || w.state(id) != executor.StateConfirmed {
		t.Errorf("sent %d, state %s", w.chain.Sent-before, w.state(id))
	}
	if _, err := w.app.Store.GetEvidence(w.ctx, "exe_"+id); err != nil {
		t.Error("reconcile must store the evidence", err)
	}
}

func TestLostTransactionStaysOpenThenIsDeclaredDead(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	w.chain.dropSend = true
	if _, err := w.ex.Execute(w.ctx, id); !errors.Is(err, executor.ErrUnknownOutcome) {
		t.Fatal(err)
	}
	out, err := w.ex.Reconcile(w.ctx)
	if err != nil || out[0].State != executor.StateSigned {
		t.Fatalf("too early to give up: %+v %v", out, err)
	}
	w.skew = 10 * time.Minute
	out, err = w.ex.Reconcile(w.ctx)
	if err != nil || out[0].State != executor.StateFailed || w.state(id) != executor.StateFailed {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestNeverConfirmedStaysUnknown(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	w.chain.NeverConfirm = true
	if _, err := w.ex.Execute(w.ctx, id); !errors.Is(err, executor.ErrUnknownOutcome) {
		t.Fatal(err)
	}
	if _, err := w.app.Store.GetEvidence(w.ctx, "exe_"+id); !errors.Is(err, store.ErrNotFound) {
		t.Error("no evidence of success without confirmation")
	}
	w.skew = 10 * time.Minute // known to the network: never declared dead
	if out, err := w.ex.Reconcile(w.ctx); err != nil || out[0].State != executor.StateSigned {
		t.Errorf("%+v %v", out, err)
	}
	w.chain.NeverConfirm = false
	if out, err := w.ex.Reconcile(w.ctx); err != nil || out[0].State != executor.StateConfirmed {
		t.Errorf("%+v %v", out, err)
	}
}

func TestOnChainFailureIsRecordedAsFailed(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	w.chain.OnChainErr = "InsufficientFundsForRent"
	res, err := w.ex.Execute(w.ctx, id)
	if err == nil || res.State != executor.StateFailed {
		t.Fatalf("%+v %v", res, err)
	}
	rec, err := w.app.Store.GetEvidence(w.ctx, "exe_"+id)
	if err != nil || rec.Body["status"] != "FAILED" {
		t.Fatalf("%v %v", rec, err)
	}
}

// The network shows a transaction that is not the intent: never "confirmed".
func TestDifferentTransactionOnChainIsNotConfirmed(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	w.chain.swap = func(tx *solana.Transaction) {
		in := tx.Message.Instructions[0]
		data := append([]byte(nil), in.Data...)
		data[4]++
		in.Data = data
		tx.Message.Instructions = []solana.CompiledInstruction{in}
	}
	res, err := w.ex.Execute(w.ctx, id)
	if !errors.Is(err, executor.ErrUnknownOutcome) || res.State == executor.StateConfirmed {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestCrashBeforeSigningNeverSends(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	if err := w.ex.Journal.Reserve(w.ctx, id, dest, 100_000_000, 700_000_000, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := w.chain.Sent
	w.refusedWithoutSending(id, "already taken")
	if out, err := w.ex.Reconcile(w.ctx); err != nil || out[0].State != executor.StateReserved {
		t.Fatalf("a recent reservation may belong to a running execution: %+v %v", out, err)
	}
	w.skew = 10 * time.Minute
	if out, err := w.ex.Reconcile(w.ctx); err != nil || out[0].State != executor.StateFailed {
		t.Fatalf("%+v %v", out, err)
	}
	if w.chain.Sent != before {
		t.Error("reconcile must never send")
	}
}

// ---------- verify catches tampering of the execution ----------

func TestVerifyCatchesAnotherSender(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	if _, err := w.ex.Execute(w.ctx, id); err != nil {
		t.Fatal(err)
	}
	r := verify.Verify(w.ctx, w.app.Store, id, verify.Options{Chain: w.chain, Signer: w.gw.PublicKey(), Executor: solana.NewWallet().PublicKey()})
	if r.Verdict() != verify.Failed || check(r, "execution_record") != verify.Fail {
		t.Errorf("%s %+v", r.Verdict(), r.Checks)
	}
	off := verify.Verify(w.ctx, w.app.Store, id, verify.Options{Signer: w.gw.PublicKey()})
	if check(off, "execution_chain") != verify.Skip {
		t.Errorf("offline: %+v", off.Checks)
	}
}

// ---------- startup ----------

func TestCheckRefusesWrongSetups(t *testing.T) {
	w := newWorld(t)
	cases := map[string]func(e *executor.Executor, d *devnet){
		"mainnet":         func(_ *executor.Executor, d *devnet) { d.genesis = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d" },
		"gateway key":     func(e *executor.Executor, _ *devnet) { e.Key = w.gw },
		"no key":          func(e *executor.Executor, _ *devnet) { e.Key = nil },
		"no trust root":   func(e *executor.Executor, _ *devnet) { e.GatewayKey = solana.PublicKey{} },
		"no per-tx limit": func(e *executor.Executor, _ *devnet) { e.Limits.MaxLamports = 0 },
		"no daily limit":  func(e *executor.Executor, _ *devnet) { e.Limits.DailyLamports = 0 },
		"no destinations": func(e *executor.Executor, _ *devnet) { e.Limits.Destinations = nil },
		"no journal":      func(e *executor.Executor, _ *devnet) { e.Journal = nil },
	}
	for name, mut := range cases {
		e := *w.ex
		d := &devnet{Chain: w.chain.Chain, genesis: executor.DevnetGenesis}
		e.Chain = d
		mut(&e, d)
		if err := e.Check(w.ctx); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The market broke after the approval: the breaker stops the execution too.
func TestOpenBreakerStopsTheExecution(t *testing.T) {
	w := newWorld(t)
	id := w.approved(100_000_000)
	set := func(state string) {
		if err := w.app.Store.SaveBreakerState(w.ctx, "SOL", []byte(state)); err != nil {
			t.Fatal(err)
		}
	}
	set(`{"state":"OPEN"}`)
	w.refusedWithoutSending(id, "circuit breaker of SOL is open")
	set(`garbage`)
	w.refusedWithoutSending(id, "unreadable")
	if w.state(id) != "" {
		t.Error("a refusal must not occupy the journal")
	}
	set(`{"state":"HALF_OPEN"}`)
	if _, err := w.ex.Execute(w.ctx, id); err != nil {
		t.Fatal(err)
	}
}
