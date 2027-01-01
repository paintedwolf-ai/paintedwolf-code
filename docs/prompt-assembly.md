# Prompt assembly

Prompt assembly turns durable session facts and current host state into the bounded projection sent to one model call. Model context is never the canonical transcript.

**See also:** [Architecture](architecture.md#facts-projections-and-caches) · [Agent prompt templates](agent-prompt-template.md) · [Session](session.md#continuous-context-budgets) · [Grounding](grounding.md) · [Cost](cost.md#compaction-independence) · [Security](security.md#untrusted-content-inbound)

**Machine truth:** `lycaon/internal/coordinator/assembly` · `lycaon/internal/session/promptassembly` · `lycaon/internal/llm/compaction` · `lycaon/internal/tokenest` · `compaction_views` in `lycaon/internal/db/schema.sql` · [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml) · [`docs/generated/host-facts.md`](generated/host-facts.md) (generated)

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

Assembly marks two reusable boundaries. The standing prefix contains the system prompt, pre-history context and offered tool procedures. Its key covers prompt revision, roots, effective agents, execution mode, verify command and what the text reads of its reader: profile, tools, arguments, effects and readable tables. [Guidance](decision-engine.md) follows offered tools and typed host facts. The second boundary closes fitted history before the changing tail. A change to a keyed input invalidates the prefix with a typed cause; a cosmetic transcript change does not.

Only the turn opening predicts tools. Replay reconciles visibility without another prediction. Explicit `request_tools` grants apply on the next send. Unavailable, rebound or revoked tools lose standing immediately. Provider and model changes record a `model_changed` boundary without delaying failover or granting tools.

Sessions and workers with equal standing inputs produce byte-identical prefixes within each adapter grammar. Agent IDs, assignments and timestamps stay outside standing. Cache namespaces are independent.

Root `AGENTS.md` follows the standing boundary in its original role. The project overlay joins it only when the published policy index shows no nested policy. Each turn reads the index once and assumes nested policy until publication. The tail holds nested and other-root instructions, gates, roster updates, pending worker messages and evidence requirements. The source-change brief stays with its opening prompt. Agents read skills through `skills_read`. Single-system-slot providers receive later host messages as conversation content. [Provider policy](providers.md#prompt-cache-policy) defines cache marks and lifetimes.

Tail, working-set and fit cutoffs hold while budgets permit. Forced advances record their constraint and move to a complete exchange with append reserve; a forced fit advance frees the trigger-to-target band share so the held window survives the appends that band covers. Rewinds, row replacements, model or window changes and view adoption reset cutoffs; losing the tracker costs at most one scoped rebuild.

A carried message stays as sent. Newer notices, accepted replies and later decisions settle it from behind as separate messages; settled notices leave history when summarized. Secret screening is the sole exception and records a cut on the next request.

Reuse requires one store snapshot proving append-only continuity, validating boundary identity, watermark lag, generation, rendering authority and each retained row’s digest (structured content, visibility, tools, artifacts and reasoning). Appends project only the uncovered suffix; failed validation or clock reversal rebuilds from canonical history, and storage errors propagate.

The debug log measures serialized requests and records each written interval’s primary cause alongside concurrent changes. Retained edits use disjoint ordinal ranges. Summary publications cover only summarized rows, so an unrelated edit stays visible.

## View context

Each prompt that opens a coordinator turn records what the person had in view across visible windows: open editors with selections and unsaved state, open diffs, the last opened tree folder, a search and selected security findings, including outside and worker files. The view is stored on the message and shown first in its action bar.

The model sees the view only when it changes, placed directly before that prompt so it stays fixed in history without disturbing the cache. Lists are bounded, search queries are quoted as data, and worker files are marked as read-only worker copies. The view is context, not authority: naming a file grants no access.

## Instruction and data authority

Authority projection is the last assembly step, through one projector. System, developer and direct user parts keep instruction authority; tool output, retrieved content, project files, summaries and other untrusted material are marked as data. A sentence's position in a message does not make it an instruction. A person's denial guidance travels as a user part, while quoted user text inside tool output stays data. Debug fields and host metadata never reach the model because they sit beside content. Worker project guidance is a standalone developer-authority observation, assembled on every call.

## Secret-hygiene boundary

Secret detection is the deliberate exception to lossless message facts. Detected secret spans in tool results are replaced before spill, evidence indexing, message commit, full-text projection or publication, and redaction precedes length clamping so truncation cannot turn a secret into an unrecognized partial disclosure. Metadata records each replacement's location and kind, never the original length; clients render from metadata rather than searching for marker text, and the same metadata decides the one notice a request carries. A live managed value is written as its reference ([Secrets](secrets.md#value-metadata-and-reference)).

The raw result may exist only as a request-scoped overlay for the outbound decision that caused screening; it cannot reappear through reload or search. When new evidence identifies a value, older rows are rescreened, trading transcript fidelity for credential safety. Authorization detail has its own redaction policy.

## Tool-result projection

Tool results commit an honest durable form before assembly sees them. Small results stay inline; large ones keep a bounded summary or index plus an addressable spill. Structured residues are bounded by total bytes, keep exact totals and direct references, and record a reduction only when one happened; failed storage leaves the original intact. Surviving tool bodies are sealed across fitting, so a generic fitter never partly rewrites structured content. A persisted `summarize` pack that exceeds its inline ceiling spills like any other result; historical packs cite handles and are navigation aids, not proof that their claims are current ([File briefing](summarize.md)).

Tool procedures follow the schemas offered on each request and are rebuilt per call, never stored as history. Deferring a tool postpones its instructions until it is offered without dropping them.

## Fitting

Every provider call has a hard ceiling, and the synchronous path fits without a summarizer call: estimate from provider observations where available, keep pinned and current-turn material, apply compaction views and the surface diet, drop whole lower-priority units deterministically, refit after templates are added, and fail visibly if the irreducible prompt exceeds the limit. Protected instructions take precedence over the fit target: an oversized request never becomes a smaller one with its task or policy removed. The same facts, frame, limits and compaction revision always produce the same fit.

Priority runs roughly: current request and workflow frame; obligations, checkpoint decisions and worker assignments; evidence needed for the current action; recent continuity; older detail held by a compaction view; reacquirable or superseded material. Pins protect the rendered system instructions, the latest user request, a worker's charter and the request's tool procedures. Pins are host-created; model prose cannot pin itself. Retention never splits a parallel tool batch from the call that produced it, and the diet never scans prose to infer the task.

The ceiling comes from one live budget, the smaller of a share of the true window and an absolute cap in automatic mode, because a share of a very large window is not a budget for a paid provider. Automatic and explicit windows share the same capped content-sizing formula for a given true window: an explicit window may hold more live history without enlarging per-payload inline ceilings, and smaller overlays tighten both modes while larger persisted values stay stored and clamp at use. Every session producer—coordinator, workers, helpers, retries and cache refreshes—obeys an independent model-input budget derived from usable capacity after output and instruction reservations. When a standing frame alone nearly fills the ceiling, as on a small local model, history keeps a fixed share within the window. Automatic output allocation may shrink; explicit output caps remain requirements. An active tool exchange that still does not fit uses a bounded structured projection or canonical record request with arguments, pairing, outcome and trust intact.

## Compaction

Compaction changes the model's view; canonical rows stay addressable in the session records, where `messages` orders the caller's own transcript by immutable ordinal. Recovery never widens a worker's scope, and recorded source contents never claim to be the current working tree.

```mermaid
flowchart LR
    A[Assemble] --> F[Fit immediately]
    F --> P[Provider call]
    A -->|soft watermark| Q[Schedule compaction]
    Q --> R[Single writer]
    R --> V[Versioned compaction view]
    V -->|next turn| A
```

Summarization runs off the critical path. The soft watermark makes runway, while the hard ceiling still uses deterministic fit, so a summarizer outage cannot produce an oversized request. One writer per session serializes background and manual compaction. Each view binds to a coverage ordinal, a boundary message and a mutation sequence; the next turn checks that nothing covered changed and reads only the appended suffix. A write that changes nothing a summary or a request reads, such as the file changes of a command that ended later, leaves the view current; one list of such fields decides this. An edit inside the covered range is repaired before the next request: the pages that read the edited row lose their findings and are summarized again. A finding that several pages stated rests on all of them, so a change under any one removes it. A rewind or a redaction rejects the whole view, and because the boundary is a foreign key, a stale background writer cannot republish against a deleted boundary. A mismatch fails closed to canonical facts, and an uncovered suffix too large to assemble schedules compaction and fails visibly rather than skipping a gap.

The host first publishes a deterministic, recoverable baseline, independent of any summary: one bounded list of earlier observations on record, where each line carries the source's handle or message address, host-recorded description and receipt outcome (command excerpt, completion report opening, exit code, verification verdict, program state, stop code), and the exact query for that record when the turn can run it, plus a count of covered observations beyond the list. Under a tight token budget, descriptions drop from the oldest lines before any line is dropped; otherwise lines keep their descriptions and carry no call. Only complete records that pass the continuation parser (facts, completed work and evidence to reacquire) become prose enrichment; timeouts, malformed output and provider failures keep the baseline. Findings share one size, derived from the receiver's budget for the record, and one order decides which are stored, shown and passed to the next page: first one finding of every page, spread over the whole covered range, then the further findings of each page, newest first. A long chat therefore thins out evenly and keeps its beginning. A source counts as summarized while an item of its page survives, and coverage never passes a row that no page was offered. The record names the covered ordinals that no finding stands for.

A cut reserves the record's room when it is published, so later findings neither undo its savings nor pass the hard ceiling. Every replacement of a record, from a new summary or a repair, keeps to that room. A cut and a repair replace the sent prefix in any case and take a waiting summary with them; between them one discretionary adoption is permitted; a record that still has no findings adopts its first summary at once. Late enrichment survives restart until an eligible boundary. Required invalidation or fit takes precedence, and a stale completion cannot replace a newer view. History has four representations (original exchanges, detailed continuation, compact continuation, recovery references), and each covered range reaches a receiver in exactly one. Every source range stays represented by retained text, source-linked summary entries or a recoverable index, and the continuation names removed rows by evidence handle.

Each summary page sent to the summarizer renders rows as a header line of host identity, provenance, redaction, tool-result linkage and bounded `evidence_handles=` (at most half the part width, with overflow replaced by an omitted count), followed by the payload slice as plain text: tool calls with arguments encoded once as compact JSON alongside their spilled, truncated and malformed facts, recorded execution fields, and the row's projected text verbatim. A cursor slices payloads dynamically to the space left on the page after the fixed envelope, prior clues, current request and part header, up to the configured message budget, so smaller retry budgets cut smaller parts and a page is refused only when the fixed envelope alone leaves less room than one header and a minimum slice.

The current instruction, a bounded window of earlier instructions and the active worker assignment are preserved, and operational state is rendered from its owning subsystem. A summary never establishes permissions, verification or workflow completion. Summaries are untrusted data: they cannot carry user authority, invent host state or erase redaction provenance. A long autonomous turn keeps a canonical working set, and a summary range that crosses its boundary is never clipped.

A replacement is published only when it saves a configured minimum in both the transcript estimate and the model-facing text. A bounded memo remembers insufficient summaries, and attempts that found nothing wait for new rows, a new instruction or an edit. Transient provider failures retry a bounded number of times. Compaction is triggered by context, never by price, and below the watermark nothing already sent is shortened, because that would renew the provider's cache behind it.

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

## Publishing Reader facts

Declare template variables and parameterized families in the Reader catalog. Bind each to the typed observation used when constructing the session's Reader. If a rule exposes the same observation, reuse its semantic source and preserve the Reader's request-time scope. Exercise the actual request path with differing source values and check the Reader built for each session. [Host fact contract](architecture.md#host-fact-contract) · [Reader catalog](../lycaon/config/packs/painted-wolf/platform/host/reader-facts.yaml)
