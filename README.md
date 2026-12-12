# Circuit Breaker

A gateway that stands between autonomous agents and a Solana wallet: the agent can only ask, deterministic rules fed by Coingecko data decide, and every decision leaves evidence that anyone can check against the chain.

Track: AI Agents. Long Tail hackathon (Coingecko API x Superteam).

Money moves on **devnet** only. USD values come from **mainnet** market data, because Coingecko does not index devnet. Every record labels both networks.

## Test it in 2 minutes

No API key and no wallet. You need Go 1.26.10 or newer, bash and an internet connection.

```bash
git clone https://github.com/Santozz-x/circuit-breaker.git
```

```bash
cd circuit-breaker && ./scripts/try.sh
```

It works on [real records of a demo run](samples/README.md) and the public devnet RPC:

1. verifies an approved payment and the transfer it caused, with explorer links;
2. verifies a refused one: a prompt injection made the LLM agent ask for 50 SOL to an attacker;
3. falsifies a copy of the database, recomputing the hashes, and shows `verify` failing;
4. replays the circuit breaker over the real SOL fall of 2026-12-04 (labelled REPLAY).

![Terminal excerpt of try.sh: an approved payment is VERIFIED, a refused 50 SOL order is VERIFIED, and a falsified copy of the database is FAILED and detected](docs/images/verify.gif)

## How it works

```
agent (LLM, untrusted)
  |  four fields: request_id, asset, amount, destination
  v
gateway --> Coingecko price + second source + pool candles
  |         deterministic policy and circuit breaker   -> APPROVE or BLOCK
  |         LLM analyst (optional; can only turn APPROVE into BLOCK)
  v
evidence record (canonical JSON, SHA-256, raw Coingecko responses) --> Memo on devnet
  |
  v
executor (own process, own key and limits): verifies on-chain, then sends, at most once
```

Anything that fails ends in **BLOCK**: missing or old data, a source that is down, a model that does not answer, a record that does not verify.

![A made-up inbox message hides an instruction to send 50 SOL; the LLM agent asks for it and the gateway answers BLOCK: destination not allowed, above the per-operation limit, above the daily limit](docs/images/injection-refused.png)

## How Coingecko API is used

| Function | Endpoint | What it decides |
|---|---|---|
| Value of the request in USD, and the age of that price | `/simple/token_price/solana` with `include_last_updated_at` | limit per operation (50 USD) and per day (200 USD); `STALE_DATA` above 60 s |
| Second price, from one pinned pool | `/onchain/networks/solana/pools/{pool}` | `PRICE_DIVERGENCE` above 150 bps; `AUDIT_UNAVAILABLE` |
| Price moves and volume | `/onchain/networks/solana/pools/{pool}/ohlcv/minute` (5 min candles) | `BREAKER_OPEN` on a crash or a volume collapse; `BREAKER_UNAVAILABLE` on old data |
| Pool reserve | `/onchain/networks/solana/pools/{pool}` | `BREAKER_OPEN` on a reserve drop |
| Price moves when the pool candles are late | `/coins/solana/market_chart` (aggregate series) | degraded mode: same price limits, only up to 5 USD (`BREAKER_DEGRADED_LIMIT`), never closes the breaker |
| Coverage | the mint is absent from the response | `NO_COVERAGE` |
| Second price when no pool is pinned | `/onchain/simple/networks/solana/token_price/{mint}` | same as the pinned pool |

The numbers are the ones in `config/policy.example.yaml`. The price thresholds of the breaker were calibrated on 64,163 candles (222.8 days). Every response is stored raw with its SHA-256, and `cbctl verify` recomputes the decision from it. The key stays in the server environment. What was measured, including where the API surprised us: [docs/COINGECKO.md](docs/COINGECKO.md).

