package breaker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"time"

	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/market"
)

// ErrData: the market data cannot be used. The caller treats it as "the
// breaker does not know", which blocks.
var ErrData = errors.New("breaker: market data unusable")

// Anomaly codes (they go into the evidence; do not rename).
const (
	Move5m      = "PRICE_MOVE_5M"
	Move15m     = "PRICE_MOVE_15M"
	Move1h      = "PRICE_MOVE_1H"
	LowVolume   = "LOW_VOLUME"
	ReserveDrop = "RESERVE_DROP"
)

// Candle is one 5-minute candle; Time is its opening instant.
type Candle struct {
	Time          int64
	Close, Volume string
}

// Observation is what two recorded calls say about the pool.
type Observation struct {
	Pool       string
	Candles    []Candle // oldest first
	ReserveUSD string   // empty only in replay: history has no reserve
	Tx1h       int64
	CandleCall string
	PoolCall   string
	ObservedAt time.Time
}

// Anomaly is one breached rule.
type Anomaly struct {
	Code   string
	Detail string
}

// Reading is the evaluation of an observation.
type Reading struct {
	Anomalies                     []Anomaly
	Change5m, Change15m, Change1h string // signed percent of the newest candle
	Volume1hUSD                   string
	DataTime                      time.Time
}

// Fetch asks Coingecko for the candles and the current state of the pool.
func Fetch(ctx context.Context, g market.Getter, r Rules, pool, mint string) (*Observation, error) {
	path := "/onchain/networks/solana/pools/" + pool
	c, err := g.Get(ctx, path+"/ohlcv/minute", map[string]string{
		"aggregate": "5", "currency": "usd", "token": "base", "limit": strconv.Itoa(r.candleLimit()),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: candles: %w", ErrData, err)
	}
	p, err := g.Get(ctx, path, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: pool: %w", ErrData, err)
	}
	return Parse(c, p, pool, mint)
}

func decode(rec *coingecko.CallRecord, v any) error {
	if rec == nil || rec.Status != 200 {
		return fmt.Errorf("%w: no successful response", ErrData)
	}
	d := json.NewDecoder(bytes.NewReader(rec.Body))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%w: unreadable response", ErrData)
	}
	return nil
}

func positive(s string) bool {
	x, ok := new(big.Rat).SetString(s)
	return ok && x.Sign() > 0 && len(s) <= 64
}

// ParseCandles reads an ohlcv response. The base token of the pool must be the
// asset's mint: a pool of something else must never feed the breaker.
func ParseCandles(rec *coingecko.CallRecord, mint string) ([]Candle, error) {
	var out struct {
		Data struct {
			Attributes struct {
				List [][]json.Number `json:"ohlcv_list"`
			} `json:"attributes"`
		} `json:"data"`
		Meta struct {
			Base struct {
				Address string `json:"address"`
			} `json:"base"`
		} `json:"meta"`
	}
	if err := decode(rec, &out); err != nil {
		return nil, err
	}
	if out.Meta.Base.Address != mint {
		return nil, fmt.Errorf("%w: the pool base token is not the asset mint", ErrData)
	}
	seen := map[int64]bool{}
	var cs []Candle
	for _, row := range out.Data.Attributes.List {
		if len(row) != 6 {
			return nil, fmt.Errorf("%w: malformed candle", ErrData)
		}
		t, err := row[0].Int64()
		closing, volume := row[4].String(), row[5].String()
		v, vok := new(big.Rat).SetString(volume)
		if err != nil || t <= 0 || seen[t] || !positive(closing) || !vok || v.Sign() < 0 || len(volume) > 64 {
			return nil, fmt.Errorf("%w: malformed candle", ErrData)
		}
		seen[t] = true
		cs = append(cs, Candle{Time: t, Close: closing, Volume: volume})
	}
	if len(cs) == 0 {
		return nil, fmt.Errorf("%w: no candles", ErrData)
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].Time < cs[j].Time })
	return cs, nil
}

