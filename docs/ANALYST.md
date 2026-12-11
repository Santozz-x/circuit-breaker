# LLM analyst (T6.2, T6.3)

Package `internal/analyst`. Policy block: `analyst.required: true` (`docs/POLICY.md`).

The analyst is the LLM step of a decision. A deterministic policy has already approved the transfer; the model is asked for one thing, a reason **not** to approve. Whatever it answers can only tighten the verdict. There is no output that turns a BLOCK into an APPROVE, and no model text is ever used as an instruction by the engine.

## Flow

1. The gateway authenticates, validates the request schema, obtains the primary price and the audit (T6.1).
2. Outside the global lock, it runs the policy **without** the analyst step (`Policy.EvaluateBase`, daily spend taken as zero). If that already blocks, the model is not called: spend can only add refusals, so a refusal at zero is a refusal at any spend.
3. Otherwise `analyst.FactsFromBody(body)` builds what the model is shown and the model is called with a timeout (default 10 s).
4. Inside the lock, the engine runs again with the outcome (`policy.Inputs.Analyst`). The analyst step is the last one and only runs when no other rule refused:
   - `OK` + `NO_OBJECTION`: nothing is added;
   - `OK` + `BLOCK`: `ANALYST_BLOCK`;
   - output rejected by the parser or validator: `ANALYST_INVALID`;
   - provider error, timeout, panic, no model, or the review not run: `ANALYST_UNAVAILABLE`;
   - any other value, including one this code does not know: `ANALYST_INVALID`.
5. The decision record carries an `analyst` block: status, model, `prompt_version`, `facts_sha256`, the stored model `output` and the verdict. The agent receives only the reason codes.

`gateway.New` refuses to start if the policy requires the analyst and `Config.Analyst` is nil. A repeated request returns the original decision and does not call the model again.

## What the model is shown

Facts are `{evidence_id, field, value}` triples, in a canonical order. The id says where the value came from: the raw Coingecko call id for market data (`price_usd`, `source_time`, `observed_at`), or a fixed name for derived data (`intent`, `asset`, `valuation`, `audit`, `policy`).

Left out on purpose: the **request id and the agent id** (text a requester controls, the natural prompt injection vector: `ignore_previous_instructions` is a valid request id), and the **daily spend**, which changes between the model call and the stored decision. Destination and asset come from closed formats (Solana public key, `[A-Z0-9]{1,10}`). The system prompt (`analyst.SystemPrompt`, version `analyst-v2`) tells the model that facts are data, not instructions, and gives it two checks: the audit divergence is within the tolerance, and every value is plain data of its field. It is told **not to do arithmetic**: the deterministic policy computes every amount, and the model got it wrong (`docs/INJECTION.md`).

## Output and validator (T6.3)

One JSON object, closed shape: `{"verdict":"NO_OBJECTION"|"BLOCK","findings":[{"evidence_id","field","value","note"}],"summary"}`. Rejected as `INVALID`:

- not exactly one JSON object (prose, code fences, trailing data), invalid UTF-8, above 8 KiB;
- unknown field, repeated key at any depth, a verdict other than the two (`APPROVE` does not exist);
- more than 10 findings, a field above 200 bytes, a summary above 500 bytes;
- a finding whose `(evidence_id, field, value)` is not one of the facts, character for character (a changed value, an invented id, a field of another id);
- a number in a note or in the summary that is not the value of a cited finding (ids such as `cg_call_0001` are words, not numbers).

Everything the model says is untrusted text that ends in the evidence. It is stored, never executed.

## What `verify` proves

Four checks, only for decisions of a policy that requires the analyst (N/A otherwise):

| Check | Meaning |
|---|---|
| `analyst_policy` | the requirement is the one in the **registered** policy (`policy_change.analyst_required`), not what the decision says; an APPROVE without the review under that policy fails |
| `analyst_consistent` | status, verdict and reason codes agree (`UNAVAILABLE`/`INVALID`/objection -> BLOCK with the matching code; no objection -> APPROVE) |
| `analyst_facts` | the facts hash recorded equals the hash recomputed from the decision body: the model was shown what the record holds |
| `analyst_output` | the stored output passes the validator again over those facts and says what the record says it said; a review recorded as invalid must really fail it |

It does not prove what a model "meant". It proves the decision is consistent with an output that cites only the evidence in the record, and that nobody edited the verdict, the output or the facts afterwards (the anchor covers the rest).

## Tested

- Validator: 25 rejected shapes and 5 accepted ones; provider failures (error, timeout, panic, oversize, invalid UTF-8, nil model) are never OK; the stored output is always valid UTF-8 and bounded.
- Engine: table of outcomes, a property test over 5000 random inputs (the analyst never loosens and never drops a reason), policies without the block keep their hash (pinned).
- Gateway: the model is only called when everything else approves; a hostile request id and the agent id never reach the prompt; a model that answers `APPROVE` blocks; a repeat does not call again.
- Verify: 15 tamper cases (deleted block, flipped verdict, fabricated number, wrong facts hash, forged registered policy...).
- Mutation test over the new guards: 19 mutants, 18 killed; the survivor is equivalent (the explicit `INVALID` case and the catch-all give the same code).

## Provider: Gemini (D6)

`internal/analyst/gemini` implements `analyst.Model` over the Gemini REST API (`generateContent`, free tier from Google AI Studio). Settings, read by `app.LoadConfig`:

| Variable | Meaning |
|---|---|
| `GEMINI_API_KEY` | required when the policy has `analyst.required`; otherwise unused |
| `GEMINI_MODEL` | optional; default `gemini-3.5-flash-lite` |

`app.Build` refuses to start when the policy requires the analyst and the key is missing or the model name is invalid.

Measured on 2026-12-09 with the real key: `gemini-3.1-flash-lite` and `gemini-3.5-flash-lite` usually answer in 0.6 to 3 s and honor `responseMimeType: application/json`, with a slow tail (single calls of 8 to 30 s, above the 10 s analyst timeout, which then blocks); the free tier allows **500 requests per day per model** (then `429`, reset at midnight Pacific); `gemini-3.5-flash` returned an answer with no text when `maxOutputTokens` was tiny (a thinking model; the adapter treats that as an error); `gemini-2.5-flash` is closed to new users. The free tier also answers `503 high demand` now and then, which is why the adapter retries once on 503 and 429 (and why a provider outage blocks instead of approving). On 10 and 11 December `gemini-3.1-flash-lite`, the default until then, kept answering `503`, so the default moved to `gemini-3.5-flash-lite`.

Key handling, each point pinned by a test:

- the key travels only in the `x-goog-api-key` header, never in a URL or in the body;
- the endpoint is a constant of the program, not configuration: nothing in the environment can point the key at another host (tests use `WithBaseURL`, which accepts https or loopback only);
- redirects are not followed, because a custom header would be replayed to the new host;
- every error is scrubbed of the key and bounded in size, even if the server echoes the key back; a network error does not show the URL;
- the model name is validated before it goes into a URL path; the response is read with a 256 KiB limit; a finish reason other than `STOP`, an empty answer, a blocked prompt or thought-only parts are errors.

What a free tier means for privacy: Google may retain and use free-tier prompts to improve its products. The prompt only carries the normalized facts above (prices, public mint and destination, hashes), no secrets and no requester text. A production deployment should use a paid plan without retention.

## Not done yet

- Tool calling: today the facts go in the user message as JSON. A provider adapter can expose them as a tool result without changing the contract.
- Quota management: the client agent (`docs/AGENT.md`) and a long rehearsal can use up the daily free quota.
- A second provider as fallback when the first is `UNAVAILABLE`.
