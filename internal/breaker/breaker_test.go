package breaker_test

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/coingecko"
)

const (
	pool = "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE"
	wsol = "So11111111111111111111111111111111111111112"
)

func rules() breaker.Rules {
	return breaker.Rules{
		Pools: map[string]string{"SOL": pool}, MaxMove5m: "2", MaxMove15m: "3", MaxMove1h: "5.5",
		MinVolume1hUSD: "100000", MaxReserveDropPct: "30", MaxDataAgeSeconds: 600, LookbackSeconds: 900,
		NormalToClose: 3, HalfOpenMaxUSD: "5",
	}
}

func rec(t *testing.T, body []byte) *coingecko.CallRecord {
	t.Helper()
	return &coingecko.CallRecord{ID: "cg_test", Status: 200, Body: body, FetchedAt: time.Unix(1_800_000_000, 0)}
}

func fixture(t *testing.T, name string) *coingecko.CallRecord {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return rec(t, data)
}

// ---------- state machine: every transition ----------

func TestTransitions(t *testing.T) {
	r := rules()
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	calm := &breaker.Reading{}
	bad := &breaker.Reading{Anomalies: []breaker.Anomaly{{Code: breaker.Move5m}}}
	for _, c := range []struct {
		name    string
		from    string
		normal  int
		reading *breaker.Reading
		want    string
		changed bool
	}{
		{"closed stays", breaker.Closed, 0, calm, breaker.Closed, false},
		{"closed opens", breaker.Closed, 0, bad, breaker.Open, true},
		{"closed without data", breaker.Closed, 0, nil, breaker.Closed, false},
		{"open stays on anomaly", breaker.Open, 0, bad, breaker.Open, false},
		{"open without data", breaker.Open, 0, nil, breaker.Open, false},
		{"open to half-open", breaker.Open, 0, calm, breaker.HalfOpen, true},
		{"half-open reopens", breaker.HalfOpen, 2, bad, breaker.Open, true},
		{"half-open counts", breaker.HalfOpen, 1, calm, breaker.HalfOpen, false},
		{"half-open closes on the third", breaker.HalfOpen, 2, calm, breaker.Closed, true},
		{"half-open without data", breaker.HalfOpen, 2, nil, breaker.HalfOpen, false},
		{"empty state is closed", "", 0, calm, breaker.Closed, false},
	} {
		m := breaker.Machine{State: c.from, Normal: c.normal, Counted: t0.Add(-time.Hour)}
		got, tr := breaker.Next(m, r, c.reading, "", t0)
		if got.State != c.want || (tr != nil) != c.changed {
			t.Errorf("%s: state %s transition %v", c.name, got.State, tr)
		}
		if c.reading == nil && got.Normal != 0 {
			t.Errorf("%s: a missing reading must restart the count", c.name)
		}
	}
}

func TestNormalReadingsCountOnlyWhenSpaced(t *testing.T) {
	r := rules()
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	m, _ := breaker.Next(breaker.Machine{State: breaker.Open}, r, &breaker.Reading{}, "", t0)
	for i := 1; i <= 20; i++ { // a burst: nothing changes
		m, _ = breaker.Next(m, r, &breaker.Reading{}, "", t0.Add(time.Duration(i)*time.Second))
	}
	if m.State != breaker.HalfOpen || m.Normal != 0 {
		t.Fatalf("%+v", m)
	}
	for i := 1; i <= 3; i++ {
		m, _ = breaker.Next(m, r, &breaker.Reading{}, "", t0.Add(time.Duration(i)*time.Minute))
	}
	if m.State != breaker.Closed {
		t.Fatalf("%+v", m)
	}
}

func TestReserveReference(t *testing.T) {
	r := rules()
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	m := breaker.Machine{}
	for i, res := range []string{"100", "140", "90"} {
		m, _ = breaker.Next(m, r, &breaker.Reading{}, res, t0.Add(time.Duration(i)*time.Minute))
	}
	if got := m.ReserveRef(t0.Add(3 * time.Minute)); got != "140" {
		t.Errorf("highest of the hour: %s", got)
	}
	if got := m.ReserveRef(t0.Add(2 * time.Hour)); got != "" {
		t.Errorf("old readings are not a reference: %s", got)
	}
}

