# Architecture

Painted Wolf Code is a local, host-authoritative agent runtime with a desktop client. The host turns a human request into durable workflow state, bounded tool effects, isolated worker activity, evidence, and a recoverable result; the client renders that state and submits explicit actions.

**See also:** [Projects](projects.md) · [Session](session.md) · [Workflows](workflows.md) · [Coordination](coordination.md) · [Security](security.md) · [Host contract](host-contract.md) · [Host facts reference](generated/host-facts.md) · [Docs map](README.md)

---

## System shape

```mermaid
flowchart LR
    human["Human"] --> den["Den desktop client"]
    den <-->|"typed HTTP actions + SSE state changes"| host["Go sidecar"]
    host --> store["SQLite facts"]
    host --> roots["Project roots + overlays"]
    host --> models["Configured model and research providers"]
    host --> effects["Confined tools, workers, and held resources"]
```

The Go sidecar (`lycaon/`) owns sessions, workflows, tools, workers, persistence, confinement, approvals, and events; these must stay coherent across windows, retries, and interruption, so one host is the authority. Den (`lycaon-den/`) owns rendering, navigation, and typed requests. Its presentation is rebuilt from host projections, and it is never a second policy engine: it does not infer workflow, approval, grounding, or tool status from prose, because the host sends the fields needed to render and act.

One sidecar has exclusive authority over one durable fact store, locked before any durable state or background runner opens. It is not sharded per project, because session, workflow, source, and authorization transitions cross projects inside transactions. Repository-scale bytes stay out of it: source content lives in content-addressed storage and rebuildable indexes use separate databases ([Source navigation](source-navigation.md)), so growth tracks work done, not repository size.

## Core vocabulary

