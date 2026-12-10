package breaker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

// TypeTransition is the evidence record of a state change (T4.5).
const TypeTransition = "breaker_transition"

const timeLayout = "2006-01-02T15:04:05.000Z"

// cacheFor is how long a reading is reused, so a burst of requests does not
// become a burst of Coingecko calls.
const cacheFor = 20 * time.Second

// Status is what the policy engine receives for one asset.
type Status struct {
	State       string
	Observation *Observation
	ReserveRef  string
	Err         error // set when there is no usable reading: it blocks
}

// Storage is what the monitor needs from the database.
type Storage interface {
	LoadBreakerState(ctx context.Context, asset string) ([]byte, error)
	SaveBreakerState(ctx context.Context, asset string, data []byte) error
	AppendEvidence(ctx context.Context, r *evidence.Record) error
}

// Monitor reads the signals, moves the state machine and records transitions.
type Monitor struct {
	Rules      Rules
	PolicyHash string
	Getter     market.Getter
	Storage    Storage
	Now        func() time.Time
	Log        *log.Logger

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	at     time.Time
	status Status
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// LoadState reads the persisted machine of an asset (CLOSED when there is none).
func LoadState(ctx context.Context, s Storage, asset string) (Machine, error) {
	data, err := s.LoadBreakerState(ctx, asset)
	if errors.Is(err, store.ErrNotFound) {
		return Machine{State: Closed}, nil
	}
	if err != nil {
		return Machine{}, err
	}
	var st Machine
	if err := json.Unmarshal(data, &st); err != nil || (st.State != Closed && st.State != Open && st.State != HalfOpen) {
		return Machine{}, fmt.Errorf("breaker: unreadable state of %s", asset)
	}
	return st, nil
}

// Check reads the asset now. It never returns an optimistic answer: any
// failure goes into Status.Err.
func (m *Monitor) Check(ctx context.Context, a market.Asset) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if c, ok := m.cache[a.Symbol]; ok && now.Sub(c.at) >= 0 && now.Sub(c.at) < cacheFor {
		return c.status
	}
	st := m.read(ctx, a)
	if st.Err == nil {
		if m.cache == nil {
			m.cache = map[string]cached{}
		}
		m.cache[a.Symbol] = cached{now, st}
	}
	return st
}

func (m *Monitor) read(ctx context.Context, a market.Asset) Status {
	if _, ok := m.Rules.Pools[a.Symbol]; !ok {
		return Status{Err: fmt.Errorf("%w: no pool pinned for %s", ErrData, a.Symbol)}
	}
	machine, err := LoadState(ctx, m.Storage, a.Symbol)
	if err != nil {
		return Status{Err: err}
	}
	obs, err := Fetch(ctx, m.Getter, m.Rules, a.Symbol, a.MainnetMint, m.now)
	now := m.now()
	var reading *Reading
	ref := machine.ReserveRef(now)
	if err == nil {
		reading, err = Evaluate(m.Rules, obs, ref, now)
	}
	reserve := ""
	if obs != nil {
		reserve = obs.ReserveUSD
	}
	next, tr := Next(machine, m.Rules, reading, reserve, now)
	if reading != nil && reading.Degraded && m.Log != nil {
		m.Log.Printf("breaker %s: degraded, judged on the aggregate series: %s", a.Symbol, obs.Fallback.Reason)
	}
	data, merr := json.Marshal(next)
	if merr == nil {
		merr = m.Storage.SaveBreakerState(ctx, a.Symbol, data)
	}
	if merr != nil {
		return Status{Err: fmt.Errorf("breaker: saving state: %w", merr)}
	}
	if tr != nil {
		if rerr := m.record(ctx, a.Symbol, *tr, obs, reading, ref, now); rerr != nil {
			return Status{Err: fmt.Errorf("breaker: recording the transition: %w", rerr)}
		}
		if m.Log != nil {
			m.Log.Printf("breaker %s: %s -> %s %v", a.Symbol, tr.From, tr.To, reading.Codes())
		}
	}
	if err != nil {
		return Status{State: next.State, Observation: obs, ReserveRef: ref, Err: err}
	}
	return Status{State: next.State, Observation: obs, ReserveRef: ref}
}

func (m *Monitor) record(ctx context.Context, asset string, tr Transition, o *Observation, rd *Reading, ref string, now time.Time) error {
	anomalies := []any{}
	for _, an := range rd.Anomalies {
		anomalies = append(anomalies, map[string]any{"code": an.Code, "detail": an.Detail})
	}
	body := map[string]any{
		"asset": asset, "from": tr.From, "to": tr.To, "at": now.UTC().Format(timeLayout),
		"policy_hash": m.PolicyHash, "anomalies": anomalies, "signals": Signals(o, rd, ref),
	}
	rec, err := evidence.New(fmt.Sprintf("brk_%s_%d", asset, now.UnixNano()), TypeTransition, now, "", body)
	if err != nil {
		return err
	}
	return m.Storage.AppendEvidence(ctx, rec)
}

// Signals is the evidence form of a reading: each number points to the calls
// that produced it.
func Signals(o *Observation, rd *Reading, reserveRef string) map[string]any {
	out := map[string]any{}
	if o != nil {
		out["pool"] = o.Pool
		if o.CandleCall != "" {
			out["candle_call_id"] = o.CandleCall
		}
		if f := o.Fallback; f != nil {
			out["mode"] = ModeDegraded
			out["degraded_reason"] = f.Reason
			out["series_call_id"] = f.SeriesCall
			out["series_coin_id"] = f.CoinID
		}
		out["pool_call_id"] = o.PoolCall
		out["observed_at"] = o.ObservedAt.UTC().Format(timeLayout)
		out["reserve_usd"] = o.ReserveUSD
		out["tx_1h"] = o.Tx1h
	}
	if reserveRef != "" {
		out["reserve_ref_usd"] = reserveRef
	}
	if rd != nil {
		out["data_time"] = rd.DataTime.Format(timeLayout)
		out["change_5m_pct"] = rd.Change5m
		out["change_15m_pct"] = rd.Change15m
		out["change_1h_pct"] = rd.Change1h
		if !rd.Degraded {
			out["volume_1h_usd"] = rd.Volume1hUSD
		}
	}
	return out
}
