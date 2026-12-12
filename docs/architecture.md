# Architecture

Painted Wolf Code is a local, host-authoritative agent runtime with a desktop client. The host turns a human request into durable workflow state, bounded tool effects, isolated worker activity, evidence, and a recoverable result; the client renders that state and submits explicit actions.

**See also:** [Projects](projects.md) · [Session](session.md) · [Workflows](workflows.md) · [Coordination](coordination.md) · [Security](security.md) · [Host contract](host-contract.md) · [Docs map](README.md)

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

The Go sidecar (`lycaon/`) owns sessions, workflows, tools, workers, persistence, confinement, approvals, and events; these must stay coherent across windows, retries, and interruption, so one host is the authority. Den (`lycaon-den/`) owns rendering, navigation, and typed requests. Its presentation can be rebuilt from host projections, and it is never a second policy engine: it does not infer workflow, approval, grounding, or tool status from prose, because the host sends the fields needed to render and act.

One sidecar has exclusive authority over one durable fact store, locked before any durable state or background runner opens. The database is not sharded per project, because session, workflow, source, and authorization transitions cross projects inside real transactions. Repository-scale bytes stay out of it: source content lives in content-addressed storage and rebuildable indexes use separate databases ([Source navigation](source-navigation.md)), so growth tracks work done, not repository size.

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

Den and the model may see different representations of one set of facts. A parent row or wake can lag a committed result; it cannot define it.

Persistence combines current heads with immutable facts. It is not full event sourcing, so an old project never replays years of events, and not mutable-row storage, so a retry never overwrites a settled output. Cost stays proportional to the requested window, not total history.

Source history, the logical-file model behind Walk, lives in [Files live layer](files-live.md). Details: [Prompt assembly](prompt-assembly.md) · [SQL persistence](sql-persistence.md) · [Compatibility](compatibility.md).

---

## Recovery and events

Database-only owners use transactions; owners spanning SQLite and the filesystem use a journal with startup recovery; schedulers recover claims and leases. Effects that cannot resume settle as interrupted rather than appearing recovered.

Transactions enqueue events through a durable outbox. Delivery is at-least-once, so events invalidate a projection rather than being the only copy of state, and a reconnect or gap ends in reconciliation.

Startup recovery gates serving on structural state, draining bounded pages of interrupted turns, projections, and worker deliveries without enumerating history. Runners are supervised independently, so one failed loop does not redefine the host's state. Editable documents and their recovery are specified in [Files stage](files-stage.md#editors-and-documents).

---

## Coordination planes

Parallel work uses separate planes (progress, findings, board, Blueprints) because they hold different facts with different lifecycles ([Coordination](coordination.md)). Workers never share a scratch transcript or write tree, and three invariants hold for their workspaces:

- A worker tree is never inside an attached root, or indexing and search would see it and the next worker's copy would include it.
- A worker workspace is a private, rebuildable cache over its last checkpoint; promotion applies a checkpoint to the project in one transaction.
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

