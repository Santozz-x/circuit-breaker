# FIXTURE / REPLAY data

Real Coingecko responses, byte for byte as the API returned them. Not live data. Used by the tests and by `cbctl breaker replay`. No key and no personal data.

| File | Request | Captured |
|---|---|---|
| `replay_sol_usdc_ohlcv_2026-12-04.json` | `/onchain/networks/solana/pools/Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE/ohlcv/minute?aggregate=5&limit=70` before 2026-12-05 00:30 UTC | 2026-12-09 |
| `pool_sol_usdc_2026-12-09.json` | `/onchain/networks/solana/pools/Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE` | 2026-12-09 |

Powered by CoinGecko API.