// ---------- signals over the real fixtures ----------

func series(t0 int64, closes []string, volume string) []breaker.Candle {
	out := make([]breaker.Candle, len(closes))
	for i, c := range closes {
		out[i] = breaker.Candle{Time: t0 + int64(i)*300, Close: c, Volume: volume}
	}
	return out
}

func flat(n int, price string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = price
	}
	return out
}

func evaluate(t *testing.T, closes []string, volume, ref, reserve string) *breaker.Reading {
	t.Helper()
	cs := series(1_800_000_000, closes, volume)
	o := &breaker.Observation{Candles: cs, ReserveUSD: reserve}
	rd, err := breaker.Evaluate(rules(), o, ref, time.Unix(cs[len(cs)-1].Time+60, 0))
	if err != nil {
		t.Fatal(err)
	}
	return rd
}

func TestThresholds(t *testing.T) {
	last := func(v string) []string { s := flat(18, "100"); s[17] = v; return s }
	for _, c := range []struct {
		name   string
		closes []string
		want   string
	}{
		{"calm", flat(18, "100"), ""},
		{"exactly the 5m limit passes", last("102"), ""},
		{"above the 5m limit", last("102.01"), "PRICE_MOVE_5M"},
		{"a fall counts too", last("96.9"), "PRICE_MOVE_5M,PRICE_MOVE_15M"},
		{"everything", last("90"), "PRICE_MOVE_5M,PRICE_MOVE_15M,PRICE_MOVE_1H"},
	} {
		if got := strings.Join(evaluate(t, c.closes, "50000", "", "").Codes(), ","); got != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	// A slow slide: no 5m or 15m breach, only the hour.
	slide := flat(18, "100")
	for i := 6; i < 18; i++ {
		slide[i] = []string{"99.5", "99", "98.5", "98", "97.5", "97", "96.5", "96", "95.5", "95", "94.5", "94"}[i-6]
	}
	if got := evaluate(t, slide, "50000", "", "").Codes(); len(got) != 1 || got[0] != breaker.Move1h {
		t.Errorf("slow slide: %v", got)
	}
	// A spike that already came back is still inside the lookback.
	spike := flat(18, "100")
	spike[15] = "90"
	if got := evaluate(t, spike, "50000", "", "").Codes(); len(got) == 0 {
		t.Error("a crash between two readings was missed")
	}
	// And an old one is not.
	old := flat(30, "100")
	old[5] = "90"
	if got := evaluate(t, old, "50000", "", "").Codes(); len(got) != 0 {
		t.Errorf("outside the lookback: %v", got)
	}
	if got := evaluate(t, flat(18, "100"), "8333", "", "").Codes(); len(got) != 1 || got[0] != breaker.LowVolume {
		t.Errorf("volume 99996: %v", got)
	}
	if got := evaluate(t, flat(18, "100"), "50000", "1000", "700").Codes(); len(got) != 0 {
		t.Errorf("exactly 30%% passes: %v", got)
	}
	if got := evaluate(t, flat(18, "100"), "50000", "1000", "699").Codes(); len(got) != 1 || got[0] != breaker.ReserveDrop {
		t.Errorf("reserve: %v", got)
	}
}

func TestUnusableData(t *testing.T) {
	cs := series(1_800_000_000, flat(18, "100"), "50000")
	last := cs[len(cs)-1].Time
	for name, c := range map[string]struct {
		candles []breaker.Candle
		now     int64
	}{
		"no candles":       {nil, last},
		"stale":            {cs, last + 601},
		"from the future":  {cs, last - 61},
		"not enough hours": {cs[12:], last + 60},
	} {
		_, err := breaker.Evaluate(rules(), &breaker.Observation{Candles: c.candles}, "", time.Unix(c.now, 0))
		if !errors.Is(err, breaker.ErrData) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseRealResponses(t *testing.T) {
	candles := fixture(t, "replay_sol_usdc_ohlcv_2026-12-04.json")
	state := fixture(t, "pool_sol_usdc_2026-12-09.json")
	o, err := breaker.Parse(candles, state, pool, wsol)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Candles) != 70 || o.Candles[0].Time >= o.Candles[69].Time || o.ReserveUSD == "" || o.Tx1h <= 0 {
		t.Errorf("%d candles, reserve %q, tx %d", len(o.Candles), o.ReserveUSD, o.Tx1h)
	}
	mutate := func(r *coingecko.CallRecord, old, new string) *coingecko.CallRecord {
		if !bytes.Contains(r.Body, []byte(old)) {
			t.Fatalf("fixture without %q", old)
		}
		cp := *r
		cp.Body = bytes.Replace(r.Body, []byte(old), []byte(new), 1)
		return &cp
	}
	for name, c := range map[string][2]*coingecko.CallRecord{
		"candles of another token": {mutate(candles, `"address":"`+wsol, `"address":"X`), state},
		"another pool":             {candles, mutate(state, `"address":"`+pool, `"address":"X`)},
		"pool of another token":    {candles, mutate(state, "solana_"+wsol, "solana_X")},
		"no reserve":               {candles, mutate(state, `"reserve_in_usd":"`, `"reserve_in_usd":"-`)},
		"error status":             {&coingecko.CallRecord{Status: 429, Body: candles.Body}, state},
		"not JSON":                 {rec(t, []byte("<html>")), state},
		"empty list":               {rec(t, []byte(`{"data":{"attributes":{"ohlcv_list":[]}},"meta":{"base":{"address":"`+wsol+`"}}}`)), state},
		"zero close":               {rec(t, []byte(`{"data":{"attributes":{"ohlcv_list":[[1,1,1,1,0,1]]}},"meta":{"base":{"address":"`+wsol+`"}}}`)), state},
	} {
		if _, err := breaker.Parse(c[0], c[1], pool, wsol); !errors.Is(err, breaker.ErrData) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// REPLAY of a real fall of SOL/USDC (Orca), 2026-12-04 22:45 UTC.
func TestReplayOfTheRealCrash(t *testing.T) {
	cs, err := breaker.ParseCandles(fixture(t, "replay_sol_usdc_ohlcv_2026-12-04.json"), wsol)
	if err != nil {
		t.Fatal(err)
	}
	steps := breaker.Replay(rules(), cs)
	if len(steps) < 2 {
		t.Fatalf("%+v", steps)
	}
	var got []string
	for _, s := range steps {
		got = append(got, s.At.Format("15:04")+" "+s.From+">"+s.To)
		t.Log(s.At.Format("2006-01-02 15:04"), s.From, "->", s.To, s.Reading.Codes())
	}
	// The 22:45 candle closes at 22:50: that is when it opens.
	if got[0] != "22:50 CLOSED>OPEN" {
		t.Errorf("first step: %s (all: %v)", got[0], got)
	}
}

// ---------- rules ----------

func TestRulesRoundTripAndValidation(t *testing.T) {
	r := rules()
	back, err := breaker.RulesFromMap(r.Map())
	if err != nil || back.MaxMove1h != "5.500000" || back.NormalToClose != 3 || back.Pools["SOL"] != pool {
		t.Fatalf("%+v %v", back, err)
	}
	for name, mut := range map[string]func(*breaker.Rules){
		"zero move":      func(r *breaker.Rules) { r.MaxMove5m = "0" },
		"scientific":     func(r *breaker.Rules) { r.MaxMove15m = "3e1" },
		"no volume":      func(r *breaker.Rules) { r.MinVolume1hUSD = "" },
		"drop above 100": func(r *breaker.Rules) { r.MaxReserveDropPct = "101" },
		"short age":      func(r *breaker.Rules) { r.MaxDataAgeSeconds = 60 },
		"no lookback":    func(r *breaker.Rules) { r.LookbackSeconds = 0 },
		"no samples":     func(r *breaker.Rules) { r.NormalToClose = 0 },
		"no pools":       func(r *breaker.Rules) { r.Pools = nil },
	} {
		x := rules()
		mut(&x)
		if err := x.Validate(); !errors.Is(err, breaker.ErrRules) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