| Term | Meaning |
|------|---------|
| **Host** | One install of the sidecar and its store. |
| **Person** | A human who acts on a host; durable authorship names a person. |
| **Project** | Durable identity for a body of work, with zero or more attached roots. |
| **Root** | A human-attached folder with a stable identity; [protected paths](projects.md#protected-paths-in-attached-folders) stay protected. |
| **Project overlay** | Commit-worthy `.paintedwolf/` configuration: guidance, workflows, rules, Blueprints. |
| **Session** | Durable conversation and execution boundary, owned by the person who started it. |
| **Turn** | One semantic response to an admitted human, host, or worker boundary. |
| **Attempt** | One fenced process claim on a turn or worker job; retry creates another. |
| **Workflow run** | One manifest instance in a session, with its phase, gates, and human controls ([Workflows](workflows.md)). |
| **Coordinator** | The root agent turn that divides work, integrates worker results, and reports. |
| **Worker** | A durable collaborator with a child session and, for write work, a private workspace; each round settles an immutable result. |
| **Tool** | A structured capability with schema, execution policy, subsystem owner, and lifecycle. |
| **Owner** | The single subsystem whose contract determines an invoked operation's outcome. |
| **Receipt** | Durable record of a tool invocation and its settled outcome. |
| **Evidence** | Host-recorded observation tied to a source, tool call, revision, finding, or artifact. |
| **Grounding** | Binding a claim, verdict, or closeout to evidence the host can resolve. |
| **Confinement** | The enforced filesystem, process, and egress boundary applied to an effect. |
| **Projection** | A derived view of facts for the model, Den, search, or another consumer. |

These terms stay separate: a project overlay is not a worker write overlay, and a transcript message is not an authorization fact.

---

## One turn loop

```mermaid
flowchart TD
    request["Human prompt or host wake"] --> admit["Persist submission and session order"]
    admit --> turn["Create or resume semantic turn + fenced attempt"]
    turn --> frame["Compile workflow, tools, policy, project state, and context"]
    frame --> model["Call configured model"]
    model --> choice{"Result"}
    choice -->|"tool calls"| reach["Confirm callable surface and definition"]
    reach --> select["Freeze definition and open receipt"]
    select --> boundary["Validate contract, scope, confinement, and approval"]
    boundary -->|"admitted"| owner["Subsystem owner executes and states typed outcome"]
    boundary -->|"refused"| settle["Runtime settles receipt once"]
    owner --> settle
    settle --> evidence["Publish events and refresh projections"]
    evidence --> frame
    choice -->|"worker task"| worker["Durable child session + isolated overlay"]
    worker --> evidence
    choice -->|"provider output"| output["Settle immutable model output"]
    output --> ground["Resolve citations and completion obligations"]
    ground --> commit["Commit turn result + outbox"]
    commit --> project["Repair transcript, search, and round-starting activity row projections"]
    project --> render["Den hydrates projections"]
```

The loop guarantees four things:

1. **Admission is durable before execution.** Retries do not invent a new order; a process retry is a new attempt under the same turn.
2. **The turn frame is compiled once per iteration.** Prompt, tools, and policy consume one snapshot; an invoked owner still revalidates at its effect boundary.
3. **Invoked operations cross one owner boundary.** The model proposes calls, the host admits or refuses them, and the named owner alone determines the outcome.
4. **Completion is evidence-aware and transaction-authored.** A model response does not erase open gates, failed verification, or pending approvals, and no later projection can reclassify a committed result.

There is no policy-free execution path: root build chat runs the ambient `implement` workflow and workers use bounded envelopes. Host facts such as worker completion may admit a later host turn, never posing as human intent. Each worker call is an ordinary activity row in the transcript, and a worker opens from the **Workers** tab. While any worker runs, the coordinator only reads and reviews ([execution modes](coordination.md#execution-modes)).

---

## Subsystem owners

A subsystem owner is the named Go runtime boundary that authoritatively settles a host operation: a query, a process-local control, a durable mutation, or a job. It revalidates preconditions at the point of effect, performs every effect needed to claim success, states one typed outcome with its evidence, and controls commit and recovery. No caller, projector, or UI may reconstruct a different answer from rows, logs, or prose. This is an authority boundary, not a package shape: an owner may span packages, and helpers participate without becoming co-owners.

### Qualification test

Use `Owner` in Go names only when the operation has an explicit admission point and terminal result, exactly one subsystem can say whether it completed, failed, or remains recoverable, every effect needed for success sits inside that subsystem's boundary, and interruption has one declared meaning. A component that stores a row, holds a lock, computes a projection, or performs one step for another subsystem fails the test.

### Owner, contract, and receipt

The tool runtime freezes a callable definition and opens its receipt, runs the generic boundary (schema, scope, confinement, approval), lets the owner execute, and settles the receipt exactly once, including a refusal, interruption, or [host fault](tools.md#tool-lifecycle). A contract's `owner` is a coarse subsystem identity and its `lifecycle` an honest recovery promise (`lycaon/config/packs/painted-wolf/platform/tools/`). Consumers never parse a result body for success or revision, because bodies may be truncated.

---

## Facts, projections, and caches

| Layer | Role | Examples |
|-------|------|----------|
| **Facts** | What happened and what authority exists | Utterances, attempts, settled outputs, receipts, worker results, evidence, approvals |
| **Ordered references** | Stable session order | Transcript slots ordered by `session_entries`, with typed links on the message |
| **Projections** | A bounded view for one consumer | Model history, Den DTOs, worker round result projections, search results |
| **Caches** | Rebuildable acceleration | Source catalogs and structural analysis, web index, model and pricing feeds |

Den and the model may see different representations of one set of facts. A parent row or wake can lag a committed result, never define it.

Persistence combines current heads with immutable facts: an old project never replays years of events, and a retry never overwrites a settled output. Cost stays proportional to the requested window, not total history.

Source history, the logical-file model behind Walk, lives in [Files live layer](files-live.md). Details: [Prompt assembly](prompt-assembly.md) · [SQL persistence](sql-persistence.md) · [Compatibility](compatibility.md).

### Questions about source

The files are the authority. Two readers answer questions about them, and both report incomplete answers.

- **What is declared where:** ask [`sourcecatalog`](../lycaon/internal/sourcecatalog/). Its `declindex` keeps the declaration inventory and decides whether it is current ([Search](search.md#symbol-leg)).
- **What calls, uses or changed what:** ask a [chat database](chat-databases.md) in SQL. Under [`howl`](../lycaon/internal/howl/), `workspace` decides which database a name means and who can use it, and `shell` runs SQL and decides what commits. [`sourcegraph`](../lycaon/internal/sourcegraph/) decides what a call or reference resolves to and which evidence is missing, from the syntax facts [`sourceparse`](../lycaon/internal/sourceparse/) extracts.

### What a name in source refers to

The [source graph](../lycaon/internal/sourcegraph) answers that question for every reader. Den's go to definition asks it about one place in a file; the code tables of the workspace database ask it about whole folders. Each reader passes its own view of a folder: the person's view holds the files that the person can read, the agent's view those that its session may read, and both hold the unsaved text of open documents.

The graph parses a file once for all readers. The source catalog keeps the parsed files by content under one memory limit, and a view must read a file before it can use the parse. So a right to read never follows from another reader's work.

For one place the graph reads only the files that can decide the name. When the source does not decide it, go to definition lists the declarations with exactly that name, nearest first. The order never decides what a name refers to.

### Host fact contract

Every host observation published to Open Agent Rules or a prompt Reader has a declared signature and a typed binding to its source: a domain catalog property, an event field, a persisted record, or a computation over typed inputs. Surfaces that expose the same observation project the same source. The binding names the event or request that captures the value and how absence is represented. An occurrence's rejection identity, for example, comes from the rejection event; later presentation data may add detail but not change it.

Use the OAR vocabulary and engine declaration for rule signatures and the Reader catalog for template variables and families. Parameterized functions declare argument and result types; each family declares its accepted keys. A binding that varies by lifecycle event selects one unambiguous source per event. Rules evaluate observations available at their anchor; replay reads captured values where the contract fixes them at capture. [Rule fact catalogue](open-agent-rules.md#facts-and-conditions) · [Reader catalog](../lycaon/config/packs/painted-wolf/platform/host/reader-facts.yaml)

A change to a host fact qualifies its complete publication path: exercise the production rule or Reader with controlled source values, including meaningful absent and zero values, change unrelated presentation data independently, and verify that no other session or later event supplies a stale value. The generated reference traces each public declaration to its production binding and known consumers; the build rejects incomplete bindings and stale output. [Compatibility](compatibility.md)

---

## Recovery and events

Database-only owners use transactions; owners spanning SQLite and the filesystem use a journal with startup recovery; schedulers recover claims and leases. Effects that cannot resume settle as interrupted rather than appearing recovered.

Transactions enqueue events through a durable outbox. Delivery is at-least-once, so events invalidate a projection rather than being the only copy of state, and a reconnect or gap ends in reconciliation.

Startup recovery gates serving on structural state, draining bounded pages of interrupted turns, projections, and worker deliveries without enumerating history. Runners are supervised independently, so one failed loop does not redefine host state. Editable documents and their recovery are specified in [Files stage](files-stage.md#editors-and-documents).

---

## Coordination planes

Parallel work uses separate planes (progress, findings, board, Blueprints) for facts with different lifecycles ([Coordination](coordination.md)). Workers never share a scratch transcript or write tree, and three invariants hold for their workspaces:

- A worker tree is never inside an attached root, or indexing and search would see it and the next worker's copy would include it.
- A worker’s [private workspace](coordination.md) can be restored up to its last complete checkpoint. Promotion applies the checkpoint to the project in one transaction.
- Running, held, and unsealed work is never reclaimed.

Placement and retention: [Coordination](coordination.md) · [Compatibility](compatibility.md#layered-worker-workspaces-checkpoints-and-retention) · [Worker result contract](worker-result-contract.md).

---

## Grounding and host authority

The host makes control decisions from structured observations: transcript structure, workflow and worker state, tool identity and rejection codes, roots, confinement facts, explicit approvals, and catalog, OpenAPI, and event-schema fields. Natural-language user, model, and coordinator text is never a host gate. Grounding follows the same rule: a claim is supported by an evidence handle, source coordinate, verification receipt, finding, or artifact, not by the confidence of its sentence.

Details: [Grounding](grounding.md) · [Agent contract](agent-contract.md#host-decisions-use-structured-facts) · [Security](security.md) · [Detection packs](detection-packs.md).

### Host decision constraints

The host never infers intent, grounding, or floor gating from prose with keyword lists, substring matchers, or phrase classifiers; reading back its own markers goes through one vocabulary (`internal/hostmarker`). The contracts under [`lycaon/test/contract/invariants/forbiddencalls/`](../lycaon/test/contract/invariants/forbiddencalls/) enforce each clause below.

#### Typed decisions from a local model

A local decision model is model-tier authority, not a host heuristic. The host asks it typed questions declared in `decisions.yaml` and consumes the answers as facts: which loadable tools join a turn's first model call, how skills rank, and how code reranks. It chooses only among what the surface permits and never touches floors or approval. Guidance is not a learned decision. If the engine is off, late, or faulted, every permitted tool is offered and skills are listed by name. See [Decision engine](decision-engine.md).

#### Protocol and retrieval parsing

A parser may recover syntax its producer was explicitly asked to emit, or rank content for its own retrieval request; it may not promote prose into authority. The bounded cases are declared model wire grammars, reserved action envelopes ([tool feedback](agent-tool-feedback.md#model-response-repair)), standard identifiers (a proposed URL is declared, never observed), search ranking, catalog-declared provider parser rejections ([Providers](providers.md)), and host-stamped presentation metadata. Adapters branch on typed errors and structured fields, never error text.

#### Permission floors

Command safety comes from a `Contained` fact derived from the same `confine.DefaultConfinement` the executor applies ([`lycaon/internal/confine/`](../lycaon/internal/confine/)), never from program-name lists, which are incomplete for every ecosystem nobody named. Write roots derive from OS cache conventions and explicit grants, with toolchain cache variables, opt-outs, and residual state declared in the [toolchain catalog](../lycaon/internal/toolchain/catalog.yaml); install and `bin` directories are never roots, because what lands there runs outside the sandbox. The platform user cache leads the cache conventions because toolchains default there, and a cache variable the person already set to a path under a default write root keeps its value. Residual state is the one program-named root: a toolchain writes it on every run, including its version probe, and no variable moves or disables it, so refusing it would refuse the toolchain. Each entry is a path under the user configuration base with its stated reason, holding per-run counters, not launchers or credentials.

---

## Security boundaries

Locality is not authority: same-user processes, project files, model output, fetched content, and external tool definitions are inputs with different trust. Authentication binds a request to a person, one authorization check admits each operation, and durable facts record the person.

Security composes layers: roots and grants define filesystem scope; confinement bounds filesystem, process, and network access, widened by an approved capability for one action; an inherited lineage keeps leftover processes attributable, and the egress broker answers for a connection by that lineage, not a credential; approval decides from structured facts at the effect boundary; detection packs may add an ask but never replace the floor; and evidence plus the authorization ledger record what the host can honestly claim.

Details: [Security](security.md) · [Authorization](authorization.md) · [Project overlay](project-overlay.md#project-trust).

---

## Platform ownership

Platform adapters supply native OS effects; shared owners keep authorization, transactions, lifecycle, and recovery. An adapter states what its platform can do as a typed fact or unsupported error, so callers never branch on the operating system.

Adapters live beside their owner. Go packages split them by build constraint (`_darwin`, `_linux`, `_unix`, `_windows`, and `_other` for every remaining system); the desktop shell splits them into per-OS Rust modules with an `unsupported` module for the rest. The `_other` and `unsupported` adapters are the intentionally unsupported declarations: they compile and refuse rather than approximate.

A release-catalog row, Nix cache target, or check-only updater does not imply every native effect is supported on that platform. The publication column of [`release-platforms.json`](../packaging/release-platforms.json) decides which platforms ship, and the hosted lanes and `not_run` entries of [`verification-plan.json`](../scripts/verification-plan.json) decide which ones qualify.

| Concern | Shared owner |
|---|---|
| **Platform identity** | [`platform/`](../lycaon/internal/platform/), [`platformfloor/`](../lycaon/internal/platformfloor/), Den [`platform/`](../lycaon-den/src/platform/) |
| **Filesystem effects** | [`fseffect/`](../lycaon/internal/fseffect/), Den [`atomic_file.rs`](../lycaon-den/src-tauri/src/atomic_file.rs) |
| **Confinement and default roots** | [`confine/`](../lycaon/internal/confine/) (`DefaultConfinement`, with [`linuxsandbox/`](../lycaon/internal/confine/linuxsandbox/)), [`socketref/`](../lycaon/internal/socketref/) |
| **Process control** | [`exec/`](../lycaon/internal/exec/) |
| **Managed job observation** | [`bgprocess/`](../lycaon/internal/bgprocess/), [`osprocess/`](../lycaon/internal/osprocess/) |
| **Host process inspection** | [`hostprocess/`](../lycaon/internal/hostprocess/), [`lineage/`](../lycaon/internal/lineage/) |
| **Portable commands** | [`command/`](../lycaon/internal/tools/native/command/) programs and native file tools; they have no adapters and inherit the refusals of the owners they call |
| **Resource limits** | [`commandprogram/`](../lycaon/internal/commandprogram/) evaluates `ulimit`; [`confine/`](../lycaon/internal/confine/) applies process attributes |
| **Desktop effects** (presence, notifications, clipboard, windows and drag) | The Den shell's modules under [`src-tauri/src/`](../lycaon-den/src-tauri/src/) |
| **Desktop shortcuts** | [`shortcuts/`](../lycaon-den/src/shortcuts/) platform tables |
| **Installation and update** | [`update_service/`](../lycaon-den/src-tauri/src/update_service/) ([Updates](operations/updates.md)) |
| **Release publication** | [`release-platforms.json`](../packaging/release-platforms.json) |
| **Qualification** | [`verification-plan.json`](../scripts/verification-plan.json) ([Test strategy](test-strategy.md)) |
