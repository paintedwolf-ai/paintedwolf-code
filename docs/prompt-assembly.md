# Prompt assembly

Prompt assembly turns durable session facts and current host state into the bounded projection sent to one model call. Model context is never the canonical transcript.

**See also:** [Architecture](architecture.md#facts-projections-and-caches) · [Session](session.md#continuous-context-budgets) · [Grounding](grounding.md) · [SQL persistence](sql-persistence.md) · [Security](security.md#untrusted-content-inbound)

**Machine truth:** `lycaon/internal/session/promptassembly` · `lycaon/internal/llm/compaction` · `lycaon/internal/prompts` (template engine) · `lycaon/internal/tokenest` · `lycaon/internal/db/schema.sql` (`compaction_views`) · rendered-prompt byte caps in [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml)

## Facts, projections, and caches

Facts are the authoritative record (messages, evidence, workflow state, authorization events). Projections are consumer-specific views derived from facts. Caches are disposable (token estimates, reacquirable indexes and blobs). [Architecture](architecture.md#facts-projections-and-caches) defines the layers; this page covers the model's projection.

| Consumer | Reads |
|---|---|
| Den transcript | canonical message and event facts |
| Coordinator model | assembled prompt projection |
| Search | source facts and its own rebuildable projection |
| Authorization audit | authorization contexts and events |
| Debug capture | assembly metadata plus the exact projected request, under debug policy |

No consumer treats another consumer's lossy view as canonical state. Model context can therefore shrink without rewriting history, and Den stays honest about what occurred.

## Assembly pipeline

Completion assembly captures one immutable host wiring snapshot per request. `coordinator/assembly` keeps the engine's turn lifecycle and cache separate from `promptSurface`, which resolves catalogs, capabilities, profiles, and stable rendering, and `turnContextAssembler`, which projects guidance, source briefs, worker context, boards, and workflow orientation around history. The composition root projects that snapshot into separate typed dependencies. Turn context uses a narrow catalog/profile/roster port and its own guidance, board, and worker sources; neither domain retains the engine or its full wiring record. Both use explicit turn scratch state, and a dependency update applies to the next completion.

Initial fitting runs over history alone. History assembly (compaction view, surface diet, deterministic fit) returns fitted history; completion assembly then appends the system prompt, current turn frame, and tail injects. The final pass measures that complete request, including the offered tool schemas, through the provider adapter's budget calculator. It reserves the standing frame and output before fitting history into the remaining input allowance. The rendered system instructions and current user request stay pinned through both passes.

```mermaid
flowchart LR
    F[Session facts] --> C[Apply valid compaction view]
    C --> T[Project large tool results]
    T --> B[Deterministic fit over history]
    B --> S[Append system prompt, turn frame, tail injects]
    S --> A[Project instruction/data authority]
    A --> P[Add active tool procedures and refit]
    P --> M[Provider request]
    R[Frame cost reserve<br/>ColdStartOverhead] -.reserves budget in.-> B
```

The initial fit reserves frame cost additively through `ColdStartOverhead` (or a calibrated equivalent after reported usage), because it cannot inspect a frame that is not yet assembled. The final fit includes the actual tool schemas in its budget and may remove more eligible history, but never protected instructions.

The pipeline is pure over its inputs. It may schedule background work, but it does not rewrite canonical messages or persist a lossy fit.

Assembly marks two prompt-cache boundaries and the tier each one closes: the standing prefix (system prompt, the injects that precede history, and the offered tool procedures), which changes only when the host re-decides the standing surface ([Decision engine](decision-engine.md#the-standing-surface-and-the-prompt-cache)), and fitted history, before the tail injects. The standing cache key is derived directly from its typed inputs (prompt source revision, turn profile, roots, effective agents, loaded tools, omitted units, execution mode, and declared verify command), keeping the compiled standing prefix byte-identical and cache-stable across mid-turn gate flips. Per-turn gates and dynamic state (missing checklists, worker roster states, result dispositions, undelivered worker messages, round notices, and evidence requirements) stay out of the standing prefix and assemble into the tail injects after fitted history. Each turn's source-change brief is fixed when the turn opens and sits directly before the prompt that opened it, where it reads true and never changes again; skills are discovered on demand through `skills_read`, so a turn-ranked skill roster never changes the standing prefix. The marks ride the history round trip, so fitting never drops them. The standing mark also closes the provider system preamble: even a source brief before the first user row stays in conversation order. Tool procedures are inserted immediately before that boundary moves to close them. Providers with one system slot project later host messages as conversation content; they never collect all system-role rows into a single instruction. Each provider's policy spells the marks and gives each tier its lifetime ([Providers § Prompt cache policy](providers.md#prompt-cache-policy)).

### Current turn frame

Each coordinator turn receives one revisioned frame: active workflow run, phase, gates, obligations, human state, agent roster, host resources, and prompt surface. Tool policy, spawn policy, prompt rendering, and debug metadata consume that same frame. If a host-mediated effect changes the workflow revision before the provider call, the frame is rebuilt and every consumer receives the new revision.

The roster and machine-resource views are compiled once. Exclusions carry the structured codes dispatch would return, so the prompt cannot advertise an agent or capability the host would reject from a different calculation.

## Instruction and data authority

Authority projection is the final assembly step. System, developer, and direct user parts keep instruction authority. Tool output, retrieved content, project files, summaries, and other untrusted material are marked as data.

A sentence's location in a message object does not make it instruction; the part's authority is explicit. A user's denial guidance travels as a user-authority part, while quoted user text inside tool output remains data.

Every assembly path passes through one authority projector. Debug-only fields and host metadata never reach the model merely because they sit beside message content.

## Prompt text and host facts

Host code supplies typed facts. Pack templates decide how those facts are explained to the model, so prose stays editable without template text becoming enforcement.

| Host fact | Template responsibility |
|---|---|
| current surface and available actions | explain what can be done this turn |
| phase gates and obligations | explain what remains before advance |
| effective worker roster and exclusions | name available delegation choices and reasons |
| instruction/data boundary | teach the model how marked content must be treated |

Templates receive the variable map their caller assembled; the renderer does not filter it. Callers bound collections before rendering, and rendered text states when rows were omitted. A render ceiling fails oversize input instead of truncating an apparently complete list. Rendered byte caps per template live in `prompt-budgets.yaml`.

## Preparation

Compiled templates are cached per exact source revision and ref (`internal/prompts/compiled_cache.go`). Entries hold the parsed graph only, never render data or output; mutable engines compile afresh.

The preparing-context activity covers assembly, provider preparation, and secret screening. The LLM active event starts at dispatch, after screening accepts the request. Payload-free `model request preparation`, `model request phase`, and `model output gate` log records share `call_id` with usage and optional request captures. Phases separate preparation, screening, dispatch, connection, request write, first response byte, first model output, and completion; the first response byte is a transport event, not a token. The completion phase names its outcome: `completed` when the terminal chunk arrived without an error, whatever the consumer did afterwards; `failed` when the stream carried an error; `abandoned` when it closed before its terminal chunk or the consumer stopped reading. Connection counts cover the model request alone; a runner probe an adapter makes beside it, such as Ollama's residency read, runs outside the request's trace.

## Secret-hygiene boundary

Secret detection is the deliberate exception to otherwise lossless message facts. Detected secret spans in tool results are replaced before spill, evidence indexing, message commit, full-text projection, or transcript publication. Redaction precedes length clamping so truncation cannot turn a recognizable secret into an unrecognized partial disclosure. Message insert and update pass through the same screen.

Structured metadata records each replacement's field path, marker offset, kind, and rule, plus the marker width, never the original value length. Clients render from metadata rather than searching for marker strings. A live managed value is written as its reference under its own kind; see [Secrets and redaction](secrets.md#value-metadata-and-reference).

The same metadata decides the one host notice a model request carries: whether it names redactions, references, or both. Marker text never triggers or shapes it. Assembly places the notice with stable history; the provider screen restates it in place when its own pass replaces a kind the earlier projection had not seen.

The raw result may exist only as a request-scoped memory overlay for the explicit outbound decision that caused screening. It is not canonical history and cannot reappear through reload or search.

Secret evidence is revisioned within the session. When new evidence identifies a value, older rows below that generation are rescreened. This sacrifices transcript fidelity for credential safety while leaving the external source of truth untouched.

Authorization detail has its own redaction policy and never relies on prompt assembly.

## Tool-result projection

Tool results commit an honest durable form before assembly sees them. Small results stay inline; large results keep a bounded summary/index plus an addressable spill holding the recoverable bytes. Background chunk compaction stores bounded views in `compaction_views`; history assembly applies them before the active surface diet. Projections preserve the committed result.

Structured residues are bounded by total bytes, including nested bodies, not by list length. They keep outcome and cursor scalars, exact totals, and direct references to retained observations. Chunk metadata records an actual reduction; failed storage or an irreducible residue leaves the original intact rather than marking a growing output compacted. Explicit bounded recovery reads keep their normal read allowance.

Git diff producers keep the full selected file page until secret screening, then fit hunk bytes, spilling the captured page first. An oversized file carries `diff_spill_path` and `diff_lines`; ordinary `read` offset/limit retrieves the original hunks even after the worktree changes, and `next_offset` continues files, not hunks. Later compaction keeps earlier spill references beside its new one so transcript retention and backups cover recovery bytes. Git status with `n:true` returns counts and directory groups without file entries; commit receipts keep outcome and hash while large path lists stay recoverable through the same projection.

Coordinator progress procedures follow the offered checklist, mutation, and dispatch schemas. They specify the checklist tool action and worker-result reconciliation once; mode prompts retain routing and verification policy. Coordinators and workers share invocation-outcome guidance; visual capture and its checklist row remain in the capability-selected visual unit. Browser operating procedures follow the schemas actually offered on each request, alongside runner and HTTP procedures. Deferral therefore postpones detailed browser instructions until the tools are available without dropping them; resumed page controls receive only the instructions for controls actually offered.

The coordinator retains the cached session AGENTS.md index in every standing prefix, pinned against history trimming. The active root's stable `AGENTS.md` (and root overlay when that root has no nested `AGENTS.md`) sits in a role-preserving segment immediately after the standing preamble boundary and before appended history in both idle preparation and live completions, keeping it in the reusable prefix without promoting repository text to system instructions; path-specific nested chains and other roots remain in the tail after history.

Worker project guidance (`AGENTS.md` blocks) is a standalone developer-authority observation, not a copy inside the host-authority worker template. It is assembled on every call, including subsequent worker rounds; identical observations with identical source context appear once.

Surviving tool bodies are sealed across deterministic fitting, so a generic token fitter cannot partly rewrite structured tool content. Fitting drops whole eligible messages or projections by explicit priority.

## Prompt context diet

The diet keeps the model focused without erasing facts. Priority is roughly:

1. current user intent and current workflow frame;
2. active obligations, checkpoint decisions, and worker assignments;
3. evidence and tool results needed for the current action;
4. recent conversational continuity;
5. older detail represented by a valid compaction view;
6. reacquirable or superseded material.

Pins protect rows whose removal would make the turn unsafe or incoherent: the rendered system instructions, the latest visible user request, and a worker child's charter. Request-local tool procedures are also pinned; they are the `procedures` slot of the unit catalog, rebuilt from the offered schemas for each provider call and never persisted as history. Skill instructions enter the conversation through an explicit `skills_read` result. A pin is host-created; model prose cannot pin itself.

Recent-history retention counts conversation rows, not appended system injects. If its boundary falls inside a parallel tool batch, retention extends back to the producing assistant call, and fitting cannot peel that exchange away to satisfy an otherwise impossible budget.

Surface-specific diet may compact repeated overlay assessments and board snapshots using typed identities. Entering overlay review does not make source reads stale: those observations remain available for delivery review and use the shared context-budget pipeline. The host does not scan conversation prose to infer the active task.

## Deterministic fit

Every provider call has a hard ceiling. The synchronous path fits or exposes an irreducible request without a summarizer call:

- estimate the assembled request using provider observations where available;
- preserve pinned and current-turn material;
- apply compaction views and the active surface diet;
- drop whole lower-priority units deterministically;
- refit after system templates are added;
- fail visibly if the irreducible prompt itself exceeds the provider limit.

The ceiling derives from one live budget, read from session limits at each use by the compactor, the projection, and the request fitter: `min(true_window × live_budget_pct, max_live_budget_tokens)`. A percentage of a very large window is not a budget for a paid provider, so a larger window never raises the cap, while a smaller one lowers it. Each continuation record keeps the window it was built under. A protected turn above the ceiling reaches the bounded tool-output representation, then the structured capacity outcome. A standing frame that alone approaches the ceiling, as on a small local model, keeps a quarter of the ceiling for history within the provider window, because refusing every turn would make that model unusable.

The same facts, frame, limits, and compaction revision produce the same fit. Latency never depends on an emergency summarizer call.

The final request fitter preserves frame order and cache tiers, and reduces only the history projection. Continuation detail scales down to recovery references when necessary. Automatic output allocation may shrink to fit the model window; explicit output caps and fixed thinking budgets remain caller requirements. Requests that already fit retain their original messages and output controls. If the required instructions, current request, recovery references, and requested output cannot fit, the host reports the irreducible context limit.

When an active tool exchange still exceeds the window, a recorded result can use a bounded structured projection or a canonical record request. The original arguments, call/result pairing, outcome, trust floor, and canonical bytes remain intact. This fallback requires recall and performs no summarizer work.

## Continuation retention contract

The host preserves the current user instruction, a bounded window of earlier original instructions, and the active worker assignment, and renders operational state from its owning subsystems. Supporting narrative may be summarized, but a model summary never establishes permissions, verification, or workflow completion. Older instructions stay addressable through canonical recall; a follow-up does not delete them or authorize their replacement. Session length never forces an unbounded instruction bundle into the prompt.

Compaction covers the exchanges removed from the prompt. Each source range remains represented by retained text, source-linked summary entries, or a recoverable index. The prior continuation is an input to every subsequent generation. Coordinator and summarizer budgets are resolved independently; changing the receiving model rebuilds its projection from canonical history. Optional local ranking affects supporting detail only, and unavailable or untrained ranking retains the deterministic baseline.

## Canonical history recovery

Compaction changes the model's view; canonical transcript rows remain addressable. A narrow `recall` query recovers an evidence handle. The `history` argument pages the caller's own transcript by immutable ordinal, then reads one indexed message body in Unicode windows. A source watermark reports corrections to the covered transcript; recovery reads use ordinal seeks and bounded body windows rather than scanning the covered transcript for a global correction count. Recovery never widens a worker's scope and recorded source contents never claim to be the current working tree.

## Asynchronous compaction

High-quality summarization runs outside the coordinator critical path.

```mermaid
flowchart LR
    A[Assemble] --> F[Fit immediately]
    F --> P[Provider call]
    A -->|soft watermark| Q[Schedule compaction]
    Q --> R[Single writer]
    R --> V[Versioned compaction view]
    V -->|next turn| A
```

The soft watermark creates runway; the hard ceiling still uses deterministic fit. A per-session writer serializes background and manual compaction of `compaction_views`, binding each view to a constant-size `covered_through_ord`, boundary-message identity, and source mutation sequence. It folds canonical ordinal pages into the prior bounded view instead of loading an old session at once. The next turn validates that the boundary is live and no covered row changed, then seeks only the appended ordinal suffix. It never materializes a growing covered-id set.

A long autonomous turn is not pinned from its opener. The active turn stays canonical while it fits the working-set allocation: 128 rows, `max(16384, target_tokens/2)` tokens capped by the history share, and the matching bytes. Beyond that, a complete-exchange boundary starts the recent suffix, and summary pages stop before it. A valid view replaces only `intent < ord <= min(covered_through_ord, working_set_start - 1)`. Rows between coverage and the suffix stay canonical while hard limits allow; otherwise a reference-only notice names the omitted interval, which neither establishes summary coverage nor advances it. A summary range that crosses the boundary is never clipped: the suffix begins after it, so summarized exchanges are not presented as independent evidence. When a summary reaches into the turn, the opener precedes it.

The host publishes a deterministic, recoverable baseline independently of summary availability. Only complete JSON records satisfying the continuation parser become prose enrichment. Timeout, malformed output, and provider failure preserve the baseline; a bounded synthesis pass may retain previously accepted source pages while leaving the remainder referenced. Publication validates source identity and fences competing generations.

The summarizer receives the current request as relevance context, the prior continuation, and bounded source pages in canonical order. Its own model window sets the input and output budgets. Whole observations are segmented into recoverable windows; host framing is included in each page budget. A malformed or output-limited first answer gets one retry with a smaller input ceiling. Output arrays and item lengths are bounded in the provider schema and by host parsing. The current user request is excluded from model-generated fields and pinned verbatim in its original canonical row, including its authority and attachment boundaries. The checkpoint records the compaction event. Operational progress comes from its live owner; an old checklist is never pinned into future prompts.

Compaction summaries are untrusted data projections. They cannot carry user authority, invent host state, erase secret-redaction provenance, or replace evidence that must be reacquired.

The continuation record the model reads is host-composed from the summarizer's lines plus the rows compaction removed or shrank, each named by its evidence handle when it minted one. When the session's profile carries `recall`, the record says that `recall` by handle returns the observation as it was; a tool result shrunk in place carries the same pointer in its `[compacted …]` banner. Compaction moves detail out of context, not out of reach; see [Tools § Recall](tools.md#recall).

Explicit force-compaction also publishes useful deterministic reductions immediately. Optional synthesis enriches them asynchronously. A bounded synthesis candidate may also be prepared when its reference-only baseline would not repay the replacement overhead; publication still requires useful savings and an unchanged captured projection generation.

Acceptance compares the complete replaced page with its replacement: continuation record, checkpoint, trust markers, and tool arguments. Both the shared transcript estimate and the model-facing text must save at least the configured absolute minimum and relative margin (`session_min_savings_tokens`, default 256; `min_savings_pct`, default 10). The untouched suffix contributes neither the minimum saving nor the percentage denominator; the full candidate must also shrink in both measurements. Declared encodings use embedded ordinary-text tokenizers; an unknown encoding is labeled `estimated` and requires at least 25% page savings. Text fields over 1 MiB or uninterrupted whitespace/non-whitespace runs over 4 KiB also fall back to that labeled estimate on both sides, bounding the tokenizer's worst-case merge cost. Tokenized text excludes provider transport framing and images, so it is not a billing count. A useful partial reduction may be published above the target; the compact API reports `target_met` separately from the change, alongside method, measurements, reason, and persisted generation.

A protected-history lower bound rejects unproductive plans before a provider call. Source pages grow within row, byte, and token limits without separating tool exchanges. Their ephemeral capture is independent of the smaller persisted recovery-hint budget, so enrichment cannot skip source rows when hints are omitted. A bounded durable memo remembers the last valid but insufficient summary, keyed by the selected sources, prior continuation, current request, policy, model selection, and rendered prompt revision. An untouched suffix or a different session target does not invalidate that decision. Deterministic baselines do not overwrite synthesis memoization. Provider and parsing failures never enter this memo. Publication rechecks the source watermark and commits the view and session generation together; optional enrichment must fit the accepted projection in both measurements.

Compaction is independent of pricing: the session trigger selects when to compact, and a financial estimate never does. See [Cost § Compaction independence](cost.md#compaction-independence), which also carries the worker-charter protection that runs before a background compaction and the chunk-projection reuse rule.

## Token truth

Before the provider has reported usage, budget estimates use a character-based approximation and a cold-start reserve. The approximation can undercount or overcount; the separate compaction acceptance measurement uses the declared tokenizer when available. After a completion, assembly records observed prompt overhead so later budget decisions include static system and schema material, not only transcript text.

Automatic attempts are bounded before any candidate scan. Each session keeps one in-memory attempt record beside that memo, keyed by compaction generation, model selection, compaction policy, summarizer, and summary prompt. A page that found no reduction, including a turn whose eligible history is entirely protected, stays suppressed until 32 further rows are appended, a new human instruction arrives, a covered row is edited or rewound, or the key changes. Rows are counted, because ordinals can have gaps. Typed transient provider failures retry at most three times for an unchanged key, after 5, 30, and 120 seconds or a longer declared retry-after, without needing a new message and only while compaction is still needed. Deterministic capacity and configuration failures, and failures with no recognized type, wait for a relevant change. Canceled and superseded work records nothing, and shutdown disarms retries. Explicit force-compaction skips this suppression and the memo, under the same per-session admission. Request fitting never depends on any of this, so a summarizer outage cannot produce an oversized request. A restart empties the record; the durable memo still spares the summarizer call on an unchanged page.

Token observations use the final provider attempt and are scoped to its provider and model. Billing retains usage across all attempts. A receiver switch discards the previous receiver’s calibration. The final fit uses observed input with a composition margin beside the native request estimate. A bad estimate may cause earlier fitting; it cannot cause the host to skip a gate.

## Summarize tool

The [`summarize`](summarize.md) tool returns a structured context pack as a durable tool result. If the pack exceeds its inline ceiling at commit, the full result spills and the message keeps an address (`compactSpillSummarize`). Assembly may project that pack, but commit never deletes its substance to satisfy model context. Packs cite handles to their source evidence; they are navigation aids, not proof that their claims are current.

## Invariants

- Prompt bytes are projections, never the transcript of record.
- Assembly is pure and deterministic on the synchronous path. Host facts that need a process to learn, such as the pack board's local toolchain versions, are computed in the background and read as the last completed result; assembly never waits on them.
- One revisioned turn frame feeds every turn consumer.
- Authority is explicit per content part and projected last.
- Secret screening occurs before commit and before truncation.
- Large tool substance remains addressable.
- Background compaction has one writer and never blocks normal turns.
- Compaction splices use indexed ordinal and mutation watermarks; a mismatch fails closed to canonical facts.
- Templates explain typed facts; prose does not become host fact.

## Context-scaled history representations

History has four representations: original exchanges, detailed continuation blocks, a compact continuation, and recovery references. A receiver receives one representation of each covered range. Context allocation reserves the active request and host instructions first, then allocates recent exchanges and continuation detail from the remaining budget. Small windows may omit detailed blocks.

Unprojected fallback and post-view suffix reads scale with the receiver window and are bounded by rows, estimated tokens, and payload bytes, paging backward from the latest turn in fixed database windows while preserving complete tool batches and the active user request. Switching a compacted session to a larger receiver window restores canonical tail exchanges that now fit the receiver's target budget and shrinks or omits the continuation prefix to cover only the remaining prefix.

A provider cache reuses a request's unchanged prefix, so history cutoffs hold still instead of tracking the budget. The bounded tail, the working-set start, and the final fit each keep a selected canonical row across appends while their hard row, token, and byte budgets hold. A required advance moves to a complete-exchange boundary on a 32-row ordinal grid, aiming for up to 32 free rows, `max(2048, budget/16)` tokens, and matching bytes; the reserve is best effort and never overrides the hard budgets or the latest exchange. A final fit tighter than the loader's bounds feeds later requests, which replay its cutoff, its omission notice, and any recoverable tool-body projections unchanged. With two rows per call the first retained row changes once per 16 calls.

These cutoffs are rebuildable projection state, keyed by published view generation and effective fit configuration and revalidated against the identity of the rows they name. A rewind, a replaced source row, a model or window change, or a new view resets them, and losing them costs one explained reset. They grant no coverage or authority.

Prefix reuse is measured on the request each adapter serialized, in the prompt-cache debug log. `first_difference` attributes the longest unchanged prefix from structured facts: an appended row, changed tools, standing content, tail injects, a published summary, a named cutoff change, or `history_row_changed` when a retained row changed with no host explanation. `prefix_method` labels the units: token counts where the catalog declares an encoding, otherwise a serialization proxy in bytes. Both compare whole serialized segments with transport key order and cache markers removed, so they are an upper bound on what a provider can reuse. Provider-reported reads stay in separate fields.

The reference representation records canonical ordinal boundaries and bounded recovery coordinates. Its size stays bounded as the session grows. Compaction does not remove canonical records. Receiver context size determines presentation; summarizer context size determines bounded synthesis batches.

Bialy may rank eligible continuation detail when a trained head is available. It does not determine transcript deletion, coverage, authority, or the fallback representation. The deterministic policy remains complete without Bialy.

## Asynchronous continuation synthesis

The host publishes a bounded deterministic history representation before requesting summary enrichment. Request assembly never waits for the summarizer. A pending, slow, failed, or absent summary leaves canonical recovery available and does not stop chat.

Summary completions are accepted only for their captured source identity and coverage boundary. A stale completion cannot replace a newer projection. Concurrent requests share bounded synthesis work rather than creating an unbounded backlog. On a local provider shared with the coordinator, foreground admission cancels background synthesis and takes the lane; late completion cannot release the foreground lease.

Provider health distinguishes explicit failures from slow or pending work. Individual failures are quiet. A sustained sequence of provider failures can report that the summarizer is unavailable; chat continues using the deterministic representation. A successful response clears the outage state.

## Publishing Reader facts

Declare template variables and parameterized families in the Reader catalog. Bind each to the typed observation used when constructing the session's Reader. If a rule exposes the same observation, reuse its semantic source and preserve the Reader's request-time scope. Exercise the actual request path with differing source values and check the Reader built for each session. [Host fact contract](architecture.md#host-fact-contract) · [Reader catalog](../lycaon/config/packs/painted-wolf/platform/host/reader-facts.yaml)
