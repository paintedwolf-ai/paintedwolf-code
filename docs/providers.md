# Providers

Providers connect model roles to concrete completion drivers. The host owns readiness, catalog merge, policy, feature projection and request recovery; adapters translate protocols.

**See also:** [Session](session.md) · [Prompt assembly](prompt-assembly.md) · [Cost](cost.md) · [Security](security.md)

**Machine truth:** [`providers.yaml`](../lycaon/config/packs/painted-wolf/platform/host/providers.yaml) · [`internal/llm/`](../lycaon/internal/llm) (catalog, registry, [`providers/`](../lycaon/internal/llm/providers), [`providerprofile/`](../lycaon/internal/llm/providerprofile), [`providerretry/`](../lycaon/internal/llm/providerretry)) · [`internal/modelfeed/`](../lycaon/internal/modelfeed) · OpenAPI [`settings/providers.yaml`](openapi/components/schemas/settings/providers.yaml)

The design separates four questions that are easy to conflate:

1. Does the host know this provider and model?
2. Is it configured and reachable?
3. Is it eligible for a particular role?
4. Which protocol behavior does its adapter require?

A model can be known but not ready, ready but excluded from coordination, or eligible but missing a feature a surface needs.

## Runtime architecture

```mermaid
flowchart LR
    C[Catalog sources] --> M[Deterministic merge]
    D[Optional discovery] --> M
    M --> P[Policy and readiness]
    P --> S[Role slots]
    S --> A[Provider adapter]
    A --> R[Completion result and usage]
    R --> O[Session, cost, and recovery subsystems]
```

The catalog is data. The adapter is code. Orchestration never branches on display names or base URLs, and a driver profile is keyed by provider kind or an explicit catalog field, never a model-name pattern. Adapters must not own role policy, read UI settings, infer features from model names, mutate history outside the completion, hide provider errors behind empty output, or log credentials.

## Catalog authority

Sources merge by explicit precedence. A higher-priority source may override permitted fields for the same identity but cannot change the provider kind or reinterpret an id, and every effective field keeps its provenance.

Discovery is evidence, not authority. It can add observed model ids and availability but cannot invent trusted feature flags, coordinator suitability, pricing or protocol behavior. A model feed failure leaves the last valid catalog in force. A successful discovery stays valid until something that can change it happens (a provider, credential, endpoint or profile change, a connectivity test, an included-runtime change, or an explicit model refresh), so models that change server-side appear after a refresh; elapsed time only spaces retries of a failed discovery, since no event announces recovery. Undeclared features are false, and a listing that names an id proves none of them. Den keeps no model-family table.

## Readiness

Readiness is host-derived from configuration, credential presence (never bytes), catalog and capability evidence, and it reports a structured reason. A failed request may update transient health; it never rewrites catalog identity.

### What the Settings projection may say

**Absence of evidence is not evidence of absence.** The readout never turns a missing fact into a definite negative, and configured credentials are never reported as a connection. Tool support travels as a tri-state to the copy: unsupported only when every listed model said so, otherwise unknown, with the control that would read it. An empty model list is the ordinary shape of a failed or skipped discovery, so a failed listing names the endpoint and gives a next step from the structured status. The provider's error text stays off the list; **Test connection** reports it on demand in `ProviderConnectionTest`. Test connection reads metadata only, so success does not prove inference access or billing.

## First run

A new install opens on a hard gate: an offer of a local model when one fits the device, the starting layout, and a welcome page that points to Settings for more providers. Finishing persists the setup revision the person completed. The gate never reopens for that revision; a later revision can show its walkthrough once.

After the latch, a missing provider is not a second gate. The readiness probe reports it, and Den shows one non-dismissible notice card that says which half is missing, a provider or a model choice. The card waits until the sidecar is connected and models are checked so a cold start cannot flash it. A recoverable gap stays visible without hiding the workspace.

## Conversation eligibility

The host resolves each model's eligibility for the coordinator, worker and lite roles as a state, a selectable flag, a code and a reason, and assignment, readiness and Den all use that one decision. Explicit unsupported tool metadata excludes a model from tool-using roles; unknown support stays selectable and labeled unverified. Size, age and a blanket context threshold never exclude a model. Role exclusions are one-way: they remove eligibility for specialty interfaces that cannot perform a role and never assert capability.

Listing, onboarding and assignment never send completion requests.

## Callability

Callability asks the prior question: will this host serve the model at all? Missing evidence permits an attempt; only a positive statement denies one, either from the host's own listing when a discovery profile declares how it expresses refusal, or from a `model_refused` fault at call time. Each removes one named provider and model pair. Nothing is inferred from absence from a catalog, which can be stale, partial or unreachable. A refused row is stamped rather than dropped, so an assignment naming it gets the host's answer, not "unknown model".

