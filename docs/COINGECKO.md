# How Coingecko is used (T1.3)

Measured with the hackathon Analyst key on 2026-12-08, `https://pro-api.coingecko.com/api/v3`, header `x-cg-pro-api-key`. Live data changes; the numbers below are snapshots. The full record of the 2026-12-07 measurements is in the endpoints doc of the planning folder.

## Core path (deciding a transfer)

| Function in the system | Endpoint | Measured | Decision that depends on it |
|---|---|---|---|
| Price with the source timestamp | `/simple/token_price/solana?contract_addresses={mint}&vs_currencies=usd&include_last_updated_at=true` | yes (HTTP 200) | USD limit, freshness (`last_updated_at`) |
| Pool price (second source, `audit.pools`) | `/onchain/networks/solana/pools/{pool}` | yes (HTTP 200) | auditor: divergence between sources |
| Aggregated onchain price (second source without `audit.pools`) | `/onchain/simple/networks/solana/token_price/{mint}` | yes (HTTP 200) | same, but seen frozen (below) |
| Asset coverage | mint absent from both responses | yes, a real nonexistent mint | `NO_COVERAGE` |

Circuit breaker (`internal/breaker`, `docs/BREAKER.md`): `/onchain/networks/solana/pools/{pool}` and its `/ohlcv/minute`, on one pinned pool.

Package: `internal/market`. Receipt of every call: `internal/coingecko` (raw body + SHA-256).

## What the measurement taught

1. **A nonexistent mint is not an error**: HTTP 200 with `token_prices: {}` (onchain) or `{}` (simple). Coverage = mint present in the response.
2. **The sources diverge**: SOL on 2026-12-08, `/simple` 59.86 and onchain 60.49 (1.05%). The auditor (T6.1) uses that difference; the tolerance came from data: 15 samples on 2026-12-09 gave 20.15 to 28.18 bps (median 24.96; the onchain price stayed constant at 62.5658 during the ~5 minutes while `/simple` varied between 62.39 and 62.44). See `docs/POLICY.md`.
3. **Only `/simple` reports the timestamp** (`last_updated_at`, 6 s old at measurement time). The onchain price reports none. That is why freshness uses only the source timestamp: data without a timestamp is refused (`MISSING_TIMESTAMP`), and the instant at which we received the response never counts as freshness.
4. **`/simple` returns a floating-point JSON number** (e.g. `59.97`); onchain returns a string. The parser keeps the literal as a string and all arithmetic uses `math/big`.

5. **The onchain token price can freeze.** On 2026-12-09 `/onchain/simple/.../token_price` (and `/onchain/networks/solana/tokens/{mint}`) returned exactly 62.388913582993069966157440388 for SOL from at least 18:59 to 19:15 UTC, while `/simple` and the SOL/USDC pool moved to 61.2. The auditor then measured 187.60 bps and blocked (fail closed, but a false divergence). The pool endpoint was live in the same minutes (61.20, 6 bps from `/simple`). **Fixed** the same day: with `audit.pools` the auditor uses the pool price (`docs/POLICY.md`).

6. **Onchain data can lag by minutes.** On 2026-12-09 at 19:57:53 UTC the newest trade of the SOL/USDC Orca pool in `/trades` was from 19:49:56 and the newest 5 min candle had started 773 s earlier, while a mainnet RPC showed 99 successful transactions on the pool between 19:55:59 and 19:58:01. The breaker answered `BREAKER_UNAVAILABLE` (`max_data_age_seconds` 600) and blocked: correct, and a risk for a live demo.
7. **It got much worse the same day.** During a 71 minute run (19:52 to 21:02 UTC) the newest candle reached 3,271 s of age and 15 of 19 legitimate requests were refused only for that. The candles of the gap appeared later, with volume: it was indexing delay. Five large SOL/USDC pools showed the same delay at once, so another pool does not help.
8. **The aggregate series stayed fresh.** 89 samples, one a minute, 21:06 to 22:34 UTC: `/coins/solana/market_chart?days=1` was 76 to 116 s old with no errors, while the pool candles were over 600 s old in 6 samples and failed with a timeout in 4. This is what the degraded mode of the breaker relies on (`docs/BREAKER.md`).
9. **5-minute history of the aggregate series is not available to us.** `market_chart/range` returned hourly points for past windows, and `interval=5m` answered HTTP 401 (Enterprise only).

## Refusal reasons of this module (stable codes)

`NO_COVERAGE`, `STALE_DATA`, `MISSING_TIMESTAMP`, `FUTURE_TIMESTAMP`. The auditor adds `PRICE_DIVERGENCE` and `AUDIT_UNAVAILABLE` (in the policy).

## What was NOT measured

- **Demo key**: we do not have one. The T1.3 criterion ("the core path works with a Demo key so a judge can run it with their own key") **is still open**. Besides measuring, the client currently only talks to `pro-api.coingecko.com`; supporting the Demo key needs its own host and header, which I have not verified yet. Do not claim Demo compatibility until measured.
- Analyst extras (per-token OHLCV, trades, WebSocket) stay outside the core path until T1.6/T1.7.

## Assets

`config/assets.example.json`: native SOL valued through mainnet wrapped SOL (`So111...112`). A test SPL token arrives when T5.1 creates the mint on devnet (it needs devnet SOL). The allowlist is validated at startup (the mint is a 32-byte public key, no duplicates, no extra fields) and has a canonical hash that goes into every record.
