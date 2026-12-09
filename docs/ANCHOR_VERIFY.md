# Solana anchor and verify

A decision only counts as evidence if someone who does not trust us can check it. The anchor pins the decision hash to a Solana block; `verify` redoes every computation.

## Anchor (T2.4)

Every `decision` and every `policy_change` gets a transaction with **one Memo program instruction**, signed by the gateway wallet:

```
scb1:<record sha256, 64 hex>:<record id>
```

- Prefix `scb1` = version 1 of the format. The id follows `^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`.
- Only after the network returns `confirmed` or `finalized` is the `anchor` record (`anc_<id>`) stored, with signature, slot, signer, program and cluster. Without confirmation there is no claim: the anchor record does not exist.
- Idempotent: if `anc_<id>` already exists, nothing is sent. `anchor` records are not anchored.
- What goes on the (public) chain: the hash, the decision id (which contains the agent id and the `request_id`) and the gateway public key. **No** value, destination, price or policy goes there.

Who anchors:

```bash
set -a; . ./.env; set +a
go run ./cmd/cbctl anchor          # anchors what is missing and stops at the first error
CB_ANCHOR=1 make run               # or: the gateway anchors in the background every 10 s
```

`CB_ANCHOR=1` requires `SOLANA_RPC_URL` (https), `GATEWAY_KEYPAIR_PATH` (mode 600, otherwise it refuses) and `CB_ANCHOR_PUBKEY` (the loaded keypair must be that key, otherwise the gateway does not even start). A network outage does not take the gateway down: the decision is already stored and the anchor is redone on the next round.

The RPC URL may carry the provider key: it is never printed, logged or stored, and it disappears from error messages. The client does not follow redirects.

## Verify (T2.5/T2.6)

```bash
go run ./cmd/cbctl verify <id> [--offline]
```

`CB_ANCHOR_PUBKEY` is mandatory: the public key that **must** have signed the anchors is the root of trust and comes from your configuration, never from the record itself.

| Check | What it proves |
|---|---|
| `record_hash` | the stored bytes are canonical and match the SHA-256 |
| `verdict_consistent` | APPROVE with no reasons, with a validity and a value; BLOCK with reasons and no validity |
| `policy_registered` | the decision's policy was registered earlier (hash) |
| `quote_raw` | the raw Coingecko call exists and the body matches the stored SHA-256 |
| `quote_matches_raw` | the recorded price and source timestamp come out of the raw body |
| `value_recomputed` | amount x price redone with exact arithmetic equals the recorded value |
| `audit_policy` | with audit: the recorded tolerance is the one in the registered policy; an APPROVE without audit under a policy that requires it fails (N/A without audit) |
| `audit_consistent` | the audit status is consistent with the verdict and the reasons |
| `audit_raw` | the second-source call exists and the body matches the stored SHA-256 |
| `audit_matches_raw` | the recorded second price comes out of the raw body |
| `audit_recomputed` | divergence and status redone from the two prices and the tolerance |
| `breaker_policy` / `breaker_raw` / `breaker_recomputed` | the circuit breaker of the decision: signals recomputed from the raw responses with the registered thresholds (`docs/BREAKER.md`) |
| `breaker_degraded` | only for a reading in degraded mode: the registered policy has it, an `APPROVE` is within its ceiling, and the pool candles were late |
| `execution_record` / `execution_chain` | the transfer of the decision, if any: bound to the record, same recipient and amount, and on the network exactly that transfer (`docs/EXECUTOR.md`) |
| `analyst_policy` / `analyst_consistent` / `analyst_facts` / `analyst_output` | with the LLM analyst required by the registered policy: the review is present, consistent with the verdict, shown exactly the facts of the record, and its stored output passes the validator again (N/A without the analyst; `docs/ANALYST.md`) |
| `anchor_record` | an intact `anc_<id>` exists |
| `anchor_binds_record` | the anchor's hash, id and memo are this record's |
| `anchor_signer` | the anchor says it was signed by the expected key |
| `chain_tx_succeeded` | the network knows the transaction and it succeeded |
| `chain_signature_valid` | the ed25519 signature checks out over the message and is the cited signature |
| `chain_signer` | the expected key is a signer of the transaction |
| `chain_memo` | a Memo from the right program has exactly the expected text |
| `chain_slot` | the network slot is the recorded one |

States: `OK`, `FAIL`, `MISSING` (could not be checked: absent or network down), `SKIP` (offline mode), `N/A`.

| Verdict | When | Exit code |
|---|---|---|
| `VERIFIED` | everything checked out, including on the network | 0 |
| `VERIFIED_OFFLINE` | everything local checked out; network not consulted | 0 |
| `FAILED` | any `FAIL` | 1 |
| `INCOMPLETE` | no `FAIL`, but something is absent (not anchored, network down) | 2 |

`INCOMPLETE` never becomes approval: a network outage is not "verified".

### The limit of offline mode

Offline does not see the network. Someone with write access to the database **and** the signing key can rewrite the decision, redo the hash and forge a coherent anchor record: offline that passes. Online it fails on `chain_memo`, because the Memo on the chain still carries the old hash and nobody rewrites the chain. Without the gateway key, not even offline passes (`anchor_binds_record` catches the redone record). That is why the offline verdict is called `VERIFIED_OFFLINE` and `cbctl` warns about it.

## How it was tested

- Second-source audit (T6.1): the five `audit_*` checks in the table above.
- LLM analyst (T6.2, T6.3): the four `analyst_*` checks in the table above.
- `internal/verify`: more than 35 tests, mostly tampering (a byte altered without redoing the hash; redoing the hash; price, value, destination, verdict and source timestamp swapped; raw body altered, swapped with a redone hash or deleted; policy never registered; anchor citing a nonexistent transaction, one from another record, from another signer, with a tampered memo or signature, with a network failure, with a different slot, returned empty or replaced by another valid transaction; network down). The fake network (`anchortest`) really signs and verifies ed25519.
- Mutation testing: 39 mutants applied to `verify`, `anchor`, `chain` and `keypair`; 37 killed, 2 equivalent (a redundant expected-key guard, which fails anyway, and the 566-byte memo ceiling, unreachable because the id already limits the text to ~270 bytes).
- Real devnet (`make test-integration`, tag `integration`): anchor finalized and verified through the network; checked from outside with `solana confirm -v --url https://api.devnet.solana.com <signature>`. It refuses to run if the RPC is not devnet.
