package breaker

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/market"
)

// Degraded mode: when the candles of the pinned pool are late or cannot be
// fetched, the price moves are judged on Coingecko's aggregate series of the
// coin instead. It is weaker (no volume of the pool), so it only allows small
// operations and never helps the breaker to close again.

// ModeDegraded marks a reading that used the aggregate series (it goes into the
// evidence; do not rename).
const ModeDegraded = "degraded"

// Degraded is the optional configuration of the mode: nil = off.
type Degraded struct {
	MaxUSD string            // ceiling of one operation while degraded
	Coins  map[string]string // asset symbol -> pinned Coingecko coin id
}

// Fallback is what replaced the pool candles in an observation.
type Fallback struct {
	Reason     string // why the pool candles could not be used
	CoinID     string
	SeriesCall string
	Series     []Candle // 5-minute closes of the aggregate series, oldest first
	LastPoint  time.Time
}

func seriesPath(coinID string) string { return "/coins/" + coinID + "/market_chart" }

func seriesParams() map[string]string { return map[string]string{"vs_currency": "usd", "days": "1"} }

// CheckSeriesCall says whether a stored call is the series of that coin. The
// response carries no coin name, so the request is what binds it to the asset.
func CheckSeriesCall(rec *coingecko.CallRecord, coinID string) error {
	if rec == nil || rec.Endpoint != seriesPath(coinID) {
		return fmt.Errorf("%w: the call is not the series of %q", ErrData, coinID)
	}
	want := seriesParams()
	if len(rec.Params) != len(want) {
		return fmt.Errorf("%w: unexpected parameters in the series call", ErrData)
	}
	for k, v := range want {
		if rec.Params[k] != v {
			return fmt.Errorf("%w: unexpected parameters in the series call", ErrData)
		}
	}
	return nil
}

// parseSeries turns the points of market_chart into 5-minute closes: the close
// of a bucket is its last point.
func parseSeries(rec *coingecko.CallRecord) ([]Candle, time.Time, error) {
	var out struct {
		Prices [][]json.Number `json:"prices"`
	}
	if err := decode(rec, &out); err != nil {
		return nil, time.Time{}, err
	}
	bad := fmt.Errorf("%w: malformed price series", ErrData)
	type point struct {
		ms    int64
		price string
	}
	ps := make([]point, 0, len(out.Prices))
	for _, row := range out.Prices {
		if len(row) != 2 {
			return nil, time.Time{}, bad
		}
		ms, err := row[0].Int64()
		price := row[1].String()
		if err != nil || ms <= 0 || !positive(price) {
			return nil, time.Time{}, bad
		}
		ps = append(ps, point{ms, price})
	}
	if len(ps) == 0 {
		return nil, time.Time{}, fmt.Errorf("%w: empty price series", ErrData)
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].ms < ps[j].ms })
	var cs []Candle
	for _, p := range ps {
		open := p.ms/1000 - (p.ms/1000)%candleSeconds
		if n := len(cs); n > 0 && cs[n-1].Time == open {
			cs[n-1].Close = p.price
			continue
		}
		cs = append(cs, Candle{Time: open, Close: p.price})
	}
	return cs, time.UnixMilli(ps[len(ps)-1].ms).UTC(), nil
}

// ParseDegraded builds a degraded observation from the raw records. candles may
// be nil (the call failed); when present, they still count against the asset.
func ParseDegraded(candles, pool, series *coingecko.CallRecord, address, mint, coinID, reason string) (*Observation, error) {
	o := &Observation{Pool: address}
	if candles != nil {
		cs, err := ParseCandles(candles, mint)
		if err != nil {
			return nil, err
		}
		o.Candles, o.CandleCall = cs, candles.ID
	}
	if err := o.readPool(pool, address, mint); err != nil {
		return nil, err
	}
	if err := CheckSeriesCall(series, coinID); err != nil {
		return nil, err
	}
	points, last, err := parseSeries(series)
	if err != nil {
		return nil, err
	}
	o.Fallback = &Fallback{Reason: reason, CoinID: coinID, SeriesCall: series.ID, Series: points, LastPoint: last}
	return o, nil
}

