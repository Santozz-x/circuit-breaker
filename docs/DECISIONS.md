# Technical decisions (measured on 2026-12-07)

A dated log: each section says what was true on that day. Only choices that have already been tested are kept here.

## Stack

| Item | Choice | How it was measured |
|---|---|---|
| Language | Go 1.26.10 | `go version` on the development machine |
| Solana library | `github.com/solana-foundation/solana-go/v2` v2.4.0 (released 2026-12-03) | Spike: built, signed and serialized a transfer (215 bytes) and a memo (180 bytes); public devnet accepted and simulated both. The real send was still missing, because it needs SOL in the wallet |
| Memo package | `.../v2/programs/memo` (`NewMemoInstruction`) | Compiled and the simulation accepted the format |
| Database | SQLite with a pure Go driver | confirmed on 2026-12-08, see below |
| Solana CLI | 4.1.2, `spl-token` 5.6.1 installed | Plan B for the executor and used to create the test token |

Caveat: the v1 of the same library describes itself as alpha and unaudited (read through search; the v2 README was not read). That is why it only runs with devnet keys.

## Devnet wallets (public keys)

| Role | Address |
|---|---|
| Gateway (signs the Memo anchor) | `ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw` |
| Executor (signs the transfer) | `EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM` |

The keypairs live outside the repo, in `~/.config/circuit-breaker/keys/` (directory 700, files 600). **Never** commit them.

## Pitfalls measured on the development machine

- **The Solana CLI points to MAINNET by default** (`~/.config/solana/cli/config.yml`, with the default `id.json`). Every project command passes `--url` and `--keypair` explicitly. Never run `solana` without them.
- **Devnet faucet:** airdrop over RPC and through the CLI is **closed** (error 410, "request test SOL at faucet.solana.com"). The web faucet (limit of 2 requests every 8 h, more with a GitHub login) says AI agents must not use it. Devnet SOL has to be fetched by a person.
- **Local validator (`solana-test-validator`):** there is no flag to limit RPC to loopback. Even with `--bind-address 127.0.0.1`, RPC (8899), WebSocket (8900) and faucet (9900) listen on `0.0.0.0`, open on the local network. Do not use it without isolating the network.

## Modules

gateway, Coingecko client and market data, evidence store, policy, breaker, analyst, anchor and verify, executor (separate process), client agent, `cbctl`.

## Day 8 (2026-12-08): implementation decisions

- SQLite in pure Go (`modernc.org/sqlite` v1.64.0, no CGO). Two insert-only tables (`evidence`, `api_calls`) with triggers that refuse UPDATE and DELETE. The triggers protect against mistakes in our own code; whoever holds the file can delete the whole database, and that is what the Solana anchor (T2.4) is for.
- `evidence.Parse` is strict: it only accepts the exact canonical form, so any altered byte fails in the parse or in the hash (a test walks every byte of the reference record).
- Database reads re-verify: `GetEvidence` recomputes the record hash and `GetCall` recomputes the SHA-256 of the raw body.
- Coingecko client: retries only on 429, 5xx and network errors; honors `Retry-After`; every attempt counts toward the call counter (that is how the key quota counts); failed responses are stored too.
- `make test-integration` makes 1 real call to `/ping`, reading the key from `.env` without printing it.

## Standing rules (team, 2026-12-08)

### Security of secrets, URLs and keys (applies to all new code)
- API keys, keypairs and tokens only come in through the environment (`.env`, mode 600) and never in code, tests, docs, logs, errors, commits or URLs.
- Keys go in a header, never in a query string. A URL with an embedded key (e.g. a provider RPC) is never logged nor stored in the evidence.
- Every network client validates the destination before sending a secret: https only, known host (loopback only in tests), no user/password/query in the base URL, and no redirect following (Go forwards custom headers on redirect).
- Errors and logs go through key redaction; every new client gets a test that searches for the key in logs, errors and records.
- A new dependency or third-party download: only if it is in the plan or approved by the team.
- `make check` (which includes `secrets-scan --all`) must pass before any commit; the pre-commit hook blocks the rest.

### Versioning: gitflow
- `main`: only what is ready for delivery, always tagged. `develop`: integration.
- Work happens on `feature/<task>` (e.g. `feature/t1-3-endpoints`) branched from `develop` and merged back; urgent fixes on `hotfix/<name>` branched from `main`; release closing on `release/<version>`.
- Small commits, one subject per commit.
- **Everything in the repository is written in English** (team rule, 2026-12-09, the hackathon is global): code, comments, docs, messages, commit messages and PR descriptions. Commits made before 2026-12-08 are in Portuguese and stay as they are (published history is not rewritten).
- Public repository on GitHub only with the team's approval (public since 2026-12-10).

## T0.2 and T0.3 done (2026-12-08): real send on devnet

Initial balance: 5 SOL in each wallet (received through the faucet). Measured with `solana balance --url https://api.devnet.solana.com`.

With `solana-foundation/solana-go/v2` v2.4.0 (spike outside the repo, same code the executor will use):

