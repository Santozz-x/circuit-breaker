package policy

import (
	"errors"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/breaker"
)

const testPool = "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE"

const breakerBlock = `breaker:
  pools: {USDC: ` + testPool + `}
  max_move_percent: {m5: "2", m15: "3", h1: "5.5"}
  min_volume_1h_usd: "100000"
  max_reserve_drop_percent: "30"
  max_data_age_seconds: 600
  lookback_seconds: 900
  normal_samples_to_close: 3
  half_open_max_usd: "5"
`

func breakerDoc(t *testing.T, mutate func(string) string) (*Policy, error) {
	t.Helper()
	base := `schema_version: 1
name: demo
version: 1
limits: {per_operation_usd: "50", daily_usd: "200"}
assets: [USDC]
destinations: [` + destA + `]
data: {max_age_seconds: 60, max_future_skew_seconds: 5}
authorization: {validity_seconds: 120}
`
	return Parse([]byte(base + mutate(breakerBlock)))
}

func TestBreakerInThePolicyFile(t *testing.T) {
	with, err := breakerDoc(t, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	without, err := breakerDoc(t, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	other, err := breakerDoc(t, func(s string) string { return strings.Replace(s, `h1: "5.5"`, `h1: "50"`, 1) })
	if err != nil {
		t.Fatal(err)
	}
	if with.Hash() == without.Hash() || with.Hash() == other.Hash() {
		t.Error("the thresholds must be part of the policy hash")
	}
	if _, on := without.BreakerRules(); on {
		t.Error("no block, no breaker")
	}
	for name, mut := range map[string][2]string{
		"asset without pool": {"{USDC: " + testPool + "}", "{BONK: " + testPool + "}"},
		"pool not a key":     {testPool, "abc"},
		"unknown field":      {"lookback_seconds", "lookback_secs"},
		"fractional age":     {"max_data_age_seconds: 600", "max_data_age_seconds: 600.5"},
		"missing threshold":  {`  min_volume_1h_usd: "100000"` + "\n", ""},
		"extra pool":         {"{USDC: " + testPool + "}", "{USDC: " + testPool + ", BONK: " + testPool + "}"},
	} {
		if _, err := breakerDoc(t, func(s string) string { return strings.Replace(s, mut[0], mut[1], 1) }); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func observation(now time.Time, last string) *breaker.Observation {
	start := now.Unix() - now.Unix()%300
	var cs []breaker.Candle
	for i := int64(19); i >= 1; i-- {
		cs = append(cs, breaker.Candle{Time: start - i*300, Close: "100", Volume: "50000"})
	}
	cs = append(cs, breaker.Candle{Time: start, Close: last, Volume: "50000"})
	return &breaker.Observation{Pool: testPool, Candles: cs, ReserveUSD: "1000", CandleCall: "a", PoolCall: "b", ObservedAt: now}
}

func TestBreakerRuleInTheEngine(t *testing.T) {
	p, err := breakerDoc(t, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 12, 2, 0, 0, time.UTC)
	status := func(state, last string) *breaker.Status {
		return &breaker.Status{State: state, Observation: observation(now, last)}
	}
	wrongPool := status(breaker.Closed, "100")
	wrongPool.Observation.Pool = "11111111111111111111111111111112"
	failed := status(breaker.Closed, "100")
	failed.Err = errors.New("timeout")
	for _, c := range []struct {
		name   string
		st     *breaker.Status
		amount uint64 // micro-USD
		want   string
	}{
		{"closed", status(breaker.Closed, "100"), 10_000_000, ""},
		{"not consulted", nil, 1000, CodeBreakerUnavailable},
		{"no data", failed, 1000, CodeBreakerUnavailable},
		{"another pool", wrongPool, 1000, CodeBreakerUnavailable},
		{"open", status(breaker.Open, "100"), 1000, CodeBreakerOpen},
		{"caller says closed, data says crash", status(breaker.Closed, "90"), 1000, CodeBreakerOpen},
		{"half-open, 5 USD", status(breaker.HalfOpen, "100"), 5_000_000, ""},
		{"half-open, above", status(breaker.HalfOpen, "100"), 5_000_001, CodeBreakerHalfOpen},
		{"unknown state", status("", "100"), 1000, CodeBreakerUnavailable},
	} {
		in := good()
		in.Now, in.Quote = now, quoteAt(0, "1")
		in.Quote.SourceTime = &now
		in.Intent.Amount, in.Breaker = c.amount, c.st
		d := p.Evaluate(in)
		var got []string
		for _, r := range d.Reasons {
			got = append(got, r.Code)
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: %v", c.name, d.Reasons)
		}
	}
}
