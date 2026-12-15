# Prompt assembly

Prompt assembly turns durable session facts and current host state into the bounded projection sent to one model call. Model context is never the canonical transcript.

**See also:** [Architecture](architecture.md#facts-projections-and-caches) · [Agent prompt templates](agent-prompt-template.md) · [Session](session.md#continuous-context-budgets) · [Grounding](grounding.md) · [Cost](cost.md#compaction-independence) · [Security](security.md#untrusted-content-inbound)

**Machine truth:** `lycaon/internal/coordinator/assembly` · `lycaon/internal/session/promptassembly` · `lycaon/internal/llm/compaction` · `lycaon/internal/tokenest` · `compaction_views` in `lycaon/internal/db/schema.sql` · [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml)

## Facts, projections and caches

Facts are the authoritative record: messages, evidence, workflow state, authorization events. Projections are consumer-specific views derived from facts. Caches are disposable. Den's transcript, the coordinator's prompt, search, the authorization audit and debug captures each read their own projection, and none treats another's lossy view as canonical. So model context can shrink without rewriting history, and Den stays honest about what happened.

## Assembly

Each request captures one immutable snapshot of host wiring, so a dependency change applies to the next completion, never halfway through one. History is fitted first (compaction view, surface diet, deterministic fit); the system prompt, current turn frame and tail injects are appended; then the complete request, including the offered tool schemas, is measured through the provider adapter and refitted. The first pass reserves an estimated frame cost because it cannot see a frame that does not exist yet; the final pass may remove more history but never protected instructions.

```mermaid
flowchart LR
    F[Session facts] --> C[Apply valid compaction view]
    C --> T[Project large tool results]
    T --> B[Deterministic fit over history]
    B --> S[Append system prompt, turn frame, tail injects]
    S --> A[Project instruction/data authority]
    A --> P[Add active tool procedures and refit]
    P --> M[Provider request]
```

The synchronous path is pure over its inputs. It may schedule background work but never rewrites canonical messages or persists a lossy fit. Facts that take a process to learn, such as local toolchain versions, are computed in the background and read as the last completed result.

Each coordinator turn receives one revisioned frame: workflow run, phase, gates, obligations, human state, agent roster, host resources and prompt surface. Tool policy, spawn policy, prompt rendering and debug metadata all consume that frame, and it is rebuilt if a host effect changes the workflow revision before the provider call. Roster exclusions carry the codes dispatch would return, so the prompt cannot advertise an agent the host would refuse by a different calculation.

## Prompt cache tiers

Assembly marks two cache boundaries. The standing prefix (system prompt, the injects before history, and the offered tool procedures) changes only when the host re-decides the standing surface. Its key is derived from typed inputs: prompt source revision, turn profile, roots, effective agents, loaded tools, execution mode and the declared verify command. Guidance adds nothing of its own to the key: a prompt unit renders exactly while a tool it attaches to is offered, and otherwise by typed host facts ([Decision engine](decision-engine.md)). Fitted history is the second tier, closed before the tail injects.

Within a warm turn, Painted Wolf Code keeps standing tool decisions stable: at most one speculative addition decision runs at turn open, and explicit `request_tools` calls expand the standing set on demand. Later mid-turn speculative tool proposals are deferred until the next turn open or a cold boundary so the standing prefix stays byte-identical across sends in the same turn. Mandatory withdrawals for tool unavailability or policy revocation take effect immediately on the next send and deny subsequent execution, even when multiple withdrawals happen in the same turn; they are counted independently of speculative decisions and never resurrect through `request_tools`. Mid-turn provider or model failover opens a cold boundary with a typed routing cause (`model_changed`), promotes any still-loadable deferred speculative additions for subsequent sends, and is never delayed to preserve a cache prefix.

Sessions and parallel workers with equal effective standing inputs (role, pack, tools, policy, model and workspace shape) produce byte-identical standing prefixes across adapter grammars. Agent identifiers, assignment text and per-request timestamps stay outside standing, and distinct provider cache namespaces never assume a cross-namespace cache hit.

Everything that changes turn to turn (gates, roster states, undelivered worker messages, evidence requirements) assembles into the tail injects after history. A turn's source-change brief is fixed when the turn opens and sits directly before the prompt that opened it, where it stays true. Skills are read on demand through `skills_read`, so no skill roster sits in the standing prefix. The root's `AGENTS.md` sits in a role-preserving segment just after the standing boundary, inside the reusable prefix without being promoted to system instructions; nested and other-root chains stay in the tail. A provider with one system slot receives later host messages as conversation content. Each provider's policy spells the marks and their lifetimes ([Providers](providers.md#prompt-cache-policy)).

History cutoffs hold still while hard budgets remain feasible, because a provider cache reuses only an unchanged prefix. The bounded tail, working-set start and final fit never move gratuitously; each forced advance names its binding constraint and jumps to a complete-exchange boundary with reserve headroom, so reserve-qualified uniform appends advance on a bounded cadence rather than every exchange. Cutoffs are rebuildable projection state, reset by a rewind, replaced row, model or window change or adopted view. Tracker loss permits at most one charged, scoped history rebuild, with immediate canonical correctness and stable holds thereafter. Prefix reuse is measured on the request each adapter serialized, and the prompt-cache debug log attributes each written interval to one primary physical cause while preserving concurrent semantic receipts so an unauthorized edit cannot hide behind a legitimate publication.

Painted Wolf Code holds a projected history prefix only across proven append-only continuity evaluated on one consistent store read snapshot. Each validation checks the prior boundary identity, covered-watermark validity within the store's sequence lag bound, every retained canonical row's authoritative digest (including structured content parts, authority, visibility, tool calls, results, artifacts and reasoning), generation continuity and effective rendering authority. Pure appends keep held rows and append only the uncovered suffix; any covered edit, retained mutation, lost boundary, generation change, capability change, backwards clock or out-of-bound lag fails closed to canonical reconstruction and emits minimal scoped change receipts (disjoint ordinal intervals for mutated retained rows, and covered-only ranges for summary publications) so an unrelated edit to an untouched survivor is never waived. Storage read errors propagate directly.

## View context

Each prompt that opens a coordinator turn records what the person had in view across their visible windows: open editors with their selections and unsaved state, open diffs, the folder last opened in the tree, a search and selected security findings. Files outside the project and worker copies are included. The view is stored on the message, and the message's action bar shows it as its first segment.

The model is told only when the view differs from the last one it saw. The block is placed directly before that prompt, so it is fixed in history and never disturbs the cache. Each list is bounded, and a search query is quoted as data. When a worker file is in view, the block says it is a read-only copy in that worker's workspace, not the project file. The view is context, not authority: naming a file grants no access, and every read still crosses normal admission.

## Instruction and data authority

Authority projection is the last assembly step, through one projector. System, developer and direct user parts keep instruction authority; tool output, retrieved content, project files, summaries and other untrusted material are marked as data. A sentence's position in a message does not make it an instruction. A person's denial guidance travels as a user part, while quoted user text inside tool output stays data. Debug fields and host metadata never reach the model because they sit beside content. Worker project guidance is a standalone developer-authority observation, assembled on every call.

## Secret-hygiene boundary

Secret detection is the deliberate exception to lossless message facts. Detected secret spans in tool results are replaced before spill, evidence indexing, message commit, full-text projection or publication, and redaction precedes length clamping so truncation cannot turn a secret into an unrecognized partial disclosure. Metadata records each replacement's location and kind, never the original length; clients render from metadata rather than searching for marker text, and the same metadata decides the one notice a request carries. A live managed value is written as its reference ([Secrets](secrets.md#value-metadata-and-reference)).

The raw result may exist only as a request-scoped overlay for the outbound decision that caused screening; it cannot reappear through reload or search. When new evidence identifies a value, older rows are rescreened, trading transcript fidelity for credential safety. Authorization detail has its own redaction policy.

## Tool-result projection

Tool results commit an honest durable form before assembly sees them. Small results stay inline; large ones keep a bounded summary or index plus an addressable spill. Structured residues are bounded by total bytes, keep exact totals and direct references, and record a reduction only when one happened; failed storage leaves the original intact. Surviving tool bodies are sealed across fitting, so a generic fitter never partly rewrites structured content. A `summarize` pack that exceeds its inline ceiling spills like any other result; packs cite handles and are navigation aids, not proof that their claims are current ([Summarize](summarize.md)).

Tool procedures follow the schemas offered on each request and are rebuilt per call, never stored as history. Deferring a tool postpones its instructions until it is offered without dropping them.

## Fitting

Every provider call has a hard ceiling, and the synchronous path fits without a summarizer call: estimate from provider observations where available, keep pinned and current-turn material, apply compaction views and the surface diet, drop whole lower-priority units deterministically, refit after templates are added, and fail visibly if the irreducible prompt exceeds the limit. Protected instructions take precedence over the fit target: an oversized request never becomes a smaller one with its task or policy removed. The same facts, frame, limits and compaction revision always produce the same fit.

Priority runs roughly: current request and workflow frame; obligations, checkpoint decisions and worker assignments; evidence needed for the current action; recent continuity; older detail held by a compaction view; reacquirable or superseded material. Pins protect the rendered system instructions, the latest user request, a worker's charter and the request's tool procedures. Pins are host-created; model prose cannot pin itself. Retention never splits a parallel tool batch from the call that produced it, and the diet never scans prose to infer the task.

The ceiling comes from one live budget, the smaller of a share of the true window and an absolute cap in automatic mode, because a share of a very large window is not a budget for a paid provider. Automatic and explicit windows share the same capped content-sizing formula for a given true window: an explicit window may hold more live history without enlarging per-payload inline ceilings, and smaller overlays tighten both modes while larger persisted values stay stored and clamp at use. Every session producer—coordinator, workers, helpers, retries and cache refreshes—obeys an independent model-input budget derived from usable capacity after output and instruction reservations. When a standing frame alone nearly fills the ceiling, as on a small local model, history keeps a fixed share within the window. Automatic output allocation may shrink; explicit output caps remain requirements. An active tool exchange that still does not fit uses a bounded structured projection or canonical record request with arguments, pairing, outcome and trust intact.

## Compaction

Compaction changes the model's view; canonical rows stay addressable through `recall` and the `history` argument, which pages the caller's own transcript by immutable ordinal. Recovery never widens a worker's scope, and recorded source contents never claim to be the current working tree.

```mermaid
flowchart LR
    A[Assemble] --> F[Fit immediately]
    F --> P[Provider call]
    A -->|soft watermark| Q[Schedule compaction]
    Q --> R[Single writer]
    R --> V[Versioned compaction view]
    V -->|next turn| A
```

Summarization runs off the critical path. The soft watermark makes runway, while the hard ceiling still uses deterministic fit, so a summarizer outage cannot produce an oversized request. One writer per session serializes background and manual compaction. Each view binds to a coverage ordinal, a boundary message and a mutation sequence; the next turn checks that nothing covered changed and reads only the appended suffix. An edit or rewind inside the covered range rejects the view, and because the boundary is a foreign key, a stale background writer cannot republish against a deleted boundary. A mismatch fails closed to canonical facts, and an uncovered suffix too large to assemble schedules compaction and fails visibly rather than skipping a gap.

The host first publishes a deterministic, recoverable baseline, independent of any summary: one bounded list of earlier observations on record, where each line carries the source's handle or message address, host-recorded description and receipt outcome (command excerpt, completion report opening, exit code, verification verdict, program state, stop code), and exact `recall` call when `recall` is available, plus a count of covered observations beyond the list. Under a tight token budget, descriptions drop from the oldest lines before any line is dropped; without `recall`, lines keep their descriptions and carry no call. Only complete records that pass the continuation parser (facts, completed work and evidence to reacquire) become prose enrichment; timeouts, malformed output and provider failures keep the baseline. When a summary array exceeds its cap, the record evicts the oldest items and keeps the newest observations (moving duplicates to their newest position and page range), passes the newest clues within budget to the next page, and recomputes source dispositions and summary coverage so a source remains summarized only while at least one item from its page survives (otherwise becoming a reference). Each reduction episode permits one discretionary adoption. Late enrichment survives restart until an eligible boundary. Required invalidation or fit takes precedence, and a stale completion cannot replace a newer view. History has four representations (original exchanges, detailed continuation, compact continuation, recovery references), and each covered range reaches a receiver in exactly one. Every source range stays represented by retained text, source-linked summary entries or a recoverable index, and the continuation names removed rows by evidence handle.

Each summary page sent to the summarizer renders rows as a header line of host identity, provenance, redaction, tool-result linkage and bounded `evidence_handles=` (at most half the part width, with overflow replaced by an omitted count), followed by the payload slice as plain text: tool calls with arguments encoded once as compact JSON alongside their spilled, truncated and malformed facts, recorded execution fields, and the row's projected text verbatim. A cursor slices payloads dynamically to the space left on the page after the fixed envelope, prior clues, current request and part header, up to the configured message budget, so smaller retry budgets cut smaller parts and a page is refused only when the fixed envelope alone leaves less room than one header and a minimum slice.

The current instruction, a bounded window of earlier instructions and the active worker assignment are preserved, and operational state is rendered from its owning subsystem. A summary never establishes permissions, verification or workflow completion. Summaries are untrusted data: they cannot carry user authority, invent host state or erase redaction provenance. A long autonomous turn keeps a canonical working set, and a summary range that crosses its boundary is never clipped.

A replacement is published only when it saves a configured minimum in both the transcript estimate and the model-facing text. A bounded memo remembers insufficient summaries, and attempts that found nothing wait for new rows, a new instruction or an edit. Transient provider failures retry a bounded number of times. Compaction is triggered by context, never by price.

## Token truth

Before a provider reports usage, budgets use an approximation and a cold-start reserve. After a completion, assembly records the observed prompt overhead so later decisions include system and schema material. Observations come from the final attempt and are scoped to its provider and model; a receiver switch discards calibration. A bad estimate may cause earlier fitting; it never causes the host to skip a gate.

## Invariants

- Prompt bytes are projections, never the transcript of record.
- Assembly is pure and deterministic on the synchronous path.
- One revisioned turn frame feeds every turn consumer.
- Authority is explicit per content part and projected last.
- Secret screening occurs before commit and before truncation.
- Large tool substance remains addressable.
- Background compaction has one writer, never blocks a turn and fails closed to canonical facts.
- View context informs and grants nothing.
- Templates explain typed facts; prose does not become host fact.
