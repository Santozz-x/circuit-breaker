# Circuit breaker (T4)

A per-asset state machine fed by Coingecko signals of **one pinned pool**. While it is not closed, the asset is restricted whatever the other rules say. It is on when the policy has a `breaker` block; without the block nothing changes and the policy hash is the same as before.

## States

| State | Effect | Leaves when |
|---|---|---|
| `CLOSED` | normal operation | a rule is breached -> `OPEN` |
| `OPEN` | every request for the asset is `BLOCK` (`BREAKER_OPEN`) and the executor sends nothing of it | a reading with no breach -> `HALF_OPEN` |
| `HALF_OPEN` | only operations up to `half_open_max_usd` (`BREAKER_HALF_OPEN_LIMIT` above) | `normal_samples_to_close` normal readings at least a minute apart -> `CLOSED`; any breach -> `OPEN` |

A reading that fails (call error, stale or malformed data, a pool that is not the asset's) changes no state, restarts the count and blocks that request with `BREAKER_UNAVAILABLE`. There is no "could not check, so it passes". The one fallback is the degraded mode below, which still has to read the market.

## Signals

Two calls per reading, both stored raw with their SHA-256:

| Call | Used for |
|---|---|
| `/onchain/networks/solana/pools/{pool}/ohlcv/minute?aggregate=5` | price move over 5 min, 15 min and 1 h (close against close), volume of the last hour, data time |
| `/onchain/networks/solana/pools/{pool}` | reserve (liquidity), transactions of the last hour |

| Code | Rule | Example value |
|---|---|---|
| `PRICE_MOVE_5M` / `15M` / `1H` | absolute move above the limit, on any candle inside `lookback_seconds` | 2% / 3% / 5.5% |
| `LOW_VOLUME` | volume of the last hour below the minimum | 100,000 USD |
| `RESERVE_DROP` | reserve below the highest of the last hour by more than the limit | 30% |

The lookback means a crash that happened between two readings, or just before a restart, still opens the breaker, and keeps it open for that long. Data age is the age of the newest candle (`max_data_age_seconds`); the pool call carries no timestamp. Transactions are recorded as evidence but have no rule: there is no history to calibrate one.

The pool is pinned in the policy (and so hashed and registered) because the pool list of a token starts with implausible entries; the response must say its base token is the asset's mint.

## Degraded mode

Optional (`breaker.degraded` in the policy). Without the block nothing changes and the policy hash is the same as before.

```yaml
  degraded:
    max_usd: "5"
    coin_ids:
      SOL: solana
```

It is used when the candle call fails or the newest candle is older than `max_data_age_seconds`. A response that is malformed or about another token is **not** replaced: it blocks. The price moves are then judged on `/coins/{coin_id}/market_chart?vs_currency=usd&days=1`, taking the last point of each 5 minutes as the close, with the same limits.

| | Normal | Degraded |
|---|---|---|
| Price moves 5 min / 15 min / 1 h | pool candles | aggregate series, plus any breach the late candles already show |
| Volume of the last hour | yes | **no** (the series has no pool volume), except on the late candles |
| Reserve | pool | pool (the call is still required) |
| Ceiling per operation | the policy limit | also `max_usd` (`BREAKER_DEGRADED_LIMIT` above) |
| State machine | opens and recovers | can open, **never** half-opens or closes |

It still blocks with `BREAKER_UNAVAILABLE` when the series is older than `max_data_age_seconds`, in the future, shorter than the window, has a hole above 10 minutes, or the pool call fails.

The record says `mode: degraded`, why, which coin and which calls; `verify` adds the `breaker_degraded` check (the policy has the mode, an `APPROVE` is within the ceiling, the candles really were late) and recomputes the moves from the raw series. When the candle call failed instead of arriving late, that failure cannot be re-checked.

What this trades away: **it is weaker protection than the normal mode**, accepted for small amounts so that a late indexer does not stop everything. The limits were calibrated on pool candles, not on the aggregate series. In 11.7 hours of calm market on 2026-12-09 the two differed by a median of 0.12 to 0.19 points per window (maximum 1.05). How they differ in a fast crash on the 5 and 15 minute windows is **not measured**: 5-minute history of the aggregate series is not in our plan. On the hourly points of the fall of 2026-12-04 both passed the 1 h limit (pool -7.31%, aggregate -6.79%).

## Calibration

Powered by CoinGecko API.

Data: SOL/USDC on Orca (`Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE`), 64,163 candles of 5 minutes, 2026-05-01 to 2026-12-09 (222.8 days, 3 gaps of at most 10 minutes), downloaded on 2026-12-09.

Absolute close-to-close move, percent:

| Window | median | p99 | p99.9 | p99.95 | p99.99 | max |
|---|---|---|---|---|---|---|
| 5 min | 0.09 | 0.79 | 1.47 | 1.85 | 2.89 | 8.88 |
| 15 min | 0.16 | 1.25 | 2.44 | 2.80 | 5.52 | 10.51 |
| 1 h | 0.32 | 2.43 | 4.67 | 5.33 | 7.31 | 14.19 |

**Rule used:** p99.95 of each window, rounded up to the next 0.5 -> **2% / 3% / 5.5%**. Over the period that is 24 episodes (about 3.2 a month), restricted about 0.53% of the time (an episode taken as at least one hour).

| 5m / 15m / 1h | episodes per month | time restricted |
|---|---|---|
| 1 / 1.5 / 3 | 29.0 | 5.61% |
| 1.5 / 2.5 / 4 | 8.3 | 1.47% |
| **2 / 3 / 5.5** | **3.2** | **0.53%** |
| 2.5 / 4 / 6 | 1.3 | 0.24% |
| 3 / 5 / 8 | 0.7 | 0.13% |

Hourly volume (USD): min 29,282; p0.05 140,913; p0.1 202,829; p1 525,842; median 3,147,225. The minimum of 100,000 is below p0.05: it catches a market that dried up, not a quiet night.

**Not calibrated:** `max_reserve_drop_percent` (the API gives no reserve history), `lookback_seconds`, `normal_samples_to_close` and `half_open_max_usd` are choices. The window is one pool and one asset over seven months.

## Replay (labelled, never live)

```bash
go run ./cmd/cbctl breaker replay SOL internal/breaker/testdata/replay_sol_usdc_ohlcv_2026-12-04.json
```

It runs the same rules and machine over recorded candles. The fixture is the real fall of 2026-12-04: the 22:45 UTC candle went from 60.22 to 54.87 (-8.88% in 5 minutes) and the breaker opens when that candle closes, at 22:50; it half-opens at 00:00, reopens at 00:10 on the rebound (+8.35% in 1 h) and half-opens again at 00:30. The pool moved further than the aggregated Coingecko price of SOL, which fell about 7% between the 22:00 and 23:00 points.

## Operation

The gateway reads each asset every minute on its own, and again for a request when the last reading is older than 20 seconds: about 2,900 calls a day per asset. `cbctl breaker status` shows the stored state. Every change of state is an evidence record (`breaker_transition`) with the signals and call ids, anchored like a decision.

Coingecko onchain data can lag (docs/COINGECKO.md): while the newest candle is older than `max_data_age_seconds`, the reading goes to degraded mode, or every request of the asset is blocked with `BREAKER_UNAVAILABLE` when the policy does not have it. Before a live demonstration, send one request and look at the reasons.

## Verification

`cbctl verify <decision id>` checks `breaker_policy` (the registered policy requires it; no `APPROVE` with an open or unread breaker), `breaker_raw` (both calls stored and intact) and `breaker_recomputed` (signals and breaches recomputed from the raw bodies with the registered thresholds).

Limits: the state itself (`OPEN` after the breach left the lookback, or `HALF_OPEN`) comes from the database and is not recomputed; a transition record is checked for hash and anchor, not recomputed; the reserve reference is taken from the record.
