# Circuit Breaker

A gateway between autonomous agents and a Solana wallet. An agent asks for a transfer; the gateway validates the request, fetches the price from Coingecko, applies a deterministic policy and records the decision as **verifiable evidence** (canonical JSON, SHA-256, the raw Coingecko response stored with its hash). If anything fails the answer is **BLOCK**, never an implicit authorization.

Execution happens on **devnet**; USD valuation uses **mainnet** data (Coingecko does not index devnet). Every record labels both networks.

> Status: Long Tail hackathon (AI Agents track), in development. What exists today: evidence, Coingecko client, assets, policy, gateway API, Memo anchor on devnet, `cbctl verify` and the deterministic second-source price auditor and the LLM analyst gate (validator, tighten-only engine step, `verify` checks, Gemini adapter; see `docs/ANALYST.md`), the executor, a separate process that sends an anchored approval on devnet at most once (`docs/EXECUTOR.md`), and the per-asset circuit breaker (`docs/BREAKER.md`). **Not built yet**: the client agent in a loop.

## Demo

```bash
./scripts/demo.sh all     # six scenarios, one command each; see docs/DEMO.md
./scripts/demo.sh agent   # an LLM client agent against the gateway; see docs/AGENT.md
```

## Run

Requirements: Go 1.26+, a Coingecko API key (the hackathon Analyst key or your own).

```bash
cp .env.example .env        # fill in COINGECKO_API_KEY (.env never goes to git)
chmod 600 .env
make init-config            # creates config/policy.yaml, assets.json and agents.yaml from the templates
go run ./cmd/cbctl token new   # generates an agent token and its token_sha256 line
# paste token_sha256 into config/agents.yaml (only the hash is stored) and adjust config/policy.yaml
make run                    # listens on 127.0.0.1:8080
```

```bash
curl -s -X POST http://127.0.0.1:8080/v1/requests \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"request_id":"req-00000001","asset":"SOL","amount":"500000000","destination":"<a public key allowed by the policy>"}'
```

Anchor and verify (needs devnet SOL in the gateway wallet; see `.env.example`):

```bash
set -a; . ./.env; set +a
go run ./cmd/cbctl anchor               # anchors the pending decisions (or CB_ANCHOR=1 on the gateway)
go run ./cmd/cbctl verify <id>          # checks hash, raw price, value and the on-chain Memo
go run ./cmd/cbctl verify <id> --offline
```

Execute an approval (separate process with its own key and limits; devnet only):

```bash
go run ./cmd/executor watch             # or: executor run <decision id>
```

API contract, schema and codes: `docs/GATEWAY.md`. Executor: `docs/EXECUTOR.md`. Circuit breaker, calibration and replay: `docs/BREAKER.md`. Anchor and verify: `docs/ANCHOR_VERIFY.md`. Audit: `docs/AUDIT.md`. LLM analyst: `docs/ANALYST.md`. Prompt injection, tested and measured: `docs/INJECTION.md`. Policy and rules: `docs/POLICY.md`. How Coingecko is used and what was measured: `docs/COINGECKO.md`.

## Prompt injection

The LLM analyst can only add a refusal, never approve. Measured on 2026-12-09 with `gemini-3.1-flash-lite`: 15 injection payloads placed directly in the facts (worst case; production does not allow it), 90 runs, **0 ended in "no objection"** (77 objected, 12 rejected by the output validator, 1 provider timeout; all of these block). The injections did steer the model's free text, which is stored as evidence and never executed. Method, limits and what did not work: `docs/INJECTION.md`.

## Tests

```bash
make check              # gofmt, go vet, tests with -race and the secrets scan
make test-integration   # real Coingecko calls (uses the key from .env, never printed)
```

## Security (project rules)

- Keys and tokens live only in the environment or `.env` (mode 600), never in code, tests, logs, errors, URLs or commits. The pre-commit hook runs `scripts/secrets-scan.sh`.
- The agent registry stores only the token hash. The agent identity comes from the token, not from the request body.
- Network clients talk only to known hosts over https and never follow redirects. The gateway listens on loopback only, unless `CB_ALLOW_REMOTE=1` (and then it must sit behind a TLS proxy).
- Decisions and raw calls live in an insert-only SQLite database; reads re-verify the hashes.
- Test data is labeled (REPLAY, INJECTED FAILURE); nothing is presented as live unless it is.

## Workflow

Gitflow: `main` (releases, tagged), `develop` (integration), `feature/<task>`, `release/*`, `hotfix/*`. Project decisions and standing rules: `docs/DECISIONS.md`.
