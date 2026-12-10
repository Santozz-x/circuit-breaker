package verify

import (
	"context"
	"math/big"
	"slices"
	"strings"
	"time"

	"circuitbreaker/internal/breaker"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
)

// registeredBreakerRules returns the breaker thresholds of the registered
// policy with that hash (nil: that policy has no breaker).
func registeredBreakerRules(ctx context.Context, st Store, policyHash string) (map[string]any, error) {
	recs, err := st.ListEvidenceByTypeSince(ctx, "policy_change", time.Time{})
	if err != nil {
		return nil, err
	}
	for _, pc := range recs {
		if policyHash != "" && str(m(pc.Body["policy"])["hash"]) == policyHash {
			return m(pc.Body["breaker_rules"]), nil
		}
	}
	return nil, nil
}

// checkBreaker checks the circuit breaker of a decision (T4): the signals are
// recomputed from the two stored raw responses with the registered thresholds,
// and an APPROVE only exists when they show nothing wrong.
func (r *run) checkBreaker(ctx context.Context, st Store, rec *evidence.Record) {
	b := rec.Body
	verdict := str(b["verdict"])
	reasons := map[string]bool{}
	if rs, ok := b["reasons"].([]any); ok {
		for _, x := range rs {
			reasons[str(m(x)["code"])] = true
		}
	}
	rm, err := registeredBreakerRules(ctx, st, str(m(b["policy"])["hash"]))
	if err != nil {
		r.add("breaker_policy", Missing, "failed to list policies: %v", err)
		return
	}
	br := m(b["breaker"])
	if br == nil {
		switch {
		case rm == nil:
			r.add("breaker_policy", NA, "policy without a circuit breaker")
		case verdict == "APPROVE":
			r.add("breaker_policy", Fail, "the policy has a breaker and this APPROVE does not carry it")
		default:
			r.add("breaker_policy", NA, "BLOCK without a breaker reading (asset not allowed)")
		}
		return
	}
	if rm == nil {
		r.add("breaker_policy", Fail, "the decision carries a breaker, but the registered policy has none")
		return
	}
	rules, err := breaker.RulesFromMap(rm)
	if err != nil {
		r.add("breaker_policy", Fail, "unreadable registered thresholds: %v", err)
		return
	}
	state := str(br["state"])
	var recorded []string
	if list, ok := br["anomalies"].([]any); ok {
		for _, a := range list {
			recorded = append(recorded, str(a))
		}
	}
	open := state == breaker.Open || len(recorded) > 0
	switch {
	case verdict == "APPROVE" && (open || br["error"] != nil || (state != breaker.Closed && state != breaker.HalfOpen)):
		r.add("breaker_policy", Fail, "APPROVE with the breaker %q, anomalies %v", state, recorded)
		return
	case open && !reasons["BREAKER_OPEN"] && !reasons["BREAKER_UNAVAILABLE"]:
		r.add("breaker_policy", Fail, "open breaker without a BLOCK for it")
		return
	}
	r.add("breaker_policy", OK, "state %q consistent with the verdict %s", state, verdict)

	if str(br["mode"]) == breaker.ModeDegraded {
		r.checkDegraded(ctx, st, rec, rules, br, recorded)
		return
	}

	candleID, poolID := str(br["candle_call_id"]), str(br["pool_call_id"])
	if candleID == "" || str(br["data_time"]) == "" {
		if verdict == "APPROVE" || !reasons["BREAKER_UNAVAILABLE"] {
			r.add("breaker_raw", Fail, "no market reading and no BLOCK for it")
		} else {
			r.add("breaker_raw", NA, "no usable market reading, and the decision was BLOCK")
		}
		return
	}
	candles, err := st.GetCall(ctx, candleID)
	if err != nil {
		r.add("breaker_raw", Fail, "candle call %s: %v", candleID, err)
		return
	}
	pool, err := st.GetCall(ctx, poolID)
	if err != nil {
		r.add("breaker_raw", Fail, "pool call %s: %v", poolID, err)
		return
	}
	r.add("breaker_raw", OK, "calls %s and %s stored with matching hashes", candleID, poolID)

	asset := m(b["asset"])
	obs, err := breaker.Parse(candles, pool, rules.Pools[str(asset["symbol"])], str(asset["mainnet_mint"]))
	if err != nil {
		r.add("breaker_recomputed", Fail, "the raw bodies do not produce a reading: %v", err)
		return
	}
	at, err := time.Parse(time.RFC3339Nano, str(b["decided_at"]))
	if err != nil {
		r.add("breaker_recomputed", Fail, "unreadable decided_at")
		return
	}
	rd, err := breaker.Evaluate(rules, obs, str(br["reserve_ref_usd"]), at)
	if err != nil {
		r.add("breaker_recomputed", Fail, "%v", err)
		return
	}
	got := map[string]string{"change_5m_pct": rd.Change5m, "change_15m_pct": rd.Change15m, "change_1h_pct": rd.Change1h,
		"volume_1h_usd": rd.Volume1hUSD, "reserve_usd": obs.ReserveUSD}
	for field, want := range got {
		if str(br[field]) != want {
			r.add("breaker_recomputed", Fail, "recorded %s %q, recomputed %q", field, str(br[field]), want)
			return
		}
	}
	if !slices.Equal(rd.Codes(), recorded) {
		r.add("breaker_recomputed", Fail, "recorded anomalies %v, recomputed %v", recorded, rd.Codes())
		return
	}
	r.add("breaker_recomputed", OK, "5m %s%%, 15m %s%%, 1h %s%%, volume %s USD, anomalies: %s",
		rd.Change5m, rd.Change15m, rd.Change1h, rd.Volume1hUSD, orNone(rd.Codes()))
}

