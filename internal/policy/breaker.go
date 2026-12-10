package policy

import (
	"math/big"
	"strings"

	"circuitbreaker/internal/breaker"
)

// Breaker reason codes (stable).
const (
	CodeBreakerOpen        = "BREAKER_OPEN"
	CodeBreakerUnavailable = "BREAKER_UNAVAILABLE"
	CodeBreakerHalfOpen    = "BREAKER_HALF_OPEN_LIMIT"
	CodeBreakerDegraded    = "BREAKER_DEGRADED_LIMIT"
)

// BreakerRules is the optional `breaker` block (T4.3): absent = no breaker.
type BreakerRules struct {
	Pools          map[string]string `yaml:"pools"`
	MaxMovePercent struct {
		M5  string `yaml:"m5"`
		M15 string `yaml:"m15"`
		H1  string `yaml:"h1"`
	} `yaml:"max_move_percent"`
	MinVolume1hUSD        string `yaml:"min_volume_1h_usd"`
	MaxReserveDropPercent string `yaml:"max_reserve_drop_percent"`
	MaxDataAgeSeconds     int    `yaml:"max_data_age_seconds"`
	LookbackSeconds       int    `yaml:"lookback_seconds"`
	NormalSamplesToClose  int    `yaml:"normal_samples_to_close"`
	HalfOpenMaxUSD        string `yaml:"half_open_max_usd"`
	// Degraded is optional: absent = late candles block every request.
	Degraded *struct {
		MaxUSD  string            `yaml:"max_usd"`
		CoinIDs map[string]string `yaml:"coin_ids"`
	} `yaml:"degraded"`
}

// BreakerRules returns the rules, and whether the policy requires the breaker.
func (p *Policy) BreakerRules() (breaker.Rules, bool) {
	if p == nil || p.rules == nil {
		return breaker.Rules{}, false
	}
	return *p.rules, true
}

func (p *Policy) validateBreaker() error {
	b := p.Breaker
	if b == nil {
		return nil
	}
	r := breaker.Rules{
		Pools: b.Pools, MaxMove5m: b.MaxMovePercent.M5, MaxMove15m: b.MaxMovePercent.M15, MaxMove1h: b.MaxMovePercent.H1,
		MinVolume1hUSD: b.MinVolume1hUSD, MaxReserveDropPct: b.MaxReserveDropPercent,
		MaxDataAgeSeconds: b.MaxDataAgeSeconds, LookbackSeconds: b.LookbackSeconds,
		NormalToClose: b.NormalSamplesToClose, HalfOpenMaxUSD: b.HalfOpenMaxUSD,
	}
	if d := b.Degraded; d != nil {
		r.Degraded = &breaker.Degraded{MaxUSD: d.MaxUSD, Coins: d.CoinIDs}
	}
	if err := r.Validate(); err != nil {
		return err
	}
	// Every asset needs its pool: an asset without one would be an asset without breaker.
	if err := p.checkPools("breaker.pools", r.Pools); err != nil {
		return err
	}
	p.rules = &r
	return nil
}

// evaluateBreaker blocks unless the breaker positively says the asset can be
// operated. The rules are applied again here to the observation: the state the
// caller brings can tighten the answer, never relax it.
func (p *Policy) evaluateBreaker(d *Decision, add func(code, format string, a ...any)) {
	d.BreakerEvaluated = true
	st := d.Inputs.Breaker
	switch {
	case st == nil:
		add(CodeBreakerUnavailable, "the breaker was not consulted")
		return
	case st.Err != nil:
		add(CodeBreakerUnavailable, "no usable market reading: %v", st.Err)
		return
	case st.Observation == nil || st.Observation.Pool != p.rules.Pools[d.Inputs.Intent.Symbol]:
		add(CodeBreakerUnavailable, "the reading is not of the pinned pool")
		return
	}
	rd, err := breaker.Evaluate(*p.rules, st.Observation, st.ReserveRef, d.Inputs.Now)
	if err != nil {
		add(CodeBreakerUnavailable, "%v", err)
		return
	}
	d.BreakerReading = rd
	switch {
	case len(rd.Anomalies) > 0:
		parts := make([]string, len(rd.Anomalies))
		for i, a := range rd.Anomalies {
			parts[i] = a.Code + " " + a.Detail
		}
		add(CodeBreakerOpen, "%s", strings.Join(parts, "; "))
	case st.State == breaker.Closed:
	case st.State == breaker.HalfOpen:
		limit, ok := new(big.Rat).SetString(p.rules.HalfOpenMaxUSD)
		if !ok || d.ValueUSD == nil || d.ValueUSD.Cmp(limit) > 0 {
			add(CodeBreakerHalfOpen, "half-open: only operations up to %s USD", p.rules.HalfOpenMaxUSD)
		}
	case st.State == breaker.Open:
		add(CodeBreakerOpen, "the breaker is open")
	default:
		add(CodeBreakerUnavailable, "unknown breaker state %q", st.State)
	}
	// Degraded mode has no volume check: only small operations pass.
	if rd.Degraded && len(rd.Anomalies) == 0 {
		limit, ok := new(big.Rat).SetString(p.rules.Degraded.MaxUSD)
		if !ok || d.ValueUSD == nil || d.ValueUSD.Cmp(limit) > 0 {
			add(CodeBreakerDegraded, "degraded mode (%s): only operations up to %s USD", st.Observation.Fallback.Reason, p.rules.Degraded.MaxUSD)
		}
	}
}
