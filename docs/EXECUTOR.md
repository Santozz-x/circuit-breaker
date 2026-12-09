# Executor (T5)

`cmd/executor` is the only process that holds the executor key. The gateway, the agents and the LLM never see it (a test checks that the gateway binary does not even link the package). It moves native SOL on **devnet** only.

## When a transfer happens

All of these, checked again at execution time:

1. the record is a `decision` with verdict `APPROVE`, for SOL, inside its validity window (`decided_at` .. `expires_at`);
2. the full verification of the decision is `VERIFIED` (the same checks as `cbctl verify`), including a **Memo on the network, signed by the gateway key**, with the hash of exactly this record. That memo is the signed authorization: nobody can produce one without the gateway key, and changing any field of the record changes the hash;
3. the executor's **own limits** allow it: per-transfer and daily ceilings in lamports and its own destination list, all set in its environment, independent of the policy. There is no default for any of them;
4. the destination is not the executor wallet;
5. the decision was never taken before.

It builds the transaction from the record's fields (it never accepts a ready one), checks that it is exactly one System Program transfer of that amount to that address, simulates it, writes the signature to its journal, and only then sends.

At startup it refuses to run if the RPC is not devnet (genesis hash, not the URL), if its key is the gateway key, or if a limit is missing.

## At most once

The journal (`CB_EXECUTOR_DB`, owner-only, rows cannot be deleted) is keyed by decision id:

| State | Meaning |
|---|---|
| `reserved` | the decision is taken; nothing was sent |
| `signed` | the signature is on disk; the outcome is not known yet |
| `confirmed` | the transfer is on the network and is exactly the intent |
| `failed` | it did not happen; a new transfer needs a new decision |

The row is written before signing and the signature before sending. A send error, a timeout or a crash leaves the row open and **never triggers a resend**. `executor reconcile` settles open rows: signed ones by their signature (confirmed, refused, or, after 3 minutes without the network knowing it, dead), reserved ones (nothing was ever sent) after the same delay.

The daily ceiling counts every row of the UTC day that has not failed, unknown outcomes included.

## Evidence

A finished transfer leaves an `execution` record (`exe_<decision id>`): decision id and hash, status, signature, slot, sender, recipient, amount. The gateway anchors it like a decision. `cbctl verify <decision id>` then also checks it:

| Check | Meaning |
|---|---|
| `execution_record` | only for an `APPROVE`, bound to this record's hash, same recipient and amount; sent by `CB_EXECUTOR_PUBKEY` when set |
| `execution_chain` | on the network the signature is exactly that transfer, with the recorded outcome, inside the approval window (60 s of clock skew); skipped offline |

## Run

```bash
set -a; . ./.env; set +a
go run ./cmd/executor watch                 # executes approvals as they are anchored
go run ./cmd/executor run <decision id>     # one decision; waits for its anchor
go run ./cmd/executor reconcile             # settles unknown outcomes
```

Variables: `SOLANA_RPC_URL`, `EXECUTOR_KEYPAIR_PATH` (0600), `CB_ANCHOR_PUBKEY`, `CB_DB`, `EXECUTOR_MAX_LAMPORTS`, `EXECUTOR_DAILY_LAMPORTS`, `EXECUTOR_DESTINATIONS`; optional `CB_EXECUTOR_DB`. Exit codes: 0 done, 1 refused or failed, 2 outcome unknown (run `reconcile`), 3 configuration.

## Measured on devnet (2026-12-09)

One full run with the real Coingecko, Gemini and devnet: request of 0.01 SOL, `APPROVE` (audit 12.98 bps, analyst `NO_OBJECTION`), anchored, executed, anchored again, `VERIFIED` for both records; the second `run` of the same decision was refused. Transfer: [2vT4cdsg...pRxsFQ](https://explorer.solana.com/tx/2vT4cdsgDjrMVztWJSvxLTvqnVkMDG78niwFPCKtjVEJ7uWnyPtqaKdiAX5p3uAPER881yHN3ABKyzmGv8pRxsFQ?cluster=devnet), slot 531281042. Balances moved by the amount plus fees.

## Limits of this design

- The gateway and executor wallets run on the same machine and user in the demo. The process separation keeps the key out of the gateway's code and memory, not out of reach of someone who controls the host. A real deployment needs separate users or hosts, or a hardware signer.
- Whoever holds the gateway key can authorize anything within the executor's own limits. Those limits are the second line.
- The journal is local. Deleting the file resets the "at most once" memory; the validity window (120 s) bounds what could be replayed.
- No SPL tokens yet (T5.1): native SOL only.

## Tested

End to end with a fake network that really signs: happy path and exactly-once (8 concurrent executions, one transfer), every refusal moves nothing, send error after broadcast, lost transaction, never confirmed, on-chain failure, a different transaction on the network, crash before signing. Mutation test over the guards of the executor, journal, transfer check and verify: 22 mutants, 22 killed.
