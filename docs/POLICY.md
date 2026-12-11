# Policy and decision engine (T3.3, T3.4, T3.5, T6.1)

Package `internal/policy`. Example file: `config/policy.example.yaml`.

## Policy file

Strict YAML: an unknown field, a duplicate key, more than one document and any out-of-range value abort the start (`ErrInvalid`). USD limits are decimal strings with up to 6 decimal places (no sign, no scientific notation). `limits.daily_usd` cannot be lower than `limits.per_operation_usd`.

The hash (`Policy.Hash()`) is the SHA-256 of the canonical form of the content: comments, list order and formatting (`"50"` vs `"50.0"`) do not change the hash; any value that changes the decision does. Every decision record carries the name, version and hash. `policy.Register` stores a `policy_change` record (previous and new hash) when the hash differs from the last registered one; call it on every start.

## Rules and reason codes (stable)

| Code | When |
|---|---|
| `AMOUNT_INVALID` | amount zero or above 2^53-1 minimum units |
| `ASSET_NOT_ALLOWED` | asset outside the policy, or the resolved asset differs from the requested one |
| `DESTINATION_INVALID` / `DESTINATION_NOT_ALLOWED` | destination is not a public key / outside the allowlist |
| `NO_COVERAGE` | Coingecko has no price for the mainnet mint |
| `DATA_UNAVAILABLE` | error or missing price, invalid price |
| `QUOTE_MINT_MISMATCH` | the received price belongs to another mint |
| `STALE_DATA` / `MISSING_TIMESTAMP` / `FUTURE_TIMESTAMP` | freshness (package `market`) |
| `LIMIT_PER_OPERATION_EXCEEDED` | USD value above the per-operation limit |
| `LIMIT_DAILY_EXCEEDED` | daily spend + value above the daily limit |
| `SPEND_UNKNOWN` | daily spend unknown or errored |
| `PRICE_DIVERGENCE` | only with `audit` enabled: the second source (onchain price) of the same mint diverges from the primary price above the tolerance |
| `AUDIT_UNAVAILABLE` | only with `audit` enabled: the second source failed, does not cover the asset, belongs to the wrong mint or could not be measured |
| `ANALYST_BLOCK` | only with `analyst` required: the model objected |
| `ANALYST_INVALID` | only with `analyst` required: the model output failed the parser or the validator |
| `ANALYST_UNAVAILABLE` | only with `analyst` required: the model did not answer, or the review was not run |
| `BREAKER_OPEN` / `BREAKER_UNAVAILABLE` / `BREAKER_HALF_OPEN_LIMIT` / `BREAKER_DEGRADED_LIMIT` | only with `breaker`: see `docs/BREAKER.md` |
| `POLICY_UNAVAILABLE` / `INTERNAL_ERROR` | missing policy / panic during evaluation |

Limits are compared as exact fractions (`math/big`): a value equal to the limit passes; 1 micro-USD above blocks. All applicable reasons are listed, not only the first.

## Second-source audit (T6.1)

Optional block `audit.max_divergence_bps` (integer from 1 to 10000; 100 = 1%). Without the block nothing changes: the hash of a policy without audit is the same as before T6.1 (pinned by a test), so nobody sees a `policy_change` without having touched the policy. With the block, the decision is only APPROVE if the second source (`/onchain/simple/networks/solana/token_price/{mint}`) agrees with `/simple` within the tolerance.

With `audit.pools` (one pool address per asset, as in the example) the second source is instead the price of that pool (`/onchain/networks/solana/pools/{pool}`, `base_token_price_usd`; the answer must be about that pool and its base token must be the mint). The pools are part of the policy hash and of the `policy_change` record, so `cbctl verify` knows which source the second price had to come from. Use it: the aggregated token price was seen frozen for many minutes (`docs/COINGECKO.md`). The price is quoted by the pool the breaker also watches, so a pool that is wrong affects both; it is still a different figure from `/simple`, and a disagreement blocks.

- The divergence is `|primary - second| / primary x 10000`, as an exact fraction (`math/big`). The engine **recomputes** it from the two prices; the number the caller brings is not used. A value equal to the limit passes; above blocks (the `50.00` text in the evidence truncates, the comparison does not).
- Second source down, with no coverage, for another mint, equal to the primary source or unreadable: BLOCK `AUDIT_UNAVAILABLE`. Never "I could not check, so it passes".
- Without a primary price there is nothing to check: the reason is the price one, with no audit noise, and the second query is not even made.
- It only tightens: the audit adds reasons and never removes any. Tested by comparing the same input with and without audit.
- Integer YAML fields (`version`, `data.*`, `authorization.validity_seconds`, `audit.max_divergence_bps`) reject `50.5`, `5e1` and `60.0`: the YAML decoder used to truncate silently and the policy would be worth something different from what is written. Found during this work.
- The decision evidence gains the `audit` block (status `OK` / `DIVERGENT` / `UNAVAILABLE`, tolerance, second price, raw call id, divergence). The `policy_change` record carries `audit_max_divergence_bps`, which is the trust anchor of `cbctl verify`.

### Tolerance in the example

Measurements below: powered by CoinGecko API.

`config/policy.example.yaml` uses 150 bps with the pool as second source. Measured on SOL, 24 samples over 8 minutes on 2026-12-09, `/simple` against the pool: 0.50 to 35.49 bps (median 9.64, p90 19.13). In the same samples the aggregated onchain price stayed within 2.12 to 32.24 bps but returned the same value 19 times in a row while the pool price changed (22 distinct values in 24). Earlier measurements of the aggregated source: 20.15 to 28.18 bps (2026-12-09), 86 to 105 bps (2026-12-08) and 187.60 bps with it frozen during a fall (2026-12-09). The tolerance covers what we saw of the pool with room to spare and still catches a tampered quote. It is a policy choice over a small time window; revisit it with more data. Calibration test: `go test -tags integration -run TestCalibrateDivergenceBetweenSources ./internal/market` (spends 3 calls per sample and reports both second sources).

## LLM analyst (T6.2)

Optional block `analyst.required: true`; the full contract is in `docs/ANALYST.md`. Without the block (or with `required: false`) nothing changes and the policy hash is the same as before (pinned by a test). With it, the engine runs the analyst step **last** and only over a decision every other rule approved; it adds a reason or nothing, so it can only tighten (property test over 5000 random inputs). `Policy.EvaluateBase` runs the same rules without that step, for the gateway to decide whether the model is worth calling. The `policy_change` record carries `analyst_required`, the trust anchor for `cbctl verify`.

## Fail closed

`Evaluate` only returns APPROVE if every rule passed explicitly. An error, `nil`, missing data, a zeroed clock or a panic becomes BLOCK with a reason. A BLOCK never has a validity and `Authorized` returns false. A BLOCK decision also becomes an evidence record (`Decision.Record`): refusing without a trace would be a silent failure. If the evidence cannot be stored (e.g. invalid UTF-8 in the input), the error propagates and execution must not proceed.

`Decision.Authorized(now)` is what the executor calls right before signing: valid only until `ExpiresAt` (inclusive).

## What the engine takes as given

- The daily spend (`Inputs.DailySpentUSD`) comes from the caller. The gateway reads it from the database (`docs/GATEWAY.md`) and counts approved-but-not-executed as spent, the conservative choice.
- The engine trusts the `Asset` the caller resolved from the asset allowlist (`market.Registry`); it checks the symbol and the mint of the price, it does not redo the resolution.
- Verdicts are `APPROVE` or `BLOCK`. A human review step (`REVIEW`) is not implemented.
