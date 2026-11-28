# GB09 model exploration preparation

The six scenario prompts and synthetic project are in `fixtures.py`. Run each once per platform in its own fresh chat and project. The compaction case uses a second prompt in its original chat after the compaction checkpoint and exclusion of the original tool rows have been verified. Verify the draw from actual request evidence before classifying a refusal.

The D146 route is Fireworks Standard serverless, provider `fireworks-1`, model `accounts/fireworks/models/glm-5p3-flash`. The rate inputs came from the [Fireworks price table](https://fireworks.ai/pricing) on 2026-11-28. At release, confirm the selected mode and rates again. Read credentials only within the isolated provider setup process.

`SpendLedger` reserves from one twelve-chat matrix and one US$10.00 cap. Register a chat before its first prompt. Pair every completion transfer with a reservation from verified input and output bounds. The full no-cache amount is held until a typed provider usage receipt reconciles it. A process interruption or missing usage keeps the reservation outstanding. The ledger stores provider accounting metadata without prompts or credentials. If running the hosts in succession, transfer the same closed ledger before admitting the second host's first chat.

This preparation has no live network entry point. The live integration must hold a reservation before the actual provider send, including retry and utility calls. Prior to release, verify transport admission, the post-fix product pin and exact artifacts, ordinary prompts, typed cost and friction receipts, and teardown.

## Admitting transport

The loopback server forwards the exact model on the Fireworks Chat Completions route. It admits a call before opening the upstream request and applies the same rule to every caller using the route. Discovery GETs are separate read-only requests. Coordinator, lite and every worker pool must read back to the same admitted provider before a chat runs.

The input ceiling comes from the outgoing serialized UTF-8 request with room for provider framing, bounded by the model context. The transport sends that ceiling as `prompt_truncate_len` and sets `max_tokens` to the reserved output bound. The provider's completion request contract disallows supplying both output aliases. An explicitly incompatible tokenization mode is refused before sending. A receipt that reaches the input ceiling requires review because provider-side truncation could have changed what the model saw. The transport records it and closes subsequent admission. [Fireworks request schema](https://docs.fireworks.ai/api-reference/post-chatcompletions).

Actual usage is read from the completion or final SSE usage frame. Missing usage retains the reservation. The provider bearer goes to the loopback engine transport and the fixed Fireworks HTTPS origin via headers only. Optional evidence captures contain model requests and typed usage, without HTTP authorization headers.