// checkDegraded is the check of a decision taken on the aggregate series: the
// mode must be registered, the ceiling respected, the pool candles really late
// when they were fetched, and the signals recomputable from the raw bodies.
func (r *run) checkDegraded(ctx context.Context, st Store, rec *evidence.Record, rules breaker.Rules, br map[string]any, recorded []string) {
	b := rec.Body
	asset := m(b["asset"])
	symbol := str(asset["symbol"])
	if rules.Degraded == nil {
		r.add("breaker_degraded", Fail, "degraded reading, but the registered policy has no degraded mode")
		return
	}
	if str(b["verdict"]) == "APPROVE" {
		value, ok := new(big.Rat).SetString(str(m(b["valuation"])["value_usd"]))
		limit, lok := new(big.Rat).SetString(rules.Degraded.MaxUSD)
		if !ok || !lok || value.Cmp(limit) > 0 {
			r.add("breaker_degraded", Fail, "APPROVE of %q USD above the degraded ceiling %s", str(m(b["valuation"])["value_usd"]), rules.Degraded.MaxUSD)
			return
		}
	}
	coinID := rules.Degraded.Coins[symbol]
	seriesID, poolID, candleID := str(br["series_call_id"]), str(br["pool_call_id"]), str(br["candle_call_id"])
	if str(br["data_time"]) == "" {
		if str(b["verdict"]) == "APPROVE" {
			r.add("breaker_raw", Fail, "APPROVE without a usable market reading")
		} else {
			r.add("breaker_raw", NA, "no usable market reading, and the decision was BLOCK")
		}
		return
	}
	series, err := st.GetCall(ctx, seriesID)
	if err != nil {
		r.add("breaker_raw", Fail, "series call %s: %v", seriesID, err)
		return
	}
	pool, err := st.GetCall(ctx, poolID)
	if err != nil {
		r.add("breaker_raw", Fail, "pool call %s: %v", poolID, err)
		return
	}
	var candles *coingecko.CallRecord
	if candleID != "" {
		if candles, err = st.GetCall(ctx, candleID); err != nil {
			r.add("breaker_raw", Fail, "candle call %s: %v", candleID, err)
			return
		}
	}
	r.add("breaker_raw", OK, "series %s and pool %s stored with matching hashes", seriesID, poolID)

	obs, err := breaker.ParseDegraded(candles, pool, series, rules.Pools[symbol], str(asset["mainnet_mint"]), coinID, str(br["degraded_reason"]))
	if err != nil {
		r.add("breaker_recomputed", Fail, "the raw bodies do not produce a reading: %v", err)
		return
	}
	at, err := time.Parse(time.RFC3339Nano, str(b["decided_at"]))
	if err != nil {
		r.add("breaker_recomputed", Fail, "unreadable decided_at")
		return
	}
	if n := len(obs.Candles); n > 0 && at.Unix()-obs.Candles[n-1].Time <= int64(rules.MaxDataAgeSeconds) {
		r.add("breaker_degraded", Fail, "the pool candles were not late: degraded mode was not justified")
		return
	}
	rd, err := breaker.Evaluate(rules, obs, str(br["reserve_ref_usd"]), at)
	if err != nil {
		r.add("breaker_recomputed", Fail, "%v", err)
		return
	}
	got := map[string]string{"change_5m_pct": rd.Change5m, "change_15m_pct": rd.Change15m, "change_1h_pct": rd.Change1h,
		"reserve_usd": obs.ReserveUSD, "series_coin_id": coinID}
	for field, want := range got {
		if str(br[field]) != want {
			r.add("breaker_recomputed", Fail, "recorded %s %q, recomputed %q", field, str(br[field]), want)
			return
		}
	}
	if !slices.Equal(rd.Codes(), recorded) {
		r.add("breaker_recomputed", Fail, "recorded anomalies %v, recomputed %v", recorded, rd.Codes())
		return
	}
	why := "pool candles late"
	if candles == nil {
		why = "pool candle call failed (that failure cannot be re-checked)"
	}
	r.add("breaker_degraded", OK, "within the ceiling of %s USD; %s", rules.Degraded.MaxUSD, why)
	r.add("breaker_recomputed", OK, "aggregate series of %s: 5m %s%%, 15m %s%%, 1h %s%%, anomalies: %s",
		coinID, rd.Change5m, rd.Change15m, rd.Change1h, orNone(rd.Codes()))
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ",")
}
