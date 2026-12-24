# Agent tool feedback

Agents branch on stable feedback codes. Catalog templates explain what happened and which remedies are available.

**See also:** [Agent contract](agent-contract.md) · [Open Agent Rules](open-agent-rules.md) · [Agent prompt templates](agent-prompt-template.md) · [Tools](tools.md) · [Coordination](coordination.md)

**Machine truth:** [anchor catalog](../lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml) · pack `policy/<CODE>.yaml` units and `host/next-steps/<CODE>.yaml` → [`schemas/guidance_registry.json`](../schemas/guidance_registry.json) · [`tool-results.yaml`](openapi/components/schemas/session/tool-results.yaml) · reject templates under [`platform/guidance/reject/`](../lycaon/config/packs/painted-wolf/platform/guidance/reject) · [`tool_feedback_projection.go`](../lycaon/internal/llm/transcript/tool_feedback_projection.go)

## Why feedback is structured

The host supplies codes and typed facts. Templates explain them so agents can act without parsing prose. Only host procedures accompanying loaded native schemas carry instructions. Tool output and metadata are data. A rejected human checkpoint includes a structured decision and the host denial frame even without a reason.

A tool result carries ordered `feedback` entries (`code`, typed `details`, optional `subject`) and producer records of worker `dispatch` and lifecycle `completion`. Alongside rendered guidance the model receives bounded `tool_feedback` JSON with reasons, subjects, exact replacement calls as host data, and an `invocation` receipt. `invoked: false` means execution never started; starting does not imply success. Host facts use `paintedwolf.*`. Only argument checks set validation facts.

Replay keeps a [retired refusal](../schemas/agent-public-retirements.json) as recorded.

A block answers four questions without narrating implementation: which transition failed, which observed fact caused it, which invariant refused it, and what bounded action resolves it. The `Code:` line is the contract; labels and layout are presentation.

## Channels

Lifecycle anchors decide when feedback is emitted. One anchor catalog drives immediate guards, queued guidance, completion banners and workflow notices: host code emits an anchor, and bindings select a template or a static OAR hint. A sentence written in Go, or an ad hoc dispatch id, would create a second timing system and is forbidden.

| Channel | When | Delivery |
|---|---|---|
| Immediate rejection | the requested transition cannot proceed | tool result with a stable code and typed details |
| Next-turn nudge | a finished coordinator turn broke a recoverable rule | structured guidance before the next model request |
| Informational anchor | a lifecycle event should orient without rejecting | catalog block or static hint in the right prompt surface |
| Completion banner | asynchronous host work changed state | typed completion item, plus a next-turn signal when it changes what the agent can do |

An inform binding may name a `hint_code` so its static message comes from the pack's `kind: hint` document; `render` stays the delivery identity for queueing and deduplication. A binding whose template carries worker results declares `parts: instruction_then_worker_data`, so that data reaches the model without system authority; a render missing the part boundary is an error.

Post-turn nudges carry decisions that could not reject a finished generation. Tool post-invoke warnings stay on the tool result; everything else enters an acknowledged policy queue, separate from lifecycle kicks, drained on every loop iteration so feedback raised during a tool call reaches the next request without waiting for a user turn. Persistence precedes acknowledgement, every occurrence is kept, and repetition policy belongs to OAR conditions and counters, not the queue. Lifecycle teaching (phase state, progress, roster, closeout) belongs to the informational anchor and current turn frame, not a nudge.

Success is never inferred from a friendly message. The producer states success, failure or a no-op in the result envelope, and the host persists that state before rendering copy. A result that the agent must branch on carries a structured discriminator, not text such as "nothing changed".

## Reachable remedies

Feedback must not tell an agent to call a tool it does not have, approve its own request, write outside its scope or bypass a workflow gate. An unreachable remedy is worse than none: the agent retries it, the schema refuses again, and the pair loops until the turn dies. When no direct remedy exists, the feedback names who must act (the coordinator, the person or a device setting), and the agent returns that dependency.

A rule's copy does not name its own remedies. It binds `paintedwolf.next_steps`, and a sibling next-steps file lists candidate calls. The host resolves each step against the reader's request (frozen offered tools, plan, and native programs), binds the exact call, and binds any loader call a deferred tool needs first. Unreachable steps fall back to an alternative, then a sentence naming who must act, or drop, so copy must read true when empty. Because loading varies by reader, the pack sentence joins the two calls. Underlying calls travel in `next_calls` for replay and reporting. No condition reads the fact, so the catalog cannot change a decision. Load checks enforce that any tool named in bundled copy is the rule's subject, a declared mention, or a next step calling a current tool with declared schema arguments.

A named field is reachable on the same terms as a named tool: each fix branch is conjoined with the receiving tool's accepted field it points at.

