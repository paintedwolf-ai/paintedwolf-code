# Host contract

The host contract defines how Den observes and changes host-managed state without becoming a second workflow, security, or recovery engine.

**See also:** [Architecture](architecture.md#system-shape) · [Den](den.md) · [Session](session.md) · [Compatibility](compatibility.md) · [Security](security.md)

**Machine truth:** modular OpenAPI under `docs/openapi/` (routes, DTOs, `vocab/EventTopic.yaml`, `vocab/ApiErrorCode.yaml`) · event payload schemas under `docs/schemas/events/` · generated Go (`pkg/api`) and Den (`lycaon-den/src/api/types.ts`) wire types · convention checks in `lycaon/test/contract/invariants/specsync/conventions.go`

---

## 1. Thin-client rule

Den handles interaction and presentation; the sidecar is authoritative for consequential state and sends explicit fields to render. The client never infers a workflow phase, tool outcome, approval subject, evidence verdict, project identity, or source revision from transcript text: two engines deciding one fact would disagree, and only the host persists and recovers it. A client that must recognize a host-written marker reads a generated shared vocabulary, never a prose classifier.

The client renders a resource DTO as current host state without merging an older local decision into it, treats a UX projection as presentation-ready truth, lets an event invalidate or patch its declared resource, branches on error codes rather than wording, and returns opaque ids and revisions unchanged with the action they protect. Render caches are disposable and never the only copy of a host fact. A tool call's action card is such a projection: the host attaches an `ActionDescriptor` without storing it, and Den lays out its facts rather than deriving them from output.

---

## 2. Prompt loop sequence

A prompt is admitted (persisted with a stable identity), projected live (coalesced replacement snapshots), and settled (durable message and session state commit). The submission id is also the human transcript-row id and retries reuse it, so the client correlates acceptance, streaming, transcript, and recovery without guessing.

`Session.status = busy` spans the whole visible user turn, including host continuations, waits, and resumable checkpoints; turn-final surfaces wait for idle, published once with its `idle_disposition`.

`status` alone leaves gaps before a turn begins and between turns. `Session.prompt_pending` closes them: it is true while the host holds admitted human direction it will run without further human action. A client that shows activity while either fact holds never shows a session at rest while submitted work waits.

Because events published before admission can arrive after it returns, the sender holds the prompt in flight until it applies a session event newer than `PromptAcceptedResponse.session_revision`, or the request fails.

A token is not a committed message: search, evidence references, and durable patches wait for settlement. A loop-ceiling outcome is partial or blocked, never relabelled as success.

### Session modes and workflow tools

A catalog start replaces the active lineage only through an explicit human action, and workflow choices return the displayed run revision, so a stale action changes nothing. Tool availability is a host projection; Den never adds or hides a workflow tool by name. Modes: [Session](session.md#agent-and-ask-modes).

### Human checkpoints

Den displays a checkpoint's host-authored plan and submits one opaque option id or rejection; it never calculates authority deltas or reinterprets a plan after a newer event. The executor wakes only after authority and the decision commit. Workflow feedback, choices, and rewind keep their own resolvers.

The composer's elevated-access lock and chat unlock render host facts only: Den never classifies grants or infers an unlock from a card it resolved. Their behaviour is owned by [Authorization](authorization.md#scope-discipline) and [Secrets](secrets.md#unlocking-a-chat-and-revealing-a-value).

### Session recovery (rewind)

Rewind restores the boundary before a selected visible human prompt. Den shows the host's preview and submits its plan digest with a stable operation id; a changed plan requires renewed review. The client never removes rows optimistically or writes restored bytes. See [Session](session.md#session-recovery-rewind).

### Source check history

Turn preparation displays recorded check verdicts without starting or joining a source snapshot. The source match remains `unknown` unless an observed invalidation establishes `different_source`. A historical pass cannot satisfy a workflow gate by itself. Authoritative verification independently settles the source and checks the receipt against the current content and root.

---

## 3. EventHub protocol

The event stream carries ordered, scoped notifications with opaque replay cursors. Events are at-least-once: a handler is idempotent or rehydrates authoritative state, and uses resource revisions when applying state that can change concurrently.

Some topics coalesce bursts into their latest value, but never a session lifecycle edge: a status change, a `prompt_pending` change, an idle with its disposition, and a host error are delivered as published, so a turn's `busy` precedes the rows it opens and a quick turn's idle survives the next `busy`.

### Subscribe

On reconnect Den supplies the last cursor it handled successfully, so a failed handler replays the event. A project subscription still receives device-scoped topics, which carry no project key (`ValidatePublishScope` in `lycaon/internal/events/hub.go` is the closed roster), and project registry events, because every window renders the project switcher. A client matches on topic first; filtering on project id silently drops readiness, attention, provider, and settings changes.

### Topics

The closed topic vocabulary is `docs/openapi/vocab/EventTopic.yaml`. A resource event patches when its payload is complete and otherwise refetches; a collection event refreshes the bounded page; live activity is never treated as terminal; readiness recomputes the application projection.

### Heartbeat and reconnect

Heartbeat detects a dead stream without changing product state. Once a window has admitted a workspace, losing reachability keeps it in place; only explicit host or store failures, or an engine the shell stopped restarting ([Supervision](#supervision)), block use. Den follows a visible message on its live stream until the host says it is done: an end without that is an interruption, and the return of the connection starts every open read again. A replay boundary older than retention triggers full reconciliation before live delivery resumes.

### Cache invalidation pattern

```text
host commits state + outbox event
→ event reaches Den at least once
→ Den patches a complete payload or marks the resource stale
→ Den hydrates the authoritative projection
→ render cache replaces the affected slice
```

Events do not authorize speculative client transitions. A run event precedes every transcript row that names it, because the outbox drains in insertion order and one mutation enqueues the run event first; a client never holds a span whose run is absent, though rendering still tolerates one.

### Pagination

Large collections use opaque, generation-bound cursors. The host freezes ordering for a page walk so later inserts neither displace nor duplicate rows; Den never edits cursors or combines pages from different generations. Vocabulary: [§11](#11-api-conventions).

### Paged source views

Retained source views and their presentations are immutable coordinates: neither intent changes nor filesystem observations move an acquired presentation, and reads never trigger discovery, so a client pages and searches on stable ground. Every access rechecks the person, project, workspace, and session; a `client_id` grants nothing. Exact retries never repeat an accepted action. Handles are ephemeral, so a client recreates its presentation from retained intent, and a handle's absence has one vocabulary. Routes, bounds, and answer codes are in `docs/openapi/paths/source-views.yaml` and `docs/openapi/components/schemas/source-views/`; Den's use is in [Files stage](files-stage.md#tree).

---

## 4. Sidecar lifecycle

Managed startup reads a private, versioned stream from the exact child process (`internal/startupprotocol`); `ready` is published only once the listener serves. There is no elapsed-time startup failure: silence is a stalled state with progress and cancellation, because a slow disk is not a broken host.

### Supervision

Each engine launch is a new generation with its own port and bearer. An exit the shell did not request is logged and answered with a bounded run of restarts, then only a person's retry; requested stops advance the generation first, so they are never answered as crashes. Windows follow `engine-state`: they rebind to a new generation, keep the workspace behind a notice while restarting, and show a critical stop once restarts end. States and the restart policy are in `lycaon-den/src-tauri/src/sidecar/supervisor.rs`.

A warming subsystem never becomes a global offline state; a structural recovery failure blocks normal serve.

### Host handshake

`GET /v1/host` is the first authenticated read. A changed `host_id` (derived from the install's key, surviving store resets, never in a backup) means a different host, so the client rehydrates everything; a different contract major version blocks as incompatible; authorship renders relative to the caller; and host paths and native pickers are offered only with the `shared_device` capability. Product and contract versions are separate facts.

---

## 5. Error handling

Every error body is one envelope, the `Error` schema in `docs/openapi/components/schemas/common.yaml`, plus presentation fields the host renders from its [notice catalog](den-notices.md). Clients branch on `code`, never on message text or status alone. Each code declares one status in [`ApiErrorCode.yaml`](openapi/vocab/ApiErrorCode.yaml), from which the responder derives it, so a handler cannot mismatch them. Raw Go error text never reaches a client.

Clients keep input on invalid requests, rehydrate on conflicts, preserve the surface while warming, and retry only operations whose idempotency contract they hold.

A command response comes from its writer transaction; the host never queries after commit to decide success. A delayed transcript, search row, worker round projection, or SSE delivery is projection degradation: reported and repaired, never surfaced as "the worker failed" when its result already committed.

---

## 6. Authentication and local zero-trust

Loopback keeps the API off the LAN; it does not prove caller identity. Protected routes require the device-local bearer token, written with owner-only permissions. The host binds each request to the token's person, authorizes the operation for them, and filters the event stream to what they may observe.

A window or tab is a client (`client_id`); presence and editing leases are per client, authorship per person. UUID obscurity is not authorization: the sidecar validates token, relationships, revisions, and effect policy independently. Binding beyond loopback is not supported.

---

## 7. Evidence file layout

### Agent-visible host spill paths

Host-managed bytes stay readable to tools as jailed relative namespaces, never absolute config paths. The namespaces in `internal/tooloutput` (oversized output, promotion previews, prompt attachments) are the complete agent-visible set; file operations resolve them through the project host-data provider and cannot reach configuration, credentials, or another project. Converting one to a host path grants nothing. Durable references stay relative, so moving the config root or restoring a backup bakes in no absolute path.

### Agent-visible worker-branch paths

Worker result and overlay tools expose overlay ids and root-relative paths, never the absolute worker-branch directory. An absolute engine path never becomes a portable project coordinate.

---

## 8. Extensibility extension points

Extensions contribute declarative units that compile into the same host contract; Den consumes the resolved contribution frame and never imports extension code. Unit schemas: [`/schemas/`](../schemas). Resolution and authority: [Extend](extend.md), [Project overlay](project-overlay.md#project-trust).

---

## 9. Responsive project work

Responsiveness is bounded projections and explicit warming, not duplicated client logic. A cold catalog reports warming or partial, never empty; source-event overflow requests a resync rather than an unbounded queue; and session creation commits only what a first prompt needs, so a slow optional subsystem never holds the first turn open. Document working sets and Den's subscription hygiene are in [Den](den.md) and [Files live](files-live.md).

### Foreground preparation isolation

Optional enrichment (source inventory refresh, project trust refresh, global policy listing, board enrichment, title generation, background compaction, and summarization) never holds the first turn open. Only required foreground preparation—history reads, request budget calculation, scoped policies, and foreground credential screening—gates provider dispatch. Foreground preparation enforces a stall threshold and a no-progress local cancellation ([`prep_guard.go`](../lycaon/internal/observability/prep_guard.go)) driven by real joined work units, so unrelated background progress never resets the stall clock.

### Home starts

A Home launch reserves its project, chat, and first-prompt operation in one row before any filesystem work, and each step commits with its progress, so a repeated request resumes it. The first prompt uses the reserved operation id and is admitted only into its bound chat while the launch is active, so a Stop before admission fences it. A launch never replays into another store or person. Routes: `docs/openapi/paths/home-starts.yaml`.

---

## 10. Command discovery

Startup resolves the login-shell PATH once (headless launchers may set `LYCAON_COMMAND_PATH`; a malformed one fails startup). Discovery, execution, and the toolchain probe share that snapshot, so what the board reports is what a command will find.

---

## 11. API conventions

These rules shape every `/v1` route. The checkable ones have no exemptions and are enforced by [`conventions.go`](../lycaon/test/contract/invariants/specsync/conventions.go), which holds the exact rules.

- **Addressing.** A project-owned resource lives under `/v1/projects/{id}/…`; device resources are top-level collections; `/v1/settings/<area>` holds singleton preference documents. A `project_id` or `session_id` query parameter is a lens, never an address, and a body never carries addressing scope.
- **Shape.** Path segments are plural kebab-case nouns; a state transition is `POST /<collection>/{id}/<verb>`; on/off state is an `enabled` field changed with PATCH. operationIds are lowerCamel `<verb><Noun>` whose CRUD verb matches the method.
- **Methods.** GET has no side effects, except work declared with `x-read-starts-work`. Only a creating POST answers `201`. PUT replaces the whole document. PATCH merges, and `null` is the only reset. DELETE answers `204`, or `202` when removal continues. Releasing an unknown handle succeeds.
- **Closed schemas.** Request objects reject unknown properties; enums are closed.
- **Lists.** A list answers one plural array named for the resource, never a bare array, paged with an opaque `cursor` or `before`/`after` and a bounded `limit`; an out-of-range limit is rejected, never clamped. No other paging vocabulary exists, and a cut answer sets `truncated: true`.
- **Fields.** snake_case; instants are `*_at`, durations `*_ms`, money `*_nano_usd`; one identity has one name.
- **Errors.** One envelope and one status per code ([§5](#5-error-handling)).
