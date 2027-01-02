# Grounding

Grounding binds agent claims and workflow outcomes to observations the host can resolve after the model turn, transcript compaction, worker completion, or process restart.

**See also:** [Architecture](architecture.md#grounding-and-host-authority) · [Coordination](coordination.md) · [Tools](tools.md) · [Worker result contract](worker-result-contract.md) · [Search](search.md) · [Prompt assembly](prompt-assembly.md) · [Scan findings](scan-findings.md) · [Visual surface](visual-surface.md)

**Machine truth:** enforcement policy in [`security/host/grounding.yaml`](../lycaon/config/packs/painted-wolf/security/host/grounding.yaml) · evidence-kind catalogs under `lycaon/config/` · records, handles, and verdicts in `lycaon/internal/evidence/` · citation grammar in [`internal/citationmd`](../lycaon/internal/citationmd) · rejection codes and feedback in `lycaon/config/packs/painted-wolf/platform/policy/` · circuit breaker in `lycaon/internal/grounding/` · closeout audit in `lycaon/internal/guidance/` and `lycaon/internal/workerplan/`

---

## Why grounding is a host concern

Model prose is useful communication but weak authority. It can omit context, confuse a stale observation with a current one, or describe another session's work as first-hand. The host therefore records evidence at tool and subsystem-owner boundaries and evaluates references to it when a worker completes, a reviewer submits a verdict, a coordinator sends a mid-turn note, or a batch closes. Grounding does not decide whether an action was permitted or a gate exists; it answers whether a claim resolves to the evidence and proof scope it cites.

## Evidence model

Evidence-producing tool results mint durable records addressed by append-only handles (`kind#ordinal`). Every tool a model can call declares the kind of its results, or why they prove nothing by themselves. A kind is an open category; a shape is the closed resolution behavior (file region, URL, command, artifact, opaque observation). A failed command or Git effect may mint an outcome receipt that records the failure and never establishes success.

The transcript is presentation history; the evidence ledger is the resolution substrate. Output is screened for secrets before either commits. Compaction may drop a tool row from the model's context but never rewrites the evidence row, which stays addressable in the session records, so prompt optimization cannot weaken auditability.

Observation identity and file currency are separate. An exact handle keeps resolving its captured body after the file changes; an unqualified path resolves only current observations. Several of them can hold one line with different text, when the file changed or a worker read its own copy: each showed the line, so the citation stands, on the session's own last reading of it before a worker's. The host never substitutes a newer body to make a contradictory historical citation pass. Supersession never invalidates a command, Git, or scan receipt merely because its output mentions the file. A `command#` handle proves that execution and its status; it grants no source read authority and supplies no verification verdict.

A coordinate says what a file holds at a line, so the host settles it on the fact that shows it. When the named handle read other lines of the same file at the same whole-file digest, the observation that showed the cited lines decides; another file, another digest or another worker's reading never does. Lines of a file that the session's own recorded writes produced need no read-back: the host reads the file as the session has it now and accepts the coordinate while its digest is one that those writes stored. Such a citation names no observation. A file with an external origin, a change the host did not record as the session's write, and a worker's write cited by its parent all still need a reading.

## Proof layers

Tool receipts, the delegation ledger, source verification, citation evaluation, workflow gates, and the authorization ledger each prove one thing, and no layer substitutes for another. Parent synthesis may union child ledgers, but the union keeps the leg namespace, so a worker's read never becomes a parent first-hand read. Test evidence is bound to the admitted source snapshot: unchanged content stays current, changed content does not inherit the pass, and a promoted integration needs its own verification even when every child was green.

---

## Verifiable citations

A citation names enough structure to resolve one observation: a handle, a path with a line or excerpt, an observed URL, or a present artifact id. A bare path names a file, not a claim: on every surface it resolves to the newest current observation of any part of that file, and a path never observed resolves to nothing. A bare handle suffices for a listing, command result, or scan artifact. Words beside a handle or a path with its line, in the same bracket, stay text and claim nothing, however many they are. Words that name lines are checked as lines. A bracket is refused when it cannot be read for certain: two sources where one is meant, or lines that do not form one range. A bracket that holds such a reference is never taken for prose.

Resolution yields one of five verdicts (`internal/evidence/resolve.go`). **Matched**: claim and observation agree directly. **Traced**: the reference reaches the observation without a quoted excerpt, or a coordinate falls in a delivered range whose numbers the reader counted. **Bound**: the exact resolver bounced the citation, but exactly one record satisfies every structured field, so the host adopts its handle. **Ambiguous**: several records fit. **Unverifiable**: none does. The first three are grounded. Binding saves repair on correct citations that miss an exact match; ambiguity stays a verdict because picking one record would manufacture provenance.

Excerpts must match one contiguous span of the cited observation. Each worker round has its own current-source boundary. A worker finding that names an unobserved line of an observed source keeps the source and loses the line, and the report says so.

---

## Evidence-grounded prose

A coordinator's speech is Markdown with citations inline where each claim is made. Citations make observations verifiable by the reader; they do not certify the answer. One form per kind: `[read#3:42-58]` for a handle and range, `[internal/a.go:42]` for a path and line, `[RFC 9110](https://example.test/spec)` for an observed URL, `[auth.go](internal/auth.go#L42)` for a workspace link, `[artifact:<uuid>]` to present a visual artifact. Further lines of one source may follow it, as in `[internal/a.go:42,50-54]`. A link to the reader's own machine is an address to open, not a citation: it needs no observation and supports no claim. The parser owns the full grammar.

A bracket counts as a citation only on a structural signal, so ordinary prose stays prose and code is literal. Narrative text is advisory: a path mentioned outside a citation never creates an observation.

Notes and closeouts read as plain prose: presentation hides handles, job ids, and watch ids, so a resolved citation with a path becomes a link and a pathless one is removed. A cited command or capture has Show in chat, which opens its activity row.

**What must be cited.** Every supplied reference is validated on every turn. Whether citations are required follows the current user-intent window: one with no citable observations may omit them, and the reply is stored as exempt speech (`evidence_optional`) with no evidence state. An unreadable ledger is not an empty one and never earns the exemption.

**Host attachment.** Missing citations never force another turn. The host keeps the answer and attaches a bounded set of recorded references, the newest first, labelled **Host-added (observed)**. Unobserved references cannot enter that set, and an empty ledger never produces invented sources.

**Citation repair.** The host first repairs what it can prove: a coordinate its own source showed only in part shrinks to the lines that were shown. It picks no source, because that would manufacture provenance. Then it keeps the answer and asks only about the citations still open. Directives change those and nothing else, whole or not at all; beside tool calls that only observe they count once the calls have settled, however the batch ends, and the other words beside them are an update. A call that may have changed something retires the kept answer, and the model is told that its directives changed nothing. A whole new answer is judged by its own citations and replaces the kept one. Two cases keep the earlier answer: the new one says something else and cites nothing observed, as a remark about the repair does, or it leaves more citations open. Leaving out a citation is always allowed. Choices come from the rejected citation's structured fields, never from guessing intent, and a missing handle never makes the host repeat an effect. When repair is exhausted, the host publishes the latest kept answer with the references it can resolve; rejected references never become matched citations.

**Reading the report.** On a workflow's report phase, a closing top-level `json` fence is the report document, read strictly against its declared type with every misfit named by path. Report fields are conclusions, not references, so document repair has its own budget, and a document still refused is stored with its defects, never as accepted ([Workflows § Reports](workflows.md#reports)).

**Which evidence a closeout may cite.** Its own session's observations and those of every worker leg dispatched since the current user intent, taken from dispatch records, so compaction never narrows the set.

## Mid-turn notes

A coordinator speaks before the turn ends by writing text beside its tool calls. On a surface that declares `publishes_mid_turn_text`, the host audits that text against evidence observed before the tool batch runs and publishes it as an `agent_note` row or withholds it with a typed code; the decision never stops the tools. Uncited text publishes as exempt speech until citable observations exist. After that, text that cites nothing is withheld, whatever it says: the host attaches references only to a final answer. The model hears of withheld text before its next request, also when the batch could not start or a person's message came in between, so it never takes unseen text for something the person read. Of text that cites nothing it hears once in a request, and again only after a published update. A reply that the host never decided on, because its turn died first, is withdrawn from model history before the next turn.

Each handle proves only its own fact: `[task#1]` the accepted dispatch, `[command#4]` that execution. A watch match delivered to a session mints a citable `watch_match#N` receipt; it proves only that the watch reported that match. An unresolved reference spends the shared grounding friction; missing citations and syntax errors charge nothing, because they make no evidence claim.

A note's identity derives from its carrier message, so publication is idempotent and a crash never replays tools. Feedback is in [agent tool feedback](agent-tool-feedback.md#assistant-text-beside-tool-calls). Workers never write to the person's transcript; they report through completion envelopes.

---

## Surface verification

Visual proof separates design intent from observed state. A mockup supports intended layout, a live page snapshot what the running app rendered, a sealed `terminal_capture` one process's settled screen, a geometry measurement size and position. The evidence shape must match the claim: a mockup cannot prove the app works, flat command output cannot prove what a terminal rendered, and a screenshot cannot prove a measurement the host never took. Missing artifact bytes are represented explicitly, so a report cannot imply an unavailable image was reviewed. Details: [Visual surface](visual-surface.md).

---

## Synthesis wrapup gates

Synthesis is eligible when worker jobs are terminal, overlays are resolved or held as an explicit blocker, required verification passed at the current integrated generation, review and human gates are settled, and cited evidence is in the permitted union. These are machine facts; the host never searches prose for "done" or "tests pass". A blocked result stated from structured state is a legitimate closeout: grounding requires honesty, not forced success.

## Grounding friction

Repair spends a shared friction budget per user intent (each newly entered workflow phase starts afresh) and ends in ledger assembly or a partial result rather than a loop. Severity is per-surface policy in `grounding.yaml`: an ungrounded post-turn reply warns, while a closeout and a shared finding block, because a finding becomes shared state later work treats as established. A circuit breaker on repeated ungrounded turns can flag or stop the session, and escalation is sticky.

## Invariants

- Evidence is recorded at subsystem-owner boundaries, never reconstructed from decorated result prose.
- Compaction does not rewrite committed evidence or narrow the legs a closeout may cite.
- Worker evidence keeps worker provenance in the parent.
- Verification is valid only for the source generation it checked.
- Citation shape must match claim shape.
- Repair is bounded; a fallback never records a refused report as accepted.