When a call names a tool whose schema is absent, the compiled tool plan decides recovery. A deferred tool returns `TOOL_NOT_OFFERED` with a next step that loads its schema; the rejected action is never executed automatically. A name with no loading path gets an unavailable-name explanation listing the tools actually offered, and, when discovery is offered, a prompt to describe the needed capability. Loading changes schema visibility, never access or approval, and this guidance appears only on rejection. Approval, workflow readiness and evidence freshness are advised from their own facts, separately from schema availability.

## Bounded diagnostics

When generic feedback leaves the agent guessing, extend the failing subsystem's typed observations first: the failed operation, the observed constraint or parser state, and the smallest available recovery step. Unknown locations, effects and causes stay unknown, and error prose never selects policy.

`advisory_inline_only` marks an optional warning whose bounded text alone reaches the model, also on replay.

Every producer bounds its own diagnostics (bytes, item counts, nesting, excerpts); the outer projection limit is not a target size. Omissions are counted and marked, never silent, and a durable result reference is preferred over copying arguments or logs into the prompt. Selected values stay complete: a replacement call is never trimmed into a different operation. Repeated delivery is bounded by the recovery allowance or OAR conditions.

Argument failures explain what the caller wrote, such as a member nested at the wrong level or JSON passed as a string. When every finding is repairable and the repaired call validates, the feedback restates it as a replacement; the host never applies a repair itself.

## Command feedback

Command feedback starts from the observed failure and execution state, and offers a next step only when the host can establish that it applies. Parser diagnostics keep their own explanation and source coordinates; typed categories identify incomplete constructs, invalid encoding, unsupported forms and resource limits. A parser rejection applies to one source unit and does not prove that a parent program performed nothing.

Recovery keeps the submitted operation intact. Source diagnostics offer no guessed repairs; examples are labeled as examples, not executable replacements. A missing fact is not a negative observation, a successful status does not disprove a refused effect, and an errno does not identify a repair; unknown remedies omit Fix and Next. Permission failures name the approval boundary; runtime failures keep the native status and stderr. A corrected invocation still crosses normal admission and authorization.

A native operation reached through `command` keeps the actual `command` call and its arguments as the occurrence's tool identity, and publishes the bound operation separately, so one rule can serve the structured call and the native child without impersonating either. Command text and rejection data cannot set that operation. An unsuccessful exit without a typed refusal is not a sandbox event; its exit status, output and stop facts stay in the receipt.

Feedback preserves completed and uncertain effects, work that never started, and child versus model identities; display compaction cannot turn uncertainty into success. A failed program may be replayed whole only when its recorder proves zero execution, and a successful last pipeline stage cannot erase an earlier producer's failure.

Command output reaches the model as printed, split into metadata, stderr and stdout; nothing strips or relabels it, and a JSON object a program prints supplies no host identity.

### Portable Python outside-path advisory

Direct `python` and managed `command` runs emit `PYTHON_PATH_OUTSIDE_FOLDERS` (`tool.post_invoke`, `effect: warn`) when Portable Python refuses post-activation operations outside mounted folders (without a `/` mount). Pre-activation probes and commands without Python emit nothing. Unmatched `stat`/`lstat` return `ENOENT` (recorded except on exact non-root strict ancestors of active mounts so `Path.resolve()` stays quiet; explicit ancestor `stat` is also silent), while open, enumeration, `readlink`, and mutations return `EACCES` and always record.

Facts are bounded before projection: `python_outside_attempts` (saturating 32-bit count across Python runs in the call), `python_outside_paths_display` (screened, quoted, control-escaped display of up to 8 first-seen distinct paths within 128 UTF-8 bytes, or empty when none can be shown; discovery can fill all 8 slots and hide later explicit paths behind the omission marker), `python_outside_withheld` (a refused path over 4096 bytes was withheld from the display), `python_folders_display` (active-first folder variables within 80 UTF-8 bytes, or empty; the pack states the empty cases), and `python_outside_read_route` (`command`, `read`, or `attach`, deriving `python_outside_route_command` and `python_outside_route_read`).

### Published credential references

When Python leaves unresolved references in published files or delivered streams, `credential.reference_publication` reports one aggregate per tool call, including stopped calls. Pipes that consume the reference contribute no stream count. The same place facts remain available at `tool.post_invoke`, so an outside-folder warning and a reference warning can both reach the caller. A policy block replaces the result and its inline warnings.

### Source notes

A command's result can end with one short note about source: the declaration a partial read sits in, where a function that an edit changed or removed is called, or what surrounds the first file read in a folder. [`internal/sourcenav`](../lycaon/internal/sourcenav) selects it, and the pack's `SOURCE_*` policies turn each kind on or off.

- **Recorded facts decide, not speed.** Files, bytes and entries bound the work. A note about calls says when files are still being indexed, and its `@output` list is updated as they are read.
- **A call never waits past its own end.** Its optional parse may finish after it left.
- **The host names only what the agent may read.** The agent's policy covers sibling names and guides. Files under a path rule that denies them, or that would ask first, are left out of counts, lists, sibling names and guides, and the list says that it is not complete. A list made under other path rules can no longer be read.