A parser may recover syntax its producer was explicitly asked to emit, or rank content for its own retrieval request; it may not promote prose into authority. The bounded cases are declared model wire grammars, reserved action envelopes ([tool feedback](agent-tool-feedback.md#model-response-repair)), standard identifiers (a proposed URL is declared, never observed), search ranking, catalog-declared provider parser rejections ([Providers](providers.md)), and host-stamped presentation metadata. Adapters branch on typed errors and structured fields; error text is diagnostic only.

#### Permission floors

Command safety comes from a `Contained` fact derived from the same `confine.DefaultConfinement` the executor applies ([`lycaon/internal/confine/`](../lycaon/internal/confine/)), never from program-name lists, which are incomplete for every ecosystem nobody named. Write roots derive from OS cache conventions and explicit grants; install and `bin` directories are never roots, because what lands there runs outside the sandbox.

---

## Security boundaries

Locality is not authority: same-user processes, project files, model output, fetched content, and external tool definitions are inputs with different trust. Authentication binds a request to a person, one authorization check admits each operation, and durable facts record the person.

Security composes layers rather than collapsing them: roots and grants define filesystem scope; confinement bounds filesystem, process, and network access, widened by an approved capability for one action; an inherited lineage keeps leftover processes attributable, and the egress broker answers for a connection by that lineage, not a credential; approval decides from structured facts at the effect boundary; detection packs may add an ask but never replace the floor; and evidence plus the authorization ledger record what the host can honestly claim.

Details: [Security](security.md) · [Authorization](authorization.md) · [Project overlay](project-overlay.md#project-trust).

---

## Platform ownership

Platform adapters supply native operating-system effects; shared owners keep authorization, transactions, lifecycle, and recovery. A release-catalog row, a Nix cache target, or a check-only updater does not imply every native effect is supported on that platform.

| Concern | Shared owner | Per-platform adapters | Intentionally unsupported declarations |
|---|---|---|---|
| **Platform identity** | [`host_runtime.go`](../lycaon/internal/platform/host_runtime.go), [`floor.go`](../lycaon/internal/platformfloor/floor.go), [`runtime.ts`](../lycaon-den/src/platform/runtime.ts) | `floor_{darwin,linux,other}.go` | Non-macOS/Linux floor probes no-op in [`floor_other.go`](../lycaon/internal/platformfloor/floor_other.go) |
| **Filesystem effects** | [`fseffect/`](../lycaon/internal/fseffect/), [`atomic_file.rs`](../lycaon-den/src-tauri/src/atomic_file.rs) | `fseffect/*_{unix,darwin,linux,windows}.go` | Non-macOS/Linux: [`exchange_other.go`](../lycaon/internal/fseffect/exchange_other.go), [`hardlink_other.go`](../lycaon/internal/fseffect/hardlink_other.go), [`mkdir_approved_other.go`](../lycaon/internal/fseffect/mkdir_approved_other.go), [`volume_other.go`](../lycaon/internal/fseffect/volume_other.go); Windows ownership/times: [`transaction_windows.go`](../lycaon/internal/fseffect/transaction_windows.go); other OSes: [`access_other.go`](../lycaon/internal/fseffect/access_other.go), [`read_path_other.go`](../lycaon/internal/fseffect/read_path_other.go), [`transaction_other.go`](../lycaon/internal/fseffect/transaction_other.go) |
| **Confinement and default roots** | [`confine.go`](../lycaon/internal/confine/confine.go) (`DefaultConfinement`), [`socketref/`](../lycaon/internal/socketref/) | `boundary_{darwin,linux}.go`, `seatbelt_darwin.go`, [`linuxsandbox/`](../lycaon/internal/confine/linuxsandbox/), `package_cache_roots_{darwin,linux,windows,other}.go`, `reference_{darwin,linux}.go` | Non-macOS/Linux (including Windows) sandbox and socket refs: [`seatbelt_other.go`](../lycaon/internal/confine/seatbelt_other.go), [`boundary_other.go`](../lycaon/internal/confine/boundary_other.go), [`process_platform_other.go`](../lycaon/internal/confine/process_platform_other.go), [`reference_other.go`](../lycaon/internal/socketref/reference_other.go) |
| **Process control** | [`exec/`](../lycaon/internal/exec/) | `guard_{unix,windows}.go`, `pty_{unix,windows}.go`, `reaper_{unix,windows}.go`, `await_exit_{darwin,linux,other}.go` | Windows ConPTY returns `ErrPTYUnsupported` in [`pty_windows.go`](../lycaon/internal/exec/pty_windows.go); Windows reaper no-op in [`reaper_windows.go`](../lycaon/internal/exec/reaper_windows.go); other Unix exit no-op in [`await_exit_other.go`](../lycaon/internal/exec/await_exit_other.go) |
| **Managed job observation** | [`bgprocess/ledger.go`](../lycaon/internal/bgprocess/ledger.go), [`osprocess/`](../lycaon/internal/osprocess/) | `osprocess/{start,boot,session,signal}_{darwin,linux,other}.go`, `osprocess/alive_{unix,windows}.go` | Non-macOS/Linux (including Windows) incarnation, boot, session, and signaling: [`start_other.go`](../lycaon/internal/osprocess/start_other.go), [`boot_other.go`](../lycaon/internal/osprocess/boot_other.go), [`session_other.go`](../lycaon/internal/osprocess/session_other.go), [`signal_other.go`](../lycaon/internal/osprocess/signal_other.go) |
| **Host process inspection** | [`hostprocess/`](../lycaon/internal/hostprocess/), [`lineage/`](../lycaon/internal/lineage/) | `process_{darwin,linux}.go`, `inspect_{darwin,linux}.go`, `socket_{darwin,linux}.go` | Windows, other OSes, and non-cgo macOS return `ErrUnsupported` in [`hostprocess/process_other.go`](../lycaon/internal/hostprocess/process_other.go), [`lineage/inspect_other.go`](../lycaon/internal/lineage/inspect_other.go), [`lineage/socket_other.go`](../lycaon/internal/lineage/socket_other.go) |
| **Portable commands** | [`program_builtins.go`](../lycaon/internal/tools/native/command/program_builtins.go) (`kill`), [`program_process_builtins.go`](../lycaon/internal/tools/native/command/program_process_builtins.go) (`ps`, `pgrep`, `pkill`), [`program_lsof.go`](../lycaon/internal/tools/native/command/program_lsof.go) (`lsof`), [`chmod.go`](../lycaon/internal/tools/native/chmod.go), [`chown.go`](../lycaon/internal/tools/native/chown.go) | `kill` signals session jobs via `jobs.Signal`; `ps`/`pgrep`/`pkill` use `hostprocess`; `lsof` uses `lineage`; `chmod`/`chown` use `fseffect` | `chown.go` refuses before resolution when `chownSupported()` is false; `chmod.go` translates `fseffect.ErrUnsupported` for timestamps; `ps`/`pgrep`/`pkill` and `lsof` inherit `hostprocess` and `lineage` unavailability |
| **Resource limits** | [`evaluate_ulimit.go`](../lycaon/internal/commandprogram/evaluate_ulimit.go), [`program_resource_limits.go`](../lycaon/internal/tools/native/command/program_resource_limits.go), [`process_attributes.go`](../lycaon/internal/confine/process_attributes.go) | `process_attributes_{unix,windows}.go` | Windows declares all `rlimit` resources `LimitUnsupported` / `ErrLimitUnsupported` in [`process_attributes_windows.go`](../lycaon/internal/confine/process_attributes_windows.go) |
| **Desktop: presence** | [`presence.rs`](../lycaon-den/src-tauri/src/presence.rs) | `presence/{macos,windows,linux,unsupported}.rs` | Other OSes return `presence_unavailable` in [`presence/unsupported.rs`](../lycaon-den/src-tauri/src/presence/unsupported.rs) |
| **Desktop: notifications** | [`notifications.rs`](../lycaon-den/src-tauri/src/notifications.rs) | `notifications/{macos,linux,unsupported}.rs`, [`launcher.rs`](../lycaon-den/src-tauri/src/notifications/linux/launcher.rs) | Windows and other OSes return `"unavailable"` for permissions and errors for send/cancel while keeping main-window badges in [`notifications/unsupported.rs`](../lycaon-den/src-tauri/src/notifications/unsupported.rs) |
| **Desktop: windows and drag** | [`workspace_lifecycle.rs`](../lycaon-den/src-tauri/src/windows/workspace_lifecycle.rs), [`item-windows.ts`](../lycaon-den/src/platform/windows/item-windows.ts) | `item_windows/{native_drag,toplevel_drag}.rs`, `linux_{decorations,frame,titlebar,desktop_settings}.rs`, `host_conditions.rs` | Ordinary drag works cross-platform; only cross-window tab transfer is Linux-only in [`item-windows.ts`](../lycaon-den/src/platform/windows/item-windows.ts); host conditions return unsupported outside macOS in [`host_conditions.rs`](../lycaon-den/src-tauri/src/windows/host_conditions.rs) |
| **Desktop: shortcuts** | [`keymap.ts`](../lycaon-den/src/shortcuts/keymap.ts), [`platform.ts`](../lycaon-den/src/shortcuts/platform.ts), [`frame-keymap.ts`](../lycaon-den/src/contributions/frame-keymap.ts), [`e2e/shortcuts.ts`](../lycaon-den/e2e/shortcuts.ts) | Platform modifier and leader tables in [`keymap.ts`](../lycaon-den/src/shortcuts/keymap.ts) | Unrecognized E2E host platforms throw in [`e2e/shortcuts.ts`](../lycaon-den/e2e/shortcuts.ts) |
| **Desktop: clipboard** | [`clipboard/service.rs`](../lycaon-den/src-tauri/src/clipboard/service.rs) | `clipboard/{system,linux,secret_macos,secret_windows,secret_linux}.rs` | Secret clipboard unavailable on other OSes in [`clipboard/system.rs`](../lycaon-den/src-tauri/src/clipboard/system.rs) |
| **Installation and update** | [`installer.rs`](../lycaon-den/src-tauri/src/update_service/installer.rs) ([Updates](operations/updates.md)) | `installer/{macos,linux,unsupported}.rs` | Linux packages are check-only (`CHECK_ONLY = true`, `supported() = false`) in [`installer/linux.rs`](../lycaon-den/src-tauri/src/update_service/installer/linux.rs); Windows and other OSes return `UnsupportedInstallation` in [`installer/unsupported.rs`](../lycaon-den/src-tauri/src/update_service/installer/unsupported.rs) |
| **Release publication** | [`release-platforms.json`](../packaging/release-platforms.json), [`release.yml`](../.github/workflows/release.yml) | Public: `darwin-aarch64`, `linux-x86_64`, `linux-aarch64`; Nix cache: [`release-linux-delivery.yml`](../.github/workflows/release-linux-delivery.yml), [`application.nix`](../packaging/nix/application.nix) (`x86_64-linux`, `aarch64-linux` only) | `windows-x86_64` is a `candidate` catalog row excluded by `select(.publication == "public")` in [`release.yml`](../.github/workflows/release.yml) |
| **Qualification** | [`verification-plan.json`](../scripts/verification-plan.json) ([Test strategy](test-strategy.md)) | Hosted Linux (`ubuntu-24.04`, `ubuntu-24.04-arm`) and macOS (`macos-15`) lanes | No CI or qualification tier runs a Windows runner (`not_run` in [`verification-plan.json`](../scripts/verification-plan.json)) |
