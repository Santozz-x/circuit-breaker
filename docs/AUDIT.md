# Security audit (2026-12-08)

Requested at the end of the anchor and verify block. Scope: the whole repository (`cmd/`, `internal/`, `scripts/`, `config/`, `docs/`), code and tooling. Method: reading the critical code, measuring (not assuming) file permissions and history, scanning for risk patterns, `go mod verify`, mutation testing and the full suite with `-race`.

## Fixed in this block

| # | Severity | Finding | Fix |
|---|---|---|---|
| A1 | medium | With the database folder already existing and open (0755), SQLite created `-wal` and `-shm` with 0644 (measured): the latest decisions and raw responses were readable by any user | `store.Open` creates the file with 0600 before opening and fixes the auxiliary files; test with a 0755 folder |
| A2 | medium | `big.Rat.SetString` accepted fractions (`1/3`), base prefixes (`0x10`) and huge exponents in the price | closed grammar (JSON decimal, exponent of up to 2 digits); tested against the real onchain price (43 decimal places) |
| A3 | medium (availability) | No per-agent limit: a faulty agent exhausts the shared Coingecko quota and holds the decision lock | per-agent token bucket, applied after authentication; default 60/min, `CB_RATE_PER_MINUTE`; 429 + `Retry-After` |
| A4 | low | A database path containing `? # %` became a parameter of the `file:` URI | rejected |
| A5 | low | The asset file was read without a limit | 1 MiB limit |
| A6 | low | `verify` could panic if the network returned an empty transaction | becomes `FAIL`; test |
| A7 | low (tooling) | The secrets scanner had no rule for URLs with user/password or with `api-key=`/`token=` (exactly the format of paid RPC endpoints) | two new rules; self-test (`make secrets-check`); the `secrets-scan:allow` marker only counts in `*_test.go` and in the self-test |

## Checked and clean

- Secrets: the Coingecko key, the secret part of the RPC URL and the bytes of both wallets have 0 occurrences in the tree and in the whole git history. `.env` and keypairs are 0600; `.env`, `config/{policy,agents}.yaml`, `config/assets.json` and `data/` are outside git.
- No `InsecureSkipVerify`, `exec.Command`, `math/rand`, `unsafe` or `http.DefaultClient`. Every read has a limit. `Getenv` is used only in `main` and `app`. The only configuration log uses a type that prints `[redacted]`.
- Redirects are refused in both network clients (Go would forward the headers); Coingecko hosts are on an allowlist.
- Authentication happens before the body is read, comparison is constant-time against all agents, and the agent id comes only from the token.
- `go mod verify`: all modules match; no `replace`.

## Accepted / open

| # | Item | Why it stays |
|---|---|---|
| O1 | The daily spend sums the stored values with 6 decimal places, rounded half up; the limit is compared against the exact value. Maximum error of 0.0000005 USD per decision | irrelevant against the limit; verify recomputes the same way |
| O2 | Each request rereads the decisions of the last 24 h inside the global lock (cost proportional to volume) | bounded by A3; switch to a cached sum if volume grows |
| O3 | In-memory lock: single process only. `cbctl anchor` running next to the gateway can send 2 memos for the same record (1 extra fee, 5000 lamports); the second write is a duplicate and returns the first | harmless |
| O4 | No TLS of its own | loopback by default; remote only with `CB_ALLOW_REMOTE=1` behind a proxy |
| O5 | SQLite triggers can be removed by whoever holds the file; the real protection is the anchor | see `docs/ANCHOR_VERIFY.md` |
| O6 | Offline verify does not catch a forged anchor together with a forged record (it needs the gateway key) | documented; online catches it |
| O7 | The public memo includes the agent id and `request_id` | no values, destinations or prices |
| O8 | `solana-go` brings 114 indirect modules into the binary. `govulncheck` v1.10.0 ran on 2026-12-10 (database of 2026-12-04, Go 1.26.11, `-tags integration -test`) and found one reachable issue, GO-2026-6865, a decompression panic in `klauspost/compress` v1.18.7; fixed by v1.20.2, after which it reports no vulnerability in the code. It still lists GO-2026-5932 for `golang.org/x/crypto`, in the `openpgp` package, which is not imported | done; rerun after any dependency change |
| O9 | The executor did not exist at the time: the rule "only signs a valid, already anchored APPROVE" belongs to T5 | done (2026-12-09, `docs/EXECUTOR.md`) |
| O10 | The Coingecko Demo key has never been measured (T1.3) | pending |