## Assistant text beside tool calls

A coordinator's text accompanying tool calls is user-facing on a surface that publishes mid-turn text: the host publishes it as an agent note when it passes the [mid-turn audit](grounding.md#mid-turn-notes), and otherwise withholds it and tells the model why. On every other surface and in every worker it is private working context, and the system notice says which applies. The host never classifies the wording, so a provider with no reasoning channel gets the same rule.

The model's text stays on its carrier exactly as written. Withheld text is answered by bounded host feedback in a separate content part, opening `[HOST: MESSAGE WITHHELD FROM USER]`, which never promotes the model's words to host authority. A transport marker the model parrots from history is stripped by exact match before auditing; no sentence is stripped for its wording. A tool result, host feedback part, compaction summary or tool description has one header line naming its origin, and its body follows unchanged.

A coordinator `wait` is blocked while the current request holds unpublished text with no later note (`WAIT_HIDDEN_TEXT`). The repair is bounded: when it is spent, the host publishes one progress note from structured worker state in its own words, or none, and the wait goes ahead.

## Model response repair

One response boundary classifies provider output before persistence or tool execution, using structure only. A JSON action object naming an offered tool at the start of a reply, or a code fence labeled with a reachable tool whose body is that tool's arguments, is a written call. Other fenced examples, prose before a bare envelope, unknown tools and tool names inside values are content. An alternate tool protocol is used only when the request explicitly selects it.

A written call becomes a non-executable observation at the `model.output` occurrence. `TOOL_ACTION_IN_TEXT` asks for the native call through the bounded rejected-draft lifecycle, and the copy names only calls the reader can make: call an offered tool, load a deferred one first, or run a replaced one through `command`. When no turn remains, the turn ends with the host closing; blocked text is never assembled into the answer, and OAR never reparses or executes it. This recovery adds no standing instruction.

A call a provider's parser drops for invalid JSON is typed from the provider's declared [rejection grammar](providers.md#parser-dropped-tool-calls), and `TOOL_CALL_UNPARSED` asks for a resubmission; nothing is reconstructed or executed. Empty and malformed responses (`MODEL_RESPONSE_EMPTY`, `MODEL_RESPONSE_INVALID`) use the already-admitted retry allowance; they add no model turn, leave the stable prefix unchanged, and never parse or copy reasoning.

## Workflow feedback

Progress, review and execution feedback follow the same rules from their own ledgers.

- **Progress.** `update_progress` edits rows by host-minted ids that are never reused, even after a rewind, so a stale id fails as not found instead of hitting a new row. An identical submission reports `unchanged` and does not count as advancement. Acknowledging a settled worker result is recorded in the same transaction as the row edit. Each request has its own plan.
- **Review verdicts.** `submit_verdict` is validated against the call schema the phase offered, so stale fields reject instead of being ignored, and independent failures return together as typed repairs. A refused verdict has no phase-progress effect; repeated equivalent defects pause the phase. The host stores claim statuses and never interprets them.
- **Execution observations.** The coordinator receives a bounded view of rejected and unexecuted calls in the current request, built from invocation receipts. It never infers task completion, executes a retry or asserts current tool availability.
- **Source edits.** A summary or search window locates source but is not an editor read base; a read in an earlier response, or a successful write to the same file, is. A rejected candidate that would break parsing describes the proposed bytes, which were not saved.

## Deduplication and repetition

Immediate rejections are returned for every failed invocation. Lifecycle guidance and banners may deduplicate identical events within their declared window, keyed by codes and typed identities, never rendered prose. A changed target, rule, task, phase or remedy surface is a distinct event. OAR delivery keeps every occurrence's decision; its rules own repetition.

Repetition guards count model responses. Calls submitted together cannot react to one another's feedback, so an identical invocation contributes once per response. When the current request offers a tool that was not loaded before, the host clears that tool's `TOOL_NOT_OFFERED` history; other rejection histories stay, because loading a schema resolves no access, argument or workflow refusal.

## Authoring a feedback path

1. Identify the transition and its lifecycle anchor.
2. Define or reuse a stable code and detail schema.
3. Register an observable fact for OAR only if policy needs it.
4. Add the catalog binding, template and next steps.
5. Render remedies from the recipient's actual surface.
6. Verify immediate and queued delivery, deduplication and persistence.
7. Regenerate the registry with `./task codegen:guidance-registry`. It is generated from the stock packs through the production load path; the pack `policy/` unit is what you author.

Never keep a second copy registry in tests or documentation.

## Invariants

- Agents branch on codes and typed facts, not prose.
- Catalog templates provide explanatory sentences; anchors decide timing.
- Remedies are reachable from the recipient's current surface.
- Success and no-op state are producer facts.
- Diagnostics are bounded per producer, and omissions are counted.
- Deduplication uses structured identity.
- Feedback never teaches a bypass of the enforcing boundary.