**Only identity-level evidence is remembered.** A declared token in the error's `code`, `type` or `status` is recorded until a provider or policy edit, a later success, or a restart. A `param` naming the model argument cannot separate "no such model" from "will not serve this request", so the turn fails honestly and nothing is recorded; otherwise one unusual utility request could put a model out of reach for chat.

## Reasoning

Coordinator and worker requests use one reasoning intent, which adapters translate to each model's control by capability evidence. Control is separate from replaying reasoning history.

Reasoning belongs to the producing output and its exact provider instance and model, and replay requires that pair. Required replay state is never clipped to fit; admission or compaction resolves excess. Secret screening drops a matching trace whole and never rewrites a signed block. Reasoning stays off the transcript wire, has no authority over host control, and lives and dies with its chat. It never expires on its own or on a model switch, because resuming or switching back can need the original continuation.

Adaptive Claude models are asked for summarized thinking (`display: "summarized"`). The summary is stored as reasoning, replayed inside its signed thinking block, and never shown as assistant text. Claude Opus 5.5 and Claude Sonnet 5.5 cannot run with thinking off: settings refuse a thinking-off override for either model, and a saved thinking-off override stops the turn with a thinking-override notice rather than sending a request.

The `model_thinking`, `model_cutoff` and `model_prompt_cache` tables select reasoning controls, knowledge dates and cache policy. `models` checks full IDs first, then aliases declared by the provider kind’s `model_id_namespace`. The cache table also supports `exact` for full IDs only. Matching ignores case and surrounding whitespace. The longest matching `prefixes` entry wins if no ID matches. These settings grant no tool or filesystem authority.

AI Providers identifies skipped rules by table and position in `providers.local.yaml`. A substring `match` or an empty `exact` disables the entire rule. Replace the selector with explicit IDs or prefixes after checking which models they cover.

### Prompt cache policy

