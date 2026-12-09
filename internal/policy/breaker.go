package policy

import (
	"fmt"
	"math/big"
	"strings"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/market"
)

// Breaker reason codes (stable).
const (
	CodeBreakerOpen        = "BREAKER_OPEN"
	CodeBreakerUnavailable = "BREAKER_UNAVAILABLE"
	CodeBreakerHalfOpen    = "BREAKER_HALF_OPEN_LIMIT"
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
	if err := r.Validate(); err != nil {
		return err
	}
	// Every asset needs its pool: an asset without one would be an asset without breaker.
	for _, a := range p.Assets {
		if !market.ValidPubkey(r.Pools[a]) {
			return fmt.Errorf("breaker.pools: asset %s needs the address of its pool", a)
		}
	}
	for a := range r.Pools {
		if !p.assetSet[a] {
			return fmt.Errorf("breaker.pools: %s is not a policy asset", a)
		}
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
}
