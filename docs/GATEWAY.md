# Gateway: requests API and agents (T3.1, T3.2)

Package `internal/gateway`. The gateway authenticates the agent, validates the request, applies the policy and records the decision as evidence. **It never signs or sends anything**: execution belongs to another process (T5), which only acts on an APPROVE decision that is still valid (`Decision.Authorized`).

## Routes

| Route | Response |
|---|---|
| `POST /v1/requests` | decision (200), format error (400), 401, 409, 413, 415, 429, 500 |
| `GET /healthz` | `{"status":"ok"}`, no authentication and no internal information |
| anything else | 404 (wrong method: 405 with `Allow`) |

Every response carries `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`. The server (`Handler.Server`) has header, read, write and idle timeouts, and a header size limit.

## Request (strict schema)

```json
{"request_id":"req-00000001","asset":"SOL","amount":"500000000","destination":"<public key>"}
```

- Exactly these 4 fields, all **strings**. An extra field, a repeated key, a value that is not a string, invalid JSON and data after the object are all 400. There is no free-text field: nothing an agent writes reaches an LLM or a log through this path.
- `request_id`: `[A-Za-z0-9][A-Za-z0-9_-]{7,63}`. `asset`: uppercase symbol. `amount`: positive integer in **minimum units** (lamports), no leading zero, up to 2^53-1. `destination`: a valid Solana public key.
- **The agent is not in the body**: it comes from the token. Sending `agent` in the body is an extra field (400), so an agent cannot speak on behalf of another one.
- The 400 states the field and the code (`unknown_field`, `must_be_string`, `invalid_format`, `out_of_range`, `missing`, `duplicate_field`, `not_json`, `not_object`, `trailing_data`) and never repeats the received value. An invalid request neither queries Coingecko nor records evidence.
- Body up to 4 KB; `Content-Type: application/json` is mandatory.

## Authentication

`Authorization: Bearer <token>`. The registry (`config/agents.yaml`, template in `config/agents.example.yaml`) stores **only the SHA-256 of the token**. A token is 256 random bits (`cbt_` + 64 hex), so a fast hash is enough. The comparison walks all agents in constant time. An unknown agent and a missing, wrong, empty or wrong-scheme token get the same 401 response. The registry is validated at startup (a repeated id, a repeated hash, a malformed hash, an extra field or a token in place of the hash all abort the start).

Generate a pair: `go run ./cmd/cbctl token new`. The token goes to the agent; the `token_sha256` line goes to `config/agents.yaml` (ignored by git). Removing the agent from the file revokes access on the next start.

## Decision and idempotency

- The decision is stored with the deterministic id `dec_<agent>_<request_id>`. **A repeated id returns the original decision** (`"duplicate": true`), without re-evaluating and without querying Coingecko, even if the validity has already expired. A repeated id with a different intent (amount, destination or asset) is **409**: the original response is never returned for a different request.
- The response is built only from the stored record; the new and the repeated response come from the same place. Only the reason **codes** go to the agent; the detail (which may contain external error text) stays in the evidence.
- Every decision, BLOCK included, becomes evidence. If storing fails, the response is 500: **without evidence there is no approval**.
- An asset outside the asset allowlist becomes a recorded BLOCK `NO_COVERAGE`.

## LLM analyst

When the policy carries `analyst.required`, the gateway calls the analyst (`Config.Analyst`) outside the global lock, only over a decision every other rule approved, and passes the outcome to the engine (`policy.Inputs.Analyst`). `gateway.New` **refuses to start** if the policy requires it and `Config.Analyst` is nil. The agent only sees reason codes (`ANALYST_BLOCK`, `ANALYST_INVALID`, `ANALYST_UNAVAILABLE`); the model text stays in the evidence. A repeated request does not call the model again. Details: `docs/ANALYST.md`.

When the policy has a `breaker` block, the gateway also reads the market of the asset (`Config.Breaker`; `New` refuses to start without it), on request and once a minute on its own. The agent sees `BREAKER_OPEN`, `BREAKER_UNAVAILABLE`, `BREAKER_HALF_OPEN_LIMIT` or `BREAKER_DEGRADED_LIMIT`. Details: `docs/BREAKER.md`.

## Second-source audit

When the policy carries `audit`, the gateway queries the onchain price of the same mint after obtaining the primary price and passes both to the engine (`policy.Inputs.Audit`). `gateway.New` **refuses to start** if the policy requires an audit and `Config.Audit` was not configured. A repeated request returns the original decision and does not query again; a policy without audit does not make the second call. Both raw calls are stored, and `verify` checks the second one (see `docs/ANCHOR_VERIFY.md`).

## Daily limit

Sums the value of the APPROVE decisions of the last 24 h (sliding window, inclusive boundary) from **all agents**: the limit belongs to the wallet. Approved-but-not-yet-executed counts as spent (conservative); BLOCK does not count. Failing to read the spend becomes BLOCK `SPEND_UNKNOWN`. "Read spend, decide and store" is a single critical section (`decideMu`), so 40 simultaneous requests of 50 USD with a limit of 200 approve exactly 4. Simultaneous duplicates of the same id are evaluated only once (per-id lock).

## Known limits

- In-memory lock: valid for one process. More than one gateway instance over the same database needs a database lock (evidence id uniqueness already stops the duplicate, but not an overrun of the daily limit).
- Per-agent limit: token bucket, 60 requests/min by default (`CB_RATE_PER_MINUTE`, 1 to 6000), applied after authentication; exceeded = HTTP 429 with `Retry-After`, without calling Coingecko or storing anything. In memory (one process).
- No TLS of its own: the gateway must sit behind a proxy that terminates TLS, or be exposed only on loopback or a private network.
- Coingecko Demo keys are not supported: the client needs an Analyst (Pro) key (see `docs/COINGECKO.md`).