// fetchDegraded replaces the pool candles with the aggregate series. The pool
// call is still required: the reserve rule has no other source.
func fetchDegraded(ctx context.Context, g market.Getter, candles *coingecko.CallRecord, address, mint, coinID, reason string) (*Observation, error) {
	pool, err := g.Get(ctx, poolPath(address), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %s; pool: %w", ErrData, reason, err)
	}
	series, err := g.Get(ctx, seriesPath(coinID), seriesParams())
	if err != nil {
		return nil, fmt.Errorf("%w: %s; aggregate series: %w", ErrData, reason, err)
	}
	return ParseDegraded(candles, pool, series, address, mint, coinID, reason)
}

// dense refuses a series with holes in the stretch the moves are measured on:
// across a hole, "5 minutes ago" would silently be much older.
func dense(r Rules, cs []Candle) error {
	from := cs[len(cs)-1].Time - int64(r.candleLimit())*candleSeconds
	if cs[0].Time > from {
		return fmt.Errorf("%w: price series too short", ErrData)
	}
	for i := 1; i < len(cs); i++ {
		if cs[i].Time > from && cs[i].Time-cs[i-1].Time > 2*candleSeconds {
			return fmt.Errorf("%w: hole in the price series", ErrData)
		}
	}
	return nil
}

// evaluateDegraded applies the price rules to the series. Late pool candles can
// only add anomalies, never remove one.
func evaluateDegraded(r Rules, o *Observation, reserveRef string, now time.Time) (*Reading, error) {
	f := o.Fallback
	if r.Degraded == nil || len(f.Series) == 0 {
		return nil, fmt.Errorf("%w: degraded mode is not configured", ErrData)
	}
	age := now.Unix() - f.LastPoint.Unix()
	if age > int64(r.MaxDataAgeSeconds) {
		return nil, fmt.Errorf("%w: newest point of the aggregate series is %ds old", ErrData, age)
	}
	if age < -60 {
		return nil, fmt.Errorf("%w: newest point of the aggregate series is in the future", ErrData)
	}
	if err := dense(r, f.Series); err != nil {
		return nil, err
	}
	rd := &Reading{DataTime: f.LastPoint, Degraded: true}
	if err := priceRules(r, f.Series, rd, now); err != nil {
		return nil, err
	}
	if len(o.Candles) > 0 {
		late := &Reading{}
		if err := priceRules(r, o.Candles, late, now); err == nil {
			for _, a := range late.Anomalies {
				if !has(rd.Anomalies, a.Code) {
					rd.Anomalies = append(rd.Anomalies, Anomaly{a.Code, "pool candles: " + a.Detail})
				}
			}
		}
	}
	reserveRule(r, o, reserveRef, rd)
	sort.SliceStable(rd.Anomalies, func(i, j int) bool { return codeRank[rd.Anomalies[i].Code] < codeRank[rd.Anomalies[j].Code] })
	return rd, nil
}

var codeRank = map[string]int{Move5m: 1, Move15m: 2, Move1h: 3, LowVolume: 4, ReserveDrop: 5}

func has(as []Anomaly, code string) bool {
	for _, a := range as {
		if a.Code == code {
			return true
		}
	}
	return false
}

// reserveRule is the liquidity check, the same in both modes.
func reserveRule(r Rules, o *Observation, reserveRef string, rd *Reading) {
	if reserveRef == "" || o.ReserveUSD == "" {
		return
	}
	ref := rat(reserveRef)
	if ref.Sign() <= 0 {
		return
	}
	drop := new(big.Rat).Sub(ref, rat(o.ReserveUSD))
	drop.Quo(drop, ref).Mul(drop, big.NewRat(100, 1))
	if drop.Cmp(rat(r.MaxReserveDropPct)) > 0 {
		rd.Anomalies = append(rd.Anomalies, Anomaly{ReserveDrop, fmt.Sprintf("reserve down %s%% from %s USD, limit %s%%",
			drop.FloatString(2), ref.FloatString(0), r.MaxReserveDropPct)})
	}
}