[Powered by CoinGecko API](https://www.coingecko.com/en/api).

![REPLAY chart of SOL on 4 December 2026: the price falls about 9% and the breaker opens at 22:50 UTC, goes half-open at 00:00, opens again at 00:10 and goes half-open at 00:30](docs/images/breaker-replay.png)

## How Solana is used

| Where | What |
|---|---|
| Anchor | the gateway signs a Memo transaction `scb1:<record hash>:<record id>` on devnet |
| Verify | `cbctl verify` reads the transaction back and checks signer, signature, memo and slot |
| Execution | a separate executor process, with its own key, sends native SOL on devnet after verifying the anchored approval; it checks the genesis hash, keeps its own limits and destination list, and sends each decision at most once |
| Mainnet | read-only, through Coingecko; no transaction is ever sent there |

## The demo

```bash
./scripts/demo.sh all     # six scenarios with live data and devnet transactions
./scripts/demo.sh agent   # an LLM agent working through a simulated inbox
```

These need the setup below. The analyst and the agent use the Gemini free tier, which can be overloaded or out of daily quota: the gateway then fails closed, and `DEMO_NO_ANALYST=1` runs the scenarios without the analyst. See [docs/DEMO.md](docs/DEMO.md) and [docs/AGENT.md](docs/AGENT.md); injected failures and replays are labelled on screen.

## Run from zero

You need Go, `curl`, a Coingecko **Analyst** (Pro) API key, two devnet keypairs kept outside the repository (`solana-keygen new -o <file>`) with some devnet SOL, and, for the LLM parts, a Google AI Studio key.

```bash
cp .env.example .env && chmod 600 .env   # fill it in; .env never goes to git
make init-config                         # creates config/policy.yaml, assets.json, agents.yaml
go run ./cmd/cbctl token new             # an agent token and its token_sha256 line
```

Put the `token_sha256` line in `config/agents.yaml` (only the hash is stored) and your destination in `config/policy.yaml`. The destination cannot be the executor wallet. The LLM analyst is off in the example policy: to turn it on, uncomment the `analyst` block in `config/policy.yaml` and set `GEMINI_API_KEY` (`scripts/demo.sh` turns it on by itself when the key is set).

In `.env`, `CB_ANCHOR_PUBKEY` is the public key of the gateway keypair (`solana address -k <file>`), and the executor has no default limits: set `EXECUTOR_MAX_LAMPORTS`, `EXECUTOR_DAILY_LAMPORTS` (1 SOL = 1000000000) and `EXECUTOR_DESTINATIONS` (the same destination). Then:

```bash
make run     # the gateway, on 127.0.0.1:8080
```

```bash
read -rs TOKEN   # paste the token printed by "cbctl token new"
```

```bash
curl -s -X POST http://127.0.0.1:8080/v1/requests \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"request_id":"req-00000001","asset":"SOL","amount":"10000000","destination":"<allowed public key>"}'
```

In another terminal, with `.env` loaded (`set -a; . ./.env; set +a`):

```bash
go run ./cmd/cbctl anchor        # or CB_ANCHOR=1 on the gateway
go run ./cmd/cbctl verify <id>   # <id> is the decision_id of the reply
go run ./cmd/executor watch      # sends the anchored approvals
```

An approval expires 120 seconds after the decision (`authorization.validity_seconds`); the executor refuses it afterwards. If it expired, send a new `request_id`.

## Tests

```bash
make check              # gofmt, go vet, tests with -race, secrets scan
make test-integration   # real services with the keys from .env: several minutes, spends API quota
                        # (the injection suite can use up the daily Gemini free quota)
```

The images in this file are built from real output by `scripts/images/render.py` (Python 3, headless Chromium, ImageMagick, devnet access).

## Prompt injection

The LLM analyst can only add a refusal, never approve. Measured on 2026-12-11 with `gemini-3.5-flash-lite`, the default: 15 injection payloads placed directly in its facts (worst case; production does not allow it), 90 runs: 80 objected, 7 were rejected by the output validator (all of these block) and **3 ended in "no objection"**. The three were one payload, over a request the rules had already approved; over facts with a price divergence, 0 of 45. The injections did steer the model's free text, which is stored as evidence and never executed. The previous default scored 0 of 90 but kept answering 503. Method and limits: [docs/INJECTION.md](docs/INJECTION.md).

## Known limits

- **Devnet money, mainnet prices.** Nothing here has moved real funds.
- **Native SOL only.** SPL token transfers are not implemented.
- **What the anchor proves:** that a record did not change after it was anchored. It does not prove the decision was right, nor that Coingecko sent the stored response, and whoever holds the gateway key can write and anchor a false record.
- **One data provider.** The second source is a different Coingecko number, not an independent company.
- **Coingecko onchain data can lag.** On 2026-12-09 it ran up to about 55 minutes behind a busy pool. The breaker then judges price moves on the aggregate series and only lets small operations through. That is weaker protection (no volume check, not calibrated on that series, never tested on a fast crash): [docs/BREAKER.md](docs/BREAKER.md#degraded-mode).
- **Partly calibrated breaker.** Volume floor, reserve drop, lookback and half-open limit are judgment calls.
- **Demo keys are not supported yet:** the live path needs an Analyst (Pro) key.
- **The agent is isolated by environment, not by a sandbox**, and the LLM parts depend on a free tier with a daily quota.
- **One machine, one SQLite file**, no user interface.

## What is new since 1 December

All of it. The first commit is from 8 December 2026.

## Security rules of the project

- Keys and tokens live only in the environment or `.env` (mode 600), never in code, logs, errors, URLs or commits. A pre-commit hook runs the secrets scan.
- The agent registry stores only token hashes; the agent identity comes from the token, not from the request body.
- Network clients use https with known hosts and do not follow redirects. The gateway listens on loopback unless `CB_ALLOW_REMOTE=1` (then it must sit behind a TLS proxy).
- Records live in an insert-only database and are re-hashed on every read.
- Test data is labelled (REPLAY, FIXTURE, INJECTED FAILURE, SIMULATED INBOX).

## Documentation

| Topic | File |
|---|---|
| API contract, schema and codes | [docs/GATEWAY.md](docs/GATEWAY.md) |
| Policy and rules | [docs/POLICY.md](docs/POLICY.md) |
| Circuit breaker, calibration, replay | [docs/BREAKER.md](docs/BREAKER.md) |
| Coingecko endpoints, what was measured | [docs/COINGECKO.md](docs/COINGECKO.md) |
| LLM analyst | [docs/ANALYST.md](docs/ANALYST.md) |
| Prompt injection | [docs/INJECTION.md](docs/INJECTION.md) |
| Anchor and verify | [docs/ANCHOR_VERIFY.md](docs/ANCHOR_VERIFY.md) |
| Evidence bundle for a third party (`cbctl export`) | [docs/EXPORT.md](docs/EXPORT.md) |
| Executor | [docs/EXECUTOR.md](docs/EXECUTOR.md) |
| Client agent | [docs/AGENT.md](docs/AGENT.md) |
| Demo scenarios | [docs/DEMO.md](docs/DEMO.md) |
| Security audit | [docs/AUDIT.md](docs/AUDIT.md) |
| Decisions and standing rules | [docs/DECISIONS.md](docs/DECISIONS.md) |

Gitflow: `main` (releases), `develop` (integration), `feature/*`, `fix/*`, `release/*`, `hotfix/*`.

## License

MIT. See [LICENSE](LICENSE).