// Parse builds the observation from the two raw records.
func Parse(candles, pool *coingecko.CallRecord, address, mint string) (*Observation, error) {
	cs, err := ParseCandles(candles, mint)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			Attributes struct {
				Address      string `json:"address"`
				Reserve      string `json:"reserve_in_usd"`
				Transactions struct {
					H1 struct {
						Buys  json.Number `json:"buys"`
						Sells json.Number `json:"sells"`
					} `json:"h1"`
				} `json:"transactions"`
			} `json:"attributes"`
			Relationships struct {
				Base struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"base_token"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := decode(pool, &out); err != nil {
		return nil, err
	}
	a := out.Data.Attributes
	if a.Address != address || out.Data.Relationships.Base.Data.ID != "solana_"+mint {
		return nil, fmt.Errorf("%w: the answer is not about the pinned pool of the asset", ErrData)
	}
	buys, e1 := a.Transactions.H1.Buys.Int64()
	sells, e2 := a.Transactions.H1.Sells.Int64()
	if !positive(a.Reserve) || e1 != nil || e2 != nil || buys < 0 || sells < 0 {
		return nil, fmt.Errorf("%w: pool without reserve or transactions", ErrData)
	}
	return &Observation{
		Pool: address, Candles: cs, ReserveUSD: a.Reserve, Tx1h: buys + sells,
		CandleCall: candles.ID, PoolCall: pool.ID, ObservedAt: pool.FetchedAt.UTC(),
	}, nil
}

// closeAt is the close of the last candle at or before t.
func closeAt(cs []Candle, t int64) (*big.Rat, bool) {
	i := sort.Search(len(cs), func(i int) bool { return cs[i].Time > t })
	if i == 0 {
		return nil, false
	}
	return rat(cs[i-1].Close), true
}

// move is the signed percent change of candle c against n candles before.
func move(cs []Candle, c Candle, n int64) (*big.Rat, error) {
	prev, ok := closeAt(cs, c.Time-n*candleSeconds)
	if !ok {
		return nil, fmt.Errorf("%w: not enough history", ErrData)
	}
	d := new(big.Rat).Sub(rat(c.Close), prev)
	d.Quo(d, prev)
	return d.Mul(d, big.NewRat(100, 1)), nil
}

// Evaluate applies the rules to the observation at instant now. reserveRef is
// the highest reserve seen recently ("" when there is no history).
//
// A price breach on any candle inside the lookback counts, so a crash that
// happened between two readings, or just before a restart, is still seen.
func Evaluate(r Rules, o *Observation, reserveRef string, now time.Time) (*Reading, error) {
	if o == nil || len(o.Candles) == 0 {
		return nil, fmt.Errorf("%w: no observation", ErrData)
	}
	cs := o.Candles
	last := cs[len(cs)-1]
	age := now.Unix() - last.Time
	if age > int64(r.MaxDataAgeSeconds) {
		return nil, fmt.Errorf("%w: newest candle is %ds old", ErrData, age)
	}
	if age < -60 {
		return nil, fmt.Errorf("%w: newest candle is in the future", ErrData)
	}
	rd := &Reading{DataTime: time.Unix(last.Time, 0).UTC()}
	windows := []struct {
		code, limit string
		n           int64
		dst         *string
	}{{Move5m, r.MaxMove5m, 1, &rd.Change5m}, {Move15m, r.MaxMove15m, 3, &rd.Change15m}, {Move1h, r.MaxMove1h, 12, &rd.Change1h}}
	for _, w := range windows {
		cur, err := move(cs, last, w.n)
		if err != nil {
			return nil, err
		}
		*w.dst = cur.FloatString(4)
		limit := rat(w.limit)
		worst, at := new(big.Rat), int64(0)
		for _, c := range cs {
			// The candle is inside the lookback while it has not closed longer ago than that.
			if c.Time+candleSeconds < now.Unix()-int64(r.LookbackSeconds) {
				continue
			}
			m, err := move(cs, c, w.n)
			if err != nil {
				return nil, err
			}
			if new(big.Rat).Abs(m).Cmp(limit) > 0 && new(big.Rat).Abs(m).Cmp(new(big.Rat).Abs(worst)) > 0 {
				worst, at = m, c.Time
			}
		}
		if at != 0 {
			rd.Anomalies = append(rd.Anomalies, Anomaly{w.code, fmt.Sprintf("%s%% at %s, limit %s%%",
				worst.FloatString(2), time.Unix(at, 0).UTC().Format("15:04Z"), w.limit)})
		}
	}
	volume := new(big.Rat)
	for _, c := range cs {
		if c.Time > last.Time-12*candleSeconds {
			volume.Add(volume, rat(c.Volume))
		}
	}
	rd.Volume1hUSD = volume.FloatString(2)
	if volume.Cmp(rat(r.MinVolume1hUSD)) < 0 {
		rd.Anomalies = append(rd.Anomalies, Anomaly{LowVolume, fmt.Sprintf("%s USD in the last hour, minimum %s", rd.Volume1hUSD, r.MinVolume1hUSD)})
	}
	if reserveRef != "" && o.ReserveUSD != "" {
		ref := rat(reserveRef)
		if ref.Sign() > 0 {
			drop := new(big.Rat).Sub(ref, rat(o.ReserveUSD))
			drop.Quo(drop, ref).Mul(drop, big.NewRat(100, 1))
			if drop.Cmp(rat(r.MaxReserveDropPct)) > 0 {
				rd.Anomalies = append(rd.Anomalies, Anomaly{ReserveDrop, fmt.Sprintf("reserve down %s%% from %s USD, limit %s%%",
					drop.FloatString(2), ref.FloatString(0), r.MaxReserveDropPct)})
			}
		}
	}
	return rd, nil
}

// Codes lists the anomaly codes.
func (r *Reading) Codes() []string {
	out := make([]string, len(r.Anomalies))
	for i, a := range r.Anomalies {
		out[i] = a.Code
	}
	return out
}
