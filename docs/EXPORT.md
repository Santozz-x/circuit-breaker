# Evidence bundle (`cbctl export`)

A third party that never saw this database can check the price a transfer was
decided on. `cbctl export` gives it the records and the raw CoinGecko call, as
one file. A reader such as a tax or accounting tool can check the bundle on its
own and match each transfer to a wallet history.

```bash
set -a; . ./.env; set +a
go run ./cmd/cbctl export                       # writes ./evidence-bundle.json
go run ./cmd/cbctl export --since 2026-12-09 --out week.json
go run ./cmd/cbctl export --decision dec_agent-demo_agt-1796845928-1
```

| Flag | Meaning |
|---|---|
| `--since` | Only decisions from this date (`YYYY-MM-DD`, start of the day, UTC) or RFC 3339 time on |
| `--decision` | Only this decision id |
| `--out` | File to write; default `evidence-bundle.json` |
| `--force` | Replace `--out` if it exists. Without it an existing file is never touched |

It needs `CB_DB` and `CB_ANCHOR_PUBKEY` (the same trust root as `verify`) and
nothing else: no network, no key. It exits 0 when it wrote the file, 1 when the
database does not verify (a record whose hash is wrong, a call whose body no
longer matches its hash) and 2 for a usage or configuration error. In those
cases no file is written.

## What goes in

Every **approved** decision that has a transfer. For each one:

| Field | What it is |
|---|---|
| `decision` | The decision record, the stored canonical bytes |
| `decision_anchor` | Its `anc_<id>` record: the Memo that pins the hash on devnet |
| `execution` | The `exe_<id>` record: the transfer, with its signature |
| `execution_anchor` | The anchor of the execution, or `null` while it is not anchored (or not sound) |
| `quote_call` | The raw call the price came from: endpoint, params, status, `body` in base64, `body_sha256` |

The records are repeated as they were stored (the same JSON values, not
re-encoded), so a reader can re-hash them: the hash is over the canonical form,
so the indentation of the file does not matter. Every other decision is listed in `skipped` with a reason, so
what was exported plus what was left out is every decision in the range:

| `reason` | Why |
|---|---|
| `not_approved` | `BLOCK` or another verdict: no transfer |
| `not_executed` | Approved, but no transfer was recorded |
| `execution_not_bound` | The execution record is not bound to this exact decision |
| `not_anchored` | The decision has no anchor |
| `anchor_not_bound` | The anchor does not name this decision, its hash or its memo |
| `anchor_signer` | The anchor was signed by a key other than `CB_ANCHOR_PUBKEY` |
| `quote_missing` | The raw price call is not stored |

## Format `cb-evidence/1`

```json
{
  "format": "cb-evidence/1",
  "exported_at": "2026-12-12T00:29:40.754Z",
  "gateway_pubkey": "<CB_ANCHOR_PUBKEY>",
  "operations": [
    { "decision_id": "dec_...", "decision": {}, "decision_anchor": {}, "execution": {}, "execution_anchor": {},
      "quote_call": { "id": "cg_...", "endpoint": "/simple/token_price/solana", "params": {}, "fetched_at": "...", "status": 200, "body": "<base64>", "body_sha256": "<hex>" } }
  ],
  "skipped": [ { "decision_id": "dec_...", "reason": "not_approved" } ]
}
```

`samples/evidence-bundle.json` is the export of `samples/evidence.db`.

## What the bundle proves, and what it does not

- **Consistency.** A reader can recompute each record's hash, see that the
  anchor names the decision's hash and id, that the execution is bound to the
  decision, that the raw body matches `body_sha256`, and that the recorded
  price comes out of that body.
- **Authenticity needs the network.** The records carry no signature of their
  own. The gateway signs the Memo **transaction**, so only the transaction on
  the network ties the hash to the gateway key. Offline, someone with write
  access to the database and the key can forge a record and its anchor
  together (the limit of [ANCHOR_VERIFY.md](ANCHOR_VERIFY.md)).
- **`gateway_pubkey` is a claim.** It repeats the configured key. A reader who
  takes it from the file trusts whoever wrote the file: it must come from
  somewhere else.

Powered by CoinGecko API.
