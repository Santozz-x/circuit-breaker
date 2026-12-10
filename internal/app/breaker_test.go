package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/verify"
)

const solPool = "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE"

const breakerYAML = `breaker:
  pools:
    SOL: ` + solPool + `
  max_move_percent:
    m5: "2"
    m15: "3"
    h1: "5.5"
  min_volume_1h_usd: "100000"
  max_reserve_drop_percent: "30"
  max_data_age_seconds: 600
  lookback_seconds: 900
  normal_samples_to_close: 3
  half_open_max_usd: "5"
`

// market is the fake Coingecko with a pool whose price and health the test sets.
type fakeMarket struct {
	lastClose string
	poolDown  bool
	poolPrice string
	candleLag int64  // seconds the pool candles are behind (a multiple of 300)
	series    string // newest price of the aggregate series; "" = the series is down
}

func breakerFixture(t *testing.T) (*fixture, *fakeMarket) {
	t.Helper()
	f := newFixture(t)
	fm := &fakeMarket{lastClose: "60", poolPrice: "60", series: "60"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/ohlcv/"):
			now := time.Now().Unix()
			start := now - now%300 - fm.candleLag
			rows := []string{fmt.Sprintf("[%d,1,1,1,%s,500000]", start, fm.lastClose)}
			for i := int64(1); i < 20; i++ {
				rows = append(rows, fmt.Sprintf("[%d,1,1,1,60,500000]", start-i*300))
			}
			fmt.Fprintf(w, `{"data":{"attributes":{"ohlcv_list":[%s]}},"meta":{"base":{"address":%q}}}`, strings.Join(rows, ","), wSOL)
		case r.URL.Path == "/coins/solana/market_chart":
			if fm.series == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			last := time.Now().Add(-90 * time.Second).UnixMilli()
			var rows []string
			for i := int64(30); i > 0; i-- {
				rows = append(rows, fmt.Sprintf("[%d,60]", last-i*300_000))
			}
			rows = append(rows, fmt.Sprintf("[%d,%s]", last, fm.series))
			fmt.Fprintf(w, `{"prices":[%s]}`, strings.Join(rows, ","))
		case strings.Contains(r.URL.Path, "/pools/"):
			if fm.poolDown {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"data":{"attributes":{"address":%q,"base_token_price_usd":%q,"reserve_in_usd":"14000000.5","transactions":{"h1":{"buys":900,"sells":800}}},"relationships":{"base_token":{"data":{"id":"solana_%s"}}}}}`, solPool, fm.poolPrice, wSOL)
		default:
			fmt.Fprintf(w, `{%q:{"usd":60,"last_updated_at":%d}}`, wSOL, time.Now().Unix()-5)
		}
	}))
	t.Cleanup(srv.Close)
	f.cfg.BaseURL = srv.URL
	body, err := os.ReadFile(f.cfg.PolicyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.cfg.PolicyPath, append(body, breakerYAML...), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, fm
}

func decideWith(t *testing.T, f *fixture) (*App, map[string]any) {
	t.Helper()
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Store.Close() })
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(srv.Close)
	code, out := post(t, srv.URL, f.token, solBody("req-00000001", "100000000")) // 0.1 SOL = 6 USD
	if code != 200 {
		t.Fatal(code, out)
	}
	return a, out
}

const decID = "dec_agent-a_req-00000001"

func checkOf(r verify.Report, name string) verify.Status {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return "absent"
}

func report(a *App) verify.Report {
	return verify.Verify(context.Background(), a.Store, decID, verify.Options{})
}

func TestBreakerClosedApprovesAndVerifies(t *testing.T) {
	f, _ := breakerFixture(t)
	a, out := decideWith(t, f)
	if out["verdict"] != "APPROVE" {
		t.Fatal(out)
	}
	rec, err := a.Store.GetEvidence(context.Background(), decID)
	if err != nil {
		t.Fatal(err)
	}
	br := rec.Body["breaker"].(map[string]any)
	if br["state"] != "CLOSED" || br["candle_call_id"] == "" || br["change_5m_pct"] != "0.0000" {
		t.Errorf("%v", br)
	}
	r := report(a)
	for _, n := range []string{"breaker_policy", "breaker_raw", "breaker_recomputed"} {
		if checkOf(r, n) != verify.OK {
			t.Errorf("%s: %+v", n, r.Checks)
		}
	}
}

func TestBreakerOpensOnACrashAndBlocksTheAsset(t *testing.T) {
	f, fm := breakerFixture(t)
	fm.lastClose = "55" // -8.3% in the current candle
	a, out := decideWith(t, f)
	if out["verdict"] != "BLOCK" || fmt.Sprint(out["reasons"]) != "[BREAKER_OPEN]" {
		t.Fatal(out)
	}
	r := report(a)
	if checkOf(r, "breaker_recomputed") != verify.OK || r.Verdict() == verify.Failed {
		t.Errorf("%+v", r.Checks)
	}
	// The transition is evidence of its own, and verifies.
	trs, err := a.Store.ListEvidenceByTypeSince(context.Background(), "breaker_transition", time.Time{})
	if err != nil || len(trs) != 1 || trs[0].Body["from"] != "CLOSED" || trs[0].Body["to"] != "OPEN" {
		t.Fatalf("%v %v", trs, err)
	}
	if v := verify.Verify(context.Background(), a.Store, trs[0].ID, verify.Options{}).Verdict(); v == verify.Failed {
		t.Error(v)
	}
}

func TestBreakerWithoutDataBlocks(t *testing.T) {
	f, fm := breakerFixture(t)
	fm.poolDown = true // INJECTED FAILURE
	a, out := decideWith(t, f)
	if out["verdict"] != "BLOCK" || fmt.Sprint(out["reasons"]) != "[BREAKER_UNAVAILABLE]" {
		t.Fatal(out)
	}
	if r := report(a); r.Verdict() == verify.Failed {
		t.Errorf("%+v", r.Checks)
	}
}

// rewritten serves the decision with a changed, self-consistent body: what the
// owner of the database could forge.
type rewritten struct {
	verify.Store
	t   *testing.T
	mut func(map[string]any)
}

func (w rewritten) GetEvidenceBytes(ctx context.Context, id string) ([]byte, error) {
	data, err := w.Store.GetEvidenceBytes(ctx, id)
	if err != nil || id != decID {
		return data, err
	}
	rec, err := evidence.Parse(data)
	if err != nil {
		w.t.Fatal(err)
	}
	w.mut(rec.Body)
	at, _ := time.Parse(time.RFC3339Nano, rec.CreatedAt)
	again, err := evidence.New(rec.ID, rec.Type, at, rec.PrevHash, rec.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	return again.MarshalCanonical()
}

func TestVerifyCatchesAForgedBreaker(t *testing.T) {
	br := func(b map[string]any) map[string]any { return b["breaker"].(map[string]any) }
	f, _ := breakerFixture(t)
	a, _ := decideWith(t, f)
	for name, mut := range map[string]func(map[string]any){
		"block removed from the record": func(b map[string]any) { delete(b, "breaker") },
		"another price move":            func(b map[string]any) { br(b)["change_1h_pct"] = "0.0001" },
		"another volume":                func(b map[string]any) { br(b)["volume_1h_usd"] = "1.00" },
		"open but approved":             func(b map[string]any) { br(b)["state"] = "OPEN" },
		"anomaly but approved":          func(b map[string]any) { br(b)["anomalies"] = []any{"LOW_VOLUME"} },
		"calls removed":                 func(b map[string]any) { delete(br(b), "candle_call_id") },
		"unknown call":                  func(b map[string]any) { br(b)["pool_call_id"] = "cg_none" },
		"unusable data but approved":    func(b map[string]any) { br(b)["error"] = "x" },
	} {
		r := verify.Verify(context.Background(), rewritten{a.Store, t, mut}, decID, verify.Options{})
		if r.Verdict() != verify.Failed {
			t.Errorf("%s: %s", name, r.Verdict())
		}
	}
	// A crash hidden from the record: the raw bodies still show it.
	g, fm := breakerFixture(t)
	fm.lastClose = "55"
	crashed, _ := decideWith(t, g)
	hide := func(b map[string]any) {
		br(b)["anomalies"] = []any{}
		br(b)["state"] = "CLOSED"
		b["verdict"], b["reasons"] = "APPROVE", []any{}
	}
	r := verify.Verify(context.Background(), rewritten{crashed.Store, t, hide}, decID, verify.Options{})
	if checkOf(r, "breaker_recomputed") != verify.Fail {
		t.Errorf("%+v", r.Checks)
	}
}

func TestBreakerLoopRunsWithoutRequests(t *testing.T) {
	f, fm := breakerFixture(t)
	fm.lastClose = "55"
	old := breakerEvery
	breakerEvery = 10 * time.Millisecond
	defer func() { breakerEvery = old }()
	a, err := Build(context.Background(), f.cfg, quiet(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if err := a.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := a.Store.LoadBreakerState(context.Background(), "SOL")
	if err != nil || !strings.Contains(string(data), `"state":"OPEN"`) {
		t.Errorf("%s %v", data, err)
	}
}