| Step | Result |
|---|---|
| Transfer of 0.01 SOL, executor -> gateway | confirmed and finalized at slot 530846697 in ~2 s. Signature `5jzbBZ45d5keD5c9eTYMfVZhCqBtw7w2J4pEkqmDAziuEVuowhnvfTcFLgV9Lx3qjsQNrs6HYoeRRU1o3nDux6tp` |
| Memo `scb1:spike-t0.3` signed by the gateway | finalized at slot 530846702. Signature `4z4JkjWfz7b42pDbkfYvW1aCRr4LKXJUtvsVfRV1Vy7w6fgFwGhgA5FZM8uXCc2XSwCGRpuWUhTbDtE3mJSCbsmf` |
| Fee per transaction | 5,000 lamports (0.000005 SOL), each with one signature |
| Final balances | executor 4,989,995,000, gateway 5,009,995,000 lamports: matches value + fees |

Checked independently with `solana confirm -v <signature> --url https://api.devnet.solana.com`: both with `Status: Ok`; the Memo program log shows `Memo (len 15): "scb1:spike-t0.3"` and the signer. Links: `https://explorer.solana.com/tx/<signature>?cluster=devnet`.

Consequences for the implementation:
- The simulate -> send -> poll status until `confirmed` flow worked; the executor must wait for `confirmed` with a deadline (45 s in the spike) and treat absence as failure, never as success.
- A Memo transaction costs only the fee: anchoring every decision is affordable within the balance (5 SOL = ~1 million anchors).
- A 15-byte memo passed; the final format `scb1:<hash>:<id>` must fit in 566 bytes (checked in T2.4).
- Still missing: creating the test SPL token and the associated accounts (T5.1) and the real executor (T5.2 to T5.4).

## T2.4 to T2.6 done and audit (2026-12-08): anchor, verify and a repo sweep

- Memo anchor `scb1:<hash>:<id>` and `cbctl anchor` / `cbctl verify <id> [--offline]`; the gateway anchors on its own with `CB_ANCHOR=1`. Details and the limit of offline mode: `docs/ANCHOR_VERIFY.md`.
- Measured end to end with the real Coingecko and devnet: two decisions (one APPROVE, one BLOCK) and the policy were anchored and came back `VERIFIED` from the network; the same decision with the value tampered in the database came back `FAILED` (`record_hash`); the Memo was checked from outside with `solana confirm -v` (`Finalized`).
- Audit: `docs/AUDIT.md` (7 findings fixed, 10 items accepted or open). `govulncheck` ran later, on 2026-12-10 (`docs/AUDIT.md`, item O8).
- New rule: the gateway public key (`CB_ANCHOR_PUBKEY`, not a secret) is the root of trust of verify; `verify` refuses to run without it.
- New rule: the `secrets-scan:allow` marker only counts in `*_test.go` and in the scanner self-test.

## T6.1 deterministic price auditor (2026-12-09)

- Second source = onchain price of the same mint; divergence in basis points, exact; tolerance in the policy (`audit.max_divergence_bps`, optional); fail closed (`AUDIT_UNAVAILABLE`). Details: `docs/POLICY.md`.
- Tolerance in the example: 150 bps, taken from measurements (15 samples on 2026-12-09, 20 to 28 bps; 86 to 105 bps on 2026-12-08). Small time window: revisit.
- `cbctl verify` gained five checks (`audit_policy`, `audit_consistent`, `audit_raw`, `audit_matches_raw`, `audit_recomputed`). The tolerance that counts is the one in the registered policy, not the one the decision record states.
- Finding: the YAML parser silently truncated a non-integer number in an integer field (`max_age_seconds: 60.5` became 60). Fixed for the whole policy.
- It does not depend on decision D6 (LLM): T6.2 to T6.5 are still waiting for provider, model and key.
- Mutation testing of the new code: 32 mutants; 7 survived the first round and 4 produced new tests (error with a valid second price, wrong reason on DIVERGENT, divergence exactly at the tolerance, the right policy among several registered ones), all killed afterwards. 3 equivalents remain (redundant guards that fail the same way) and 2 mutants do not compile and were left untested.
- Measured end to end with the real Coingecko: a tolerance of 500 bps approves and a tolerance of 1 bp blocks with `PRICE_DIVERGENCE` (47.50 bps measured); in both cases the 5 `audit_*` checks were OK.

## T4.7 degraded mode of the circuit breaker (2026-12-09)

- Decided by Jeiel after the measurement: late or failed pool candles no longer stop everything; price moves are judged on the aggregate series, with a lower ceiling (5 USD). Details: `docs/BREAKER.md`.
- Only tightens in the state machine: a degraded reading opens the breaker and never closes it.
- Opt-in in the policy, so records of policies without it keep the same hash and still verify.
- Mutation testing of the new safeguards: 12 mutants; 3 survived the first round and produced new tests, all killed afterwards.
- Measured end to end with real data and an injected candle failure: 0.62 USD approved, 6.25 USD refused (`BREAKER_DEGRADED_LIMIT`), `breaker_*` checks OK.
