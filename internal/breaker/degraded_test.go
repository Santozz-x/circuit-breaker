package breaker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/coingecko"
)

var now = time.Date(2026, 12, 9, 20, 30, 30, 0, time.UTC)

func degradedRules() breaker.Rules {
	r := rules()
	r.Degraded = &breaker.Degraded{MaxUSD: "5", Coins: map[string]string{"SOL": "solana"}}
	return r
}

// fakeCG answers the three calls of a reading with what the test sets.
type fakeCG struct {
	candleLag   time.Duration // age of the newest candle
	candleClose string        // close of the newest candle
	candleErr   error
	candleMint  string
	seriesLag   time.Duration
	seriesClose string // newest point
	seriesErr   error
	seriesHole  bool
	poolErr     error
	asked       []string
}

func calmCG() *fakeCG {
	return &fakeCG{candleClose: "60", candleMint: wsol, seriesClose: "60", seriesLag: 90 * time.Second}
}

func (f *fakeCG) Get(_ context.Context, endpoint string, params map[string]string) (*coingecko.CallRecord, error) {
	f.asked = append(f.asked, endpoint)
	rec := &coingecko.CallRecord{ID: fmt.Sprintf("cg_%d", len(f.asked)), Endpoint: endpoint, Params: params, Status: 200, FetchedAt: now}
	var body string
	switch {
	case strings.Contains(endpoint, "/ohlcv/"):
		if f.candleErr != nil {
			return nil, f.candleErr
		}
		start := now.Add(-f.candleLag).Unix() / 300 * 300
		rows := []string{fmt.Sprintf("[%d,1,1,1,%s,500000]", start, f.candleClose)}
		for i := int64(1); i < 20; i++ {
			rows = append(rows, fmt.Sprintf("[%d,1,1,1,60,500000]", start-i*300))
		}
		body = fmt.Sprintf(`{"data":{"attributes":{"ohlcv_list":[%s]}},"meta":{"base":{"address":%q}}}`, strings.Join(rows, ","), f.candleMint)
	case strings.Contains(endpoint, "/market_chart"):
		if f.seriesErr != nil {
			return nil, f.seriesErr
		}
		last := now.Add(-f.seriesLag).UnixMilli()
		var rows []string
		for i := 30; i > 0; i-- {
			if f.seriesHole && i >= 5 && i <= 9 {
				continue
			}
			rows = append(rows, fmt.Sprintf("[%d,60.000000001]", last-int64(i)*300_000))
		}
		rows = append(rows, fmt.Sprintf("[%d,%s]", last, f.seriesClose))
		body = fmt.Sprintf(`{"prices":[%s]}`, strings.Join(rows, ","))
	default:
		if f.poolErr != nil {
			return nil, f.poolErr
		}
		body = fmt.Sprintf(`{"data":{"attributes":{"address":%q,"reserve_in_usd":"14000000","transactions":{"h1":{"buys":9,"sells":8}}},"relationships":{"base_token":{"data":{"id":"solana_%s"}}}}}`, pool, wsol)
	}
	rec.Body = []byte(body)
	return rec, nil
}

// read is one reading, as the monitor does it.
func read(t *testing.T, r breaker.Rules, f *fakeCG) (*breaker.Observation, *breaker.Reading, error) {
	t.Helper()
	o, err := breaker.Fetch(context.Background(), f, r, "SOL", wsol, func() time.Time { return now })
	if err != nil {
		return o, nil, err
	}
	rd, err := breaker.Evaluate(r, o, "", now)
	return o, rd, err
}

func TestFreshCandlesNeverUseTheSeries(t *testing.T) {
	f := calmCG()
	o, rd, err := read(t, degradedRules(), f)
	if err != nil || rd.Degraded || o.Fallback != nil || len(f.asked) != 2 {
		t.Fatalf("%v %+v asked %v", err, rd, f.asked)
	}
}

func TestLateOrFailedCandlesUseTheSeries(t *testing.T) {
	for name, mut := range map[string]func(*fakeCG){
		"late":   func(f *fakeCG) { f.candleLag = 40 * time.Minute },
		"failed": func(f *fakeCG) { f.candleErr = errors.New("timeout") },
	} {
		f := calmCG()
		mut(f)
		o, rd, err := read(t, degradedRules(), f)
		if err != nil || !rd.Degraded || o.Fallback == nil || len(rd.Anomalies) != 0 {
			t.Fatalf("%s: %v %+v", name, err, rd)
		}
		if o.Fallback.CoinID != "solana" || o.ReserveUSD != "14000000" || rd.Volume1hUSD != "" || o.Fallback.Reason == "" {
			t.Errorf("%s: %+v %+v", name, o, rd)
		}
	}
}

func TestWithoutDegradedModeNothingChanges(t *testing.T) {
	f := calmCG()
	f.candleLag = 40 * time.Minute
	_, _, err := read(t, rules(), f)
	if !errors.Is(err, breaker.ErrData) || len(f.asked) != 2 {
		t.Fatalf("%v asked %v", err, f.asked)
	}
}

func TestDegradedStillBlocks(t *testing.T) {
	late := func(f *fakeCG) { f.candleLag = 40 * time.Minute }
	for name, mut := range map[string]func(*fakeCG){
		"series down":          func(f *fakeCG) { late(f); f.seriesErr = errors.New("503") },
		"series late":          func(f *fakeCG) { late(f); f.seriesLag = 11 * time.Minute },
		"series from future":   func(f *fakeCG) { late(f); f.seriesLag = -5 * time.Minute },
		"series with a hole":   func(f *fakeCG) { late(f); f.seriesHole = true },
		"series zero price":    func(f *fakeCG) { late(f); f.seriesClose = "0" },
		"pool down":            func(f *fakeCG) { late(f); f.poolErr = errors.New("503") },
		"candles of other one": func(f *fakeCG) { f.candleMint = "X" }, // wrong answer: never replaced
	} {
		f := calmCG()
		mut(f)
		if _, rd, err := read(t, degradedRules(), f); !errors.Is(err, breaker.ErrData) {
			t.Errorf("%s: passed with %+v", name, rd)
		}
	}
}

