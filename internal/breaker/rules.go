// Package breaker is the per-asset circuit breaker (T4): it reads market
// signals of one pinned pool from Coingecko and decides, by fixed rules,
// whether the asset may be operated. No floating point: values travel as the
// decimal literals received and the arithmetic uses math/big.
package breaker

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"
)

// ErrRules: invalid breaker rules.
var ErrRules = errors.New("breaker: invalid rules")

// candleSeconds is the candle size of the price series (5 minutes).
const candleSeconds = 300

// spacing is the minimum distance between two normal readings that both count
// towards closing: three requests in one second are one observation.
const spacing = time.Minute

// coinIDRe: the id goes into a URL path.
var coinIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

var decimalRe = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,6})?$`)

// Rules are the thresholds. They live in the policy file, so they are hashed
// and registered like every other rule.
type Rules struct {
	Pools             map[string]string // asset symbol -> pinned pool address
	MaxMove5m         string            // percent, absolute move of the close
	MaxMove15m        string
	MaxMove1h         string
	MinVolume1hUSD    string
	MaxReserveDropPct string
	MaxDataAgeSeconds int // age of the newest candle
	LookbackSeconds   int // a breach keeps counting for this long
	NormalToClose     int // normal readings, at least a minute apart
	HalfOpenMaxUSD    string
	Degraded          *Degraded // nil: late candles simply block
}

// Validate checks ranges and formats.
func (r Rules) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrRules}, a...)...)
	}
	for name, v := range map[string]string{
		"max_move_percent.m5": r.MaxMove5m, "max_move_percent.m15": r.MaxMove15m, "max_move_percent.h1": r.MaxMove1h,
		"min_volume_1h_usd": r.MinVolume1hUSD, "max_reserve_drop_percent": r.MaxReserveDropPct, "half_open_max_usd": r.HalfOpenMaxUSD,
	} {
		if !decimalRe.MatchString(v) || rat(v).Sign() <= 0 {
			return bad("%s must be a positive decimal, got %q", name, v)
		}
	}
	if rat(r.MaxReserveDropPct).Cmp(big.NewRat(100, 1)) > 0 {
		return bad("max_reserve_drop_percent above 100")
	}
	if r.MaxDataAgeSeconds < candleSeconds || r.MaxDataAgeSeconds > 3600 {
		return bad("max_data_age_seconds outside %d..3600", candleSeconds)
	}
	if r.LookbackSeconds < candleSeconds || r.LookbackSeconds > 7200 {
		return bad("lookback_seconds outside %d..7200", candleSeconds)
	}
	if r.NormalToClose < 1 || r.NormalToClose > 100 {
		return bad("normal_samples_to_close outside 1..100")
	}
	if len(r.Pools) == 0 {
		return bad("pools cannot be empty")
	}
	if d := r.Degraded; d != nil {
		if !decimalRe.MatchString(d.MaxUSD) || rat(d.MaxUSD).Sign() <= 0 {
			return bad("degraded.max_usd must be a positive decimal, got %q", d.MaxUSD)
		}
		if len(d.Coins) != len(r.Pools) {
			return bad("degraded.coin_ids needs exactly the assets of pools")
		}
		for sym := range r.Pools {
			if !coinIDRe.MatchString(d.Coins[sym]) {
				return bad("degraded.coin_ids.%s is missing or is not a coin id", sym)
			}
		}
	}
	return nil
}

// candleLimit is how many candles one reading needs: the lookback plus the
// hour before it, with a margin.
func (r Rules) candleLimit() int { return r.LookbackSeconds/candleSeconds + 15 }

func rat(s string) *big.Rat {
	x, ok := new(big.Rat).SetString(s)
	if !ok {
		return new(big.Rat)
	}
	return x
}

// Map is the canonical form of the rules: it goes into the policy hash and
// into the policy_change record, which is what verify trusts.
func (r Rules) Map() map[string]any {
	pools := map[string]any{}
	for k, v := range r.Pools {
		pools[k] = v
	}
	norm := func(s string) string { return rat(s).FloatString(6) }
	out := map[string]any{
		"pools":                    pools,
		"max_move_percent":         map[string]any{"m5": norm(r.MaxMove5m), "m15": norm(r.MaxMove15m), "h1": norm(r.MaxMove1h)},
		"min_volume_1h_usd":        norm(r.MinVolume1hUSD),
		"max_reserve_drop_percent": norm(r.MaxReserveDropPct),
		"max_data_age_seconds":     int64(r.MaxDataAgeSeconds),
		"lookback_seconds":         int64(r.LookbackSeconds),
		"normal_samples_to_close":  int64(r.NormalToClose),
		"half_open_max_usd":        norm(r.HalfOpenMaxUSD),
	}
	// Absent when off: the hash of a policy without the mode does not change.
	if d := r.Degraded; d != nil {
		coins := map[string]any{}
		for k, v := range d.Coins {
			coins[k] = v
		}
		out["degraded"] = map[string]any{"max_usd": norm(d.MaxUSD), "coin_ids": coins}
	}
	return out
}

// RulesFromMap reads back a Map (from a stored record).
func RulesFromMap(m map[string]any) (Rules, error) {
	str := func(v any) string { s, _ := v.(string); return s }
	num := func(v any) int {
		n, ok := v.(interface{ Int64() (int64, error) })
		if !ok {
			if i, ok := v.(int64); ok {
				return int(i)
			}
			return 0
		}
		i, _ := n.Int64()
		return int(i)
	}
	moves, _ := m["max_move_percent"].(map[string]any)
	pools, _ := m["pools"].(map[string]any)
	r := Rules{
		Pools:     map[string]string{},
		MaxMove5m: str(moves["m5"]), MaxMove15m: str(moves["m15"]), MaxMove1h: str(moves["h1"]),
		MinVolume1hUSD: str(m["min_volume_1h_usd"]), MaxReserveDropPct: str(m["max_reserve_drop_percent"]),
		MaxDataAgeSeconds: num(m["max_data_age_seconds"]), LookbackSeconds: num(m["lookback_seconds"]),
		NormalToClose: num(m["normal_samples_to_close"]), HalfOpenMaxUSD: str(m["half_open_max_usd"]),
	}
	for k, v := range pools {
		r.Pools[k] = str(v)
	}
	if d, ok := m["degraded"].(map[string]any); ok {
		r.Degraded = &Degraded{MaxUSD: str(d["max_usd"]), Coins: map[string]string{}}
		coins, _ := d["coin_ids"].(map[string]any)
		for k, v := range coins {
			r.Degraded.Coins[k] = str(v)
		}
	}
	return r, r.Validate()
}