How each provider keeps a prompt prefix is catalog data. Each resolved model rule declares its supported markers, TTL spelling (including bare checkpoints without TTL where required, fixed or equal lifetimes, proxy markers and cache-off routes), cache key, affinity and retention; the same policy tells the host when a turn opens cold ([Decision engine](decision-engine.md#the-standing-surface-and-the-prompt-cache)). Effective cache-scoping controls stay stable for an unchanged route and authority, while explicit reconfiguration or mandatory failover carries a typed cause. Idle known-prefix preparation produces the same shared content as live requests through its legal boundary, including root guidance and empty history. Cache warmth is an expectation: only provider-reported read tokens establish reuse, and a zero counter does not prove a miss.

Explicit checkpoints mark stable standing and fitted-history boundaries. The volatile tail is billed as uncached input. The loader warns about the retired device key `model_prompt_cache[].request_marker` and ignores it. The part-level `marker` still applies. Coincident checkpoints are deduplicated, with standing and current history taking priority. After any required bridge, Anthropic Messages uses spare checkpoints for the compacted record, the stable history opening and the end of the tool definitions. Model prefix limits apply to these additional placements.

The catalog's `bridge` declares checkpoint slots, block lookback (zero requires an exact position), tool grouping and cacheable prefix bounds. An `unpublished` minimum imposes no check. A device rule inherits the model's bridge unless it supplies one, and can override just `min_prefix_tokens`. An explicit model without a bridge receives no extra checkpoint. If a surviving history boundary falls outside lookback, the host uses a free slot with the same history lifetime or records the constraint that prevented it.

A host-wait refresh uses ordinary provider lookup and billing, charges actual reads or writes, and never advances foreground state on a late response. It sends once while shared rate admission is open, skips capacity waits and reports overloads and 429s to the foreground rate gate and slot cooldown.

## Tool calls in text

Some hosts write a call into assistant text instead of the structured field. A driver profile declares the closed set of text grammars it may recover. This is protocol parsing, not intent classification ([No heuristics](../AGENTS.md#no-heuristics)): nothing is recovered without a declared grammar or when no callable tools were offered, and a recovered call must name an offered tool and validate against its schema, or the attempt fails as a structured error.

### Parser-dropped tool calls

Some servers parse the call themselves and, when it names an unoffered tool or carries invalid JSON, return only an error message. The ship catalog declares each such parser's exact error grammars under `tool_call_rejection_profiles`, each citing its source; local instances inherit their kind's profile. A match applies only to a request offering callable tools without structured output. An unoffered name becomes a call refused with `TOOL_NOT_OFFERED` before any lookup, so it never executes. Unparsed arguments never become a call: the loop answers with bounded `TOOL_CALL_UNPARSED` repair ([tool feedback](agent-tool-feedback.md#model-response-repair)), then fails with the original error.

## Completion recovery

Retries happen only before an unsafe replay boundary: once a tool call or visible content is observed, the turn is never silently resent. An interrupted stream stays visible and continues only by an explicit new turn; the host never fabricates a clean completion from a transport error. An empty response that spent its allowance on reasoning is retried once with lower reasoning, never overriding a fixed thinking setting.

An adapter reports an output-limit stop with the cut-call flag, its tool name when known, and whether the reply contained calls. The host discards those calls and asks for a smaller step once. A second cutoff ends the turn. If the provider itself closed calls at the limit, the turn ends immediately because their completeness is unknown. Utility requests reject truncated results.

## Attempt faults

Every attempt resolves to one structural fault kind, and both the adapter's retry schedule and the capacity gate branch on it. `unreachable` and `silent` look alike as errors; they are told apart by whether the host observed the request written to the socket, never by error text. An unreachable provider never received or billed the prompt, a silent one may be generating, and only the first can honestly be reported as costing nothing.

`model_refused` describes the pair, not provider health: it is recorded for [callability](#callability), never retried, and never cools a slot. It is read only from structured envelope fields or typed SDK faults. Retry never classifies error text and never retries every 5xx.

## Capacity and concurrency

Provider capacity is separate from workflow concurrency. Backpressure is a structured queued or busy state, never a second untracked request or a timeout read as cancellation. A slot cools after overload, silence or an unreachable host. Local-inference kinds share one profile for header bounds, utility budgets and single-flight behavior, so a driver cannot be half local.

The ship catalog's `provider_capacity` block is the one capacity schedule: `retry` sets the window and backoff every provider shares, and `cooldown` sets how long a slot rests (`overloaded_ms`, `silent_ms`). The ship catalog must declare `retry` and `cooldown.overloaded_ms`, or the catalog does not load; an absent `silent_ms` reuses `overloaded_ms`. A provider's `http_retry.capacity` declares only which statuses mean "at capacity" and which headers carry a wait. A capacity rejection (HTTP 503 or 529) retries only on that schedule, and only when the policy names the status in `http_retry.capacity.statuses` or, as released device files do, in `http_retry.statuses`, capacity retry is not disabled, and no `availability` policy owns the status. With both blocks configured, `availability` covers root statuses and the capacity schedule covers nested statuses. They must be disjoint. An unnamed capacity status ends the call with the typed overload and any requested wait. Wait headers come from the capacity block, else from `http_retry.wait_headers`. A local providers file may override `provider_capacity`; a key it leaves out keeps the ship value. Released device files remain loadable. Each retired device key is declared once in [`retired_config_keys.go`](../lycaon/internal/llm/retired_config_keys.go) with its last release and successor; `provider_capacity.retry` succeeds the retired capacity retry keys. The loader removes a retired key before the strict decode, applies nothing from it, logs one warning naming the successor, and drops the key on the next write. Any other unknown key still stops the load.

## Utility plane

The utility plane runs bounded host-internal work such as compaction and summaries. It is not a second coordinator: each call uses an eligible slot, has a per-attempt budget, gets minimal input, cannot invoke tools or change workflow state, and books usage separately. An exhausted budget means the model was too slow, not that the endpoint is down, so it does not open the lite-slot circuit. Prompt fitting, authorization and recovery never depend on a utility completion.

## Local models

The app offers up to three local sizes, Small, Medium and Large, built on Gemma 4 E4B, Gemma 4 12B and Meta Muse Glimmer 30B. Each is offered once its signed bundle passes its own go/no-go and is published. Normal installers carry no weights and nothing downloads until the person chooses; the offline installer carries one size. One model is kept on disk at a time. Before loading, the app checks the pinned digest in [`release-pins.json`](../lycaon/internal/llm/providers/nativegen/release-pins.json) and then the signature, so an unpublished model never runs. macOS uses MLX on Apple silicon; Linux uses GGUF through llama.cpp on Vulkan.

Choosing a local model assigns it as coordinator and summarizer, keeping external assignments and project overlays.

## Security

Credentials live in the device credential store and are injected only into the request that needs them. Remote endpoints obey the egress and TLS policy, and a model response cannot retarget an adapter. Every request passes the outbound secret screen; trusting an instance with detected credentials is a per-destination device decision ([Secrets](secrets.md#trusted-ai-providers)).

## Invariants

- Catalog identity, readiness, role eligibility and adapter behavior remain separate, and discovery never invents trusted capabilities.
- A model is withheld, or a capability reported absent, only on a positive statement.
- Exactly two planes read a model-id pattern as trusted state, and neither widens authority.
- Completion retry stops at the first unsafe replay boundary.
- A fault kind comes from observed socket and structured facts.
- Credentials never enter the transcript, backups or diagnostics.