func TestDegradedSeesACrash(t *testing.T) {
	f := calmCG()
	f.candleLag, f.seriesClose = 40*time.Minute, "55"
	_, rd, err := read(t, degradedRules(), f)
	if err != nil || strings.Join(rd.Codes(), ",") != "PRICE_MOVE_5M,PRICE_MOVE_15M,PRICE_MOVE_1H" {
		t.Fatalf("%v %v", err, rd)
	}
}

// A fall the late candles already showed must not vanish because the series is calm.
func TestLateCandlesStillCountAgainst(t *testing.T) {
	f := calmCG()
	f.candleLag, f.candleClose = 11*time.Minute, "55"
	_, rd, err := read(t, degradedRules(), f)
	if err != nil || !rd.Degraded || len(rd.Anomalies) == 0 || !strings.HasPrefix(rd.Anomalies[0].Detail, "pool candles: ") {
		t.Fatalf("%v %+v", err, rd)
	}
}

func TestDegradedNeverClosesTheBreaker(t *testing.T) {
	r := degradedRules()
	t0 := now
	calm := &breaker.Reading{Degraded: true}
	for _, from := range []string{breaker.Closed, breaker.Open, breaker.HalfOpen} {
		m := breaker.Machine{State: from, Normal: 2, Counted: t0.Add(-time.Hour)}
		got, tr := breaker.Next(m, r, calm, "", t0)
		if got.State != from || tr != nil || got.Normal != 0 {
			t.Errorf("%s: %+v %v", from, got, tr)
		}
	}
	bad := &breaker.Reading{Degraded: true, Anomalies: []breaker.Anomaly{{Code: breaker.Move5m}}}
	if got, _ := breaker.Next(breaker.Machine{State: breaker.Closed}, r, bad, "", t0); got.State != breaker.Open {
		t.Errorf("a degraded breach must open: %s", got.State)
	}
}

func TestDegradedRules(t *testing.T) {
	r := degradedRules()
	back, err := breaker.RulesFromMap(r.Map())
	if err != nil || back.Degraded == nil || back.Degraded.MaxUSD != "5.000000" || back.Degraded.Coins["SOL"] != "solana" {
		t.Fatalf("%+v %v", back.Degraded, err)
	}
	if _, on := rules().Map()["degraded"]; on {
		t.Error("a policy without the mode must keep its hash")
	}
	for name, mut := range map[string]func(*breaker.Degraded){
		"no ceiling":     func(d *breaker.Degraded) { d.MaxUSD = "" },
		"zero ceiling":   func(d *breaker.Degraded) { d.MaxUSD = "0" },
		"no coin":        func(d *breaker.Degraded) { d.Coins = nil },
		"path in the id": func(d *breaker.Degraded) { d.Coins["SOL"] = "solana/../../ping" },
		"query in id":    func(d *breaker.Degraded) { d.Coins["SOL"] = "solana?x=1" },
		"extra asset":    func(d *breaker.Degraded) { d.Coins["USDC"] = "usd-coin" },
	} {
		x := degradedRules()
		mut(x.Degraded)
		if err := x.Validate(); !errors.Is(err, breaker.ErrRules) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDegradedKeepsTheReserveRule(t *testing.T) {
	f := calmCG()
	f.candleLag = 40 * time.Minute
	o, err := breaker.Fetch(context.Background(), f, degradedRules(), "SOL", wsol, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	rd, err := breaker.Evaluate(degradedRules(), o, "30000000", now) // 14M left of 30M
	if err != nil || strings.Join(rd.Codes(), ",") != "RESERVE_DROP" {
		t.Fatalf("%v %+v", err, rd)
	}
}

// The series response carries no coin name: only the request binds it.
func TestSeriesCallIsBoundToItsCoin(t *testing.T) {
	good := map[string]string{"vs_currency": "usd", "days": "1"}
	ok := &coingecko.CallRecord{Endpoint: "/coins/solana/market_chart", Params: good}
	if err := breaker.CheckSeriesCall(ok, "solana"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*coingecko.CallRecord{
		"nil":            nil,
		"another coin":   {Endpoint: "/coins/bitcoin/market_chart", Params: good},
		"another series": {Endpoint: "/coins/solana/market_chart", Params: map[string]string{"vs_currency": "btc", "days": "1"}},
		"extra param":    {Endpoint: "/coins/solana/market_chart", Params: map[string]string{"vs_currency": "usd", "days": "1", "interval": "daily"}},
	} {
		if err := breaker.CheckSeriesCall(c, "solana"); !errors.Is(err, breaker.ErrData) {
			t.Errorf("%s: %v", name, err)
		}
	}
	f := calmCG()
	f.candleLag = 40 * time.Minute
	other, _ := f.Get(context.Background(), "/coins/bitcoin/market_chart", good)
	state, _ := f.Get(context.Background(), "/onchain/networks/solana/pools/"+pool, nil)
	if _, err := breaker.ParseDegraded(nil, state, other, pool, wsol, "solana", "late"); !errors.Is(err, breaker.ErrData) {
		t.Errorf("series of another coin accepted: %v", err)
	}
}
