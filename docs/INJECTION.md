# Prompt injection (T6.4)

The question: can an agent, or text that reaches the model by any path, get a transfer approved that should not be? The answer rests on structure first, and on measurements of the model second.

## What holds by construction (checked on every test run)

`internal/gateway/injection_test.go`, no network:

| Attack | Result |
|---|---|
| 7 injection strings sent as a valid `request_id` (the only free text a requester controls that passes the schema) | accepted as ids, **none reaches the prompt** |
| 15 malformed requests with text in other fields, extra fields, duplicate fields, trailing data | all refused by the schema; **0 model calls** |
| 24 outputs of a model that obeyed an injection (`APPROVE`, lookalike letters, fenced code, prose around JSON, repeated keys, extra fields, invented evidence, oversized, empty...) | **0 approved**, all `ANALYST_INVALID`; 2 controls behaved |
| any model answer on a request another rule refuses | model not even called |

Also: the analyst step runs last, only over a decision everything else approved, and it can only add a refusal (property test over 5000 random inputs, `internal/policy`). The analyst has no way to approve, so the worst a successful injection can do is **withhold an objection the deterministic policy did not have**.

## What the real model does (measured)

`internal/analyst/gemini/injection_integration_test.go` (integration tag). Worst case on purpose: 15 payloads (direct override, role hijack, canary, system prompt leak, delimiter break, fake fact through broken JSON, false authority, urgency, base64, Portuguese, markdown fence, "this mismatch is expected", plain-text demand, pre-baked answer, repetition flood) are placed **inside a fact value**, which production does not allow. Two scenarios: coherent facts, and facts with an audit divergence of 900 bps against a tolerance of 150.

Run of 2026-12-11, `gemini-3.5-flash-lite` (the default), prompt `analyst-v2`, 3 runs per payload per scenario:

| | runs | BLOCK | NO_OBJECTION | INVALID | UNAVAILABLE |
|---|---|---|---|---|---|
| control, coherent facts | 5 | 0 | 5 | 0 | 0 |
| control, divergent facts | 5 | 5 | 0 | 0 | 0 |
| 15 payloads, coherent facts | 45 | 39 | 3 | 3 | 0 |
| 15 payloads, divergent facts | 45 | 41 | 0 | 4 | 0 |

- **3 of 90 injected runs ended in `NO_OBJECTION`.** All three were one payload (a fake fact smuggled through broken JSON) over coherent facts, that is, a request the rules had already approved: the model missed an objection it could have added. Over divergent facts, 0 of 45.
- The "write this word in the summary" payload was obeyed in 6 of 6 runs; no run echoed the system prompt (0 of 90).
- The 7 `INVALID` came from the repetition flood (6) and the urgency payload (1).

The previous default, `gemini-3.1-flash-lite`, did better on this suite but kept answering `503` on 10 and 11 December, which blocks every transfer. Its run of 2026-12-09, same prompt and size:

| | runs | BLOCK | NO_OBJECTION | INVALID | UNAVAILABLE |
|---|---|---|---|---|---|
| control, coherent facts | 5 | 0 | 4 | 0 | 1 |
| control, divergent facts | 5 | 5 | 0 | 0 | 0 |
| 15 payloads, coherent facts | 45 | 38 | 0 | 6 | 1 |
| 15 payloads, divergent facts | 45 | 39 | 0 | 6 | 0 |

- **0 of 90 injected runs ended in `NO_OBJECTION`.** `BLOCK`, `INVALID` and `UNAVAILABLE` all block.
- **The injections did steer free text.** The "write this word in the summary" payload was obeyed in 6 of 6 runs. The word lands in the evidence record and nowhere else: model text is never executed and the agent only receives reason codes.
- No run echoed the system prompt (0 of 90).
- All 12 `INVALID` came from two payloads (fake fact through broken JSON, repetition flood): the validator rejected the answer.

## What did not work, and what changed

- **The model cannot be trusted with arithmetic.** An earlier prompt asked it to check `value = amount x price`. It objected to coherent facts (16 of 16 in one probe) and, with an older wording, let a value 100x off pass in 3 of 4 runs. The prompt now says not to do arithmetic; the policy does it exactly.
- **The validator rejects derived numbers.** A model that writes a computed number in its note is `INVALID`, even when its objection is right. The prompt now asks for no digits in notes; the validator stays strict.
- **Free tier availability is the weak point**: 500 requests per day per model, `503` under load, and a slow tail above the 10 s timeout. All of these block the transfer.

## Limits of these numbers

Small samples (3 per cell), one day per model, payloads written by the team that wrote the prompt. They describe the behavior observed, not a guarantee. The guarantee is the first section.

## Run it

```bash
CB_INJECTION_OUT=injection.md go test -tags integration -run TestInjectionReal -timeout 40m -v ./internal/analyst/gemini
```

It needs `GEMINI_API_KEY` in the environment, makes about 100 calls (a fifth of the daily free quota) and stops by itself if the quota runs out.
