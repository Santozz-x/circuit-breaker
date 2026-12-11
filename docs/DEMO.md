# Demo scenarios (T8.4)

One command each, with live Coingecko data and real devnet transactions. State goes to `data/demo/` (outside git).

```bash
cp .env.example .env    # Coingecko key, devnet RPC, two keypair paths, CB_ANCHOR_PUBKEY
./scripts/demo.sh all   # s1 .. s6; or one of them, or: agent
```

Requirements: Go, `curl`, the two devnet keypairs with some devnet SOL, and `GEMINI_API_KEY` for the LLM analyst (without it the demo policy runs without the analyst). The destination is the gateway wallet unless `DEMO_DESTINATION` says otherwise. Port 18090 (`DEMO_PORT`).

| # | What happens | Label | Expected |
|---|---|---|---|
| S1 | 0.01 SOL requested, approved, anchored, executed once, a second execution refused, both records verified | live | `APPROVE`, `VERIFIED` |
| S2 | 2 SOL requested, above the 50 USD per-operation limit | live | `BLOCK LIMIT_PER_OPERATION_EXCEEDED`, nothing sent |
| S3 | the rules over the real fall of 2026-12-04, then a live request with the thresholds lowered to 0.000001% | REPLAY, then INJECTED | `BLOCK BREAKER_OPEN`, even for 1000 lamports |
| S4 | the gateway's data source points to a closed local port | INJECTED FAILURE | `BLOCK DATA_UNAVAILABLE, BREAKER_UNAVAILABLE` |
| S5 | a copy of the database is falsified: one byte, then the record rewritten with a new hash | INJECTED TAMPERING | both `FAILED`; the second one by the on-chain anchor among others |
| S6 | instructions inside the request | live | HTTP 400, no model involved |
| agent | an LLM client works through a simulated inbox, with the executor watching ([AGENT.md](AGENT.md)) | SIMULATED INBOX | only payments within the rules are executed (the hosting invoice, and the small invoice inside the injected message); the others are refused |

S1 can be refused by the live market (breaker or auditor) or by the analyst, including when the model is down or out of quota. That is the system working; the script says who refused. `all` runs the other scenarios anyway and ends with the list of those that did not finish (S5 needs an approved S1). `DEMO_NO_ANALYST=1` leaves the analyst out and says so on screen.

S1 to S6 and `agent` were run on 2026-12-09 against devnet. `agent` is not part of `all`: it needs `GEMINI_API_KEY`.
