# Package layering

Domain packages in `lycaon/internal/` import **down** the stack. Cycles are prevented by layering and pure leaves, not by minting another one-off `*err` or mirrored-constant package. Hubs never import sideways through each other for shared facts. [`TestImportGraphLayering`](../lycaon/test/contract/host/import_graph_layering_contract_test.go) enforces the forbidden edges; `layeringRules()` in that file is the complete rule set, each with the `why` string it fails with.

**See also:** [Architecture](architecture.md) · [Docs map](README.md)

## Target layers

```text
pkg/api                         # wire DTOs only — no internal/ imports
internal/<policy leaves>        # pure constants/types; import nothing from hubs
internal/db                     # SQL adapter (*sql.DB); no search/session/domain back-imports
internal/<adapters>             # search, project paths, filesystem — may use db; not imported by db
internal/<domain hubs>          # tools, guidance, prompts, toolpolicy, workflow, coordinator/*, …
internal/session                # application orchestration (ports for peers; freeze growth)
internal/app                    # composition root — only place that wires hubs together
internal/api                    # HTTP transport — imported by app (not by domain)
```

Headline: `db` is the true bottom → `search` may use `db` → `session` stays a thin set of ports → `tools`, `guidance`, `prompts` and `coordinator` share a **pure compiled tool-contract leaf** → `api` consumes downward only.

The rules that break most often: `pkg/api` imports nothing from `internal/`; no domain package imports `internal/api` (only `app` does); `internal/db` imports only its storage leaves (`fspath`, `fssync`, `fseffect` and a few others named in the rule); `prompts` never imports the `tools` hub.

## Composition root

[`internal/app`](../lycaon/internal/app/doc.go) is the serve composition root: `Build` wires hub to hub in topical `build_*.go` files. Domain packages never reach into `internal/api` or a peer hub to "just get a type". Services own their state; a composer that binds them does not become a second owner, and nothing receives a whole dependency bundle when it needs one port.

### HTTP route families

[`build_server.go`](../lycaon/internal/app/build_server.go) fills one `api.Dependencies` and calls `api.NewServer`. `NewServer` gives each route family (the `internal/api/*admin`, `*api` and `*view` packages) a `Deps` struct holding only the fields it uses, then drops `Dependencies`. A family never receives the whole `Server`, and nothing injects dependencies later through setters. Route families import the shared helper packages (`httpio`, `requestscope`, `taskgroup`), never `internal/api`. Route tests live with their HTTP contract domains and use feature fixtures from `contractfixture`.

## Leaf-mint policy

Mint a new `internal/foo` leaf **only** when:

1. **Two or more hubs** need the same pure fact, and
2. **neither hub may import the other**, and
3. the fact has **no existing pure authority**.

Prefer expanding an existing pure leaf over inventing a `*err` or `*types` package for one consumer. Never treat a hub (`toolpolicy`, `tools`, `session`, `guidance`, `prompts`) as a leaf to expand. A leaf exists because two sides that may not import each other must agree on one spelling: `fspath` (one canonical path per file, so floors compare files), `hostmarker` (literals the host writes into transcripts and reads back, projected into Den by codegen), `runeclamp` (one elision marker), `tokenest` (one size proxy, because the numbers are compared). Each leaf's package comment says what it holds and who needs it.

## Triangle (tools ↔ guidance ↔ prompts)

Import direction forbids `prompts` → `tools` (it would cycle through `guidance`). Shared policy facts therefore live in pure leaves both sides import:

- [`internal/toolcontract`](../lycaon/internal/toolcontract) holds compiled invocation facts: owner, reversibility, batching, turn order, lifecycle, content mutation, multi-root participation. They are compiled from catalog axes, so the executor groups and orders calls from that generation, not from tool-name conditions.
- `tools/readcaps` and `tools/surveyreceipt` hold read pagination caps and the survey receipt shape.

```mermaid
flowchart TD
    tools["tools (hub)"] --> guidance["guidance"]
    guidance --> prompts["prompts"]
    prompts -.->|"forbidden — would cycle"| tools
    tools --> toolcontract["toolcontract<br/>(pure leaf)"]
    prompts --> toolcontract
    promptloop["coordinator/promptloop"] --> toolcontract
```

`tools` ↔ `conditions` is a second cycle with the same shape and the same resolution: the `tools` hub and the `tool_is_write` rule condition both read `toolcontract.MutatesContent`, and the condition also reads the destination argument a contract declares (`FileChangeWhenArg`). Do not mint another tool classification map under `prompts/`, `tools/` or `toolpolicy`; add a catalog axis and compile it into `toolcontract`.

[`internal/invocation`](../lycaon/internal/invocation) is the durable adapter for the same contract generation: it hashes structured arguments, writes and settles receipts, and projects wire DTOs.

### Catalog-backed domains

[`internal/catalogruntime`](../lycaon/internal/catalogruntime) shares mechanics, not meaning: ordered catalog layers, stable-ID registries, kind factories and stale-while-revalidate snapshots. Each domain (AI providers, pricing sources, web research, scanners, host resources) keeps its own schema, merge policy, authority and cardinality; the kernel never defines "active". Do not add a universal provider interface or a cross-domain capabilities bag.

[`internal/catalogview`](../lycaon/internal/catalogview) builds every registry derived from one effective extension catalog, once per revision. The invariant is direction: a loader package that assembles *into* a view may not import `catalogview`, and a package that consumes a built view may. `internal/contribution` is a pure leaf below both.

### Effect and process doors

Each effect has one door, so its safety checks cannot be forgotten by a caller:

- Every durable file replacement crosses [`internal/fseffect`](../lycaon/internal/fseffect): held directory descriptors under an approved root, symlink components refused for writes, staged replacement, precondition revalidated against the held destination, then rename, directory sync and verification. A write with a `BeforeCommit` exchanges the names of the staged and the old file and looks at what came out, so a save by another program after the comparison goes back to its place and the write returns `ErrPredicateChanged`. A check that looks only at the staged bytes belongs in `ReviewStaged`. Before the staged file exists, a note of its folder, its name and its target is synced to the engine's state folder (`KeepStagedNotes`). The next start settles the notes before anything reads a project (`SettleStaged`): what a stopped write staged is removed, what it moved aside goes back to its name, and if a newer file has that name, it stays and the project names it. Tools treat a staged file as absent (`confine.StagedFileClosed`), and a kept one too if the file it is a version of is protected. A volume without an exchange (HFS+, FAT and exFAT) gets one more look directly before the rename; a save between the two is replaced unseen. A write that promises a new file sets `CreateOnly`, and a taken name returns `os.ErrExist` instead of losing the file there. On a volume with neither exclusive renames nor hard links (FAT and exFAT on macOS) the content is written at the name itself, so a stop or a failure in the middle can leave a partial file. It stays there, because another program may have written to it by then, and the result names it. `MoveToFree` and `RenameToFree` move an entry under the same promise; a move that records the identity of a file refuses there, because only a copy could take the name. The [`durable-writes-go-through-one-door`](../lycaon/test/contract/invariants/forbiddencalls/write_door.go) invariant keeps it the only implementation, with a named exemption table.
- Every subprocess crosses [`internal/exec`](../lycaon/internal/exec) with a mandatory `LaunchPlan`. Agent-controlled launches carry the exact confinement used for the approval. Raw `os/exec` starts are allowed only in the executor and confinement code ([`process-launches-use-the-typed-door`](../lycaon/test/contract/invariants/forbiddencalls/process_launch.go)).
- [`internal/hostprocess`](../lycaon/internal/hostprocess) owns OS process inspection and instance-targeted signals, and imports no tool or session policy.

Platform differences live in declared platform adapters (`confine`, `configlayout`, `descriptors`, `desktoptrash`, `exec`, `fseffect`, `fspath`, `gitcredential`, `hostos`, `hostprocess`, `httpclient`, `lineage`, `nixgeneration`, `osprocess`, `pythonnative`, `socketref`). Each platform declares its facts in its own adapter file, and a fact or capability it lacks is a typed unsupported result. `hostos` declares every platform's file, process and keyboard conventions (executable names, drive-letter conventions and permission bits, argument batch size, shell, shortcut modifier), and `configlayout` every platform's install layout and packaged local generation backend; a platform without a declaration is refused or gets the declared strict case. `hostos` also declares the platform set that catalogs and contributions name. The pinned Git toolchain's per-platform layout is catalog data in `config/gitengine/pin.yaml`, which the Nix package reads and stages through the same fetch script. `app/localmodels`, `browser`, `commandsurface`, `commandprogram`, `extpacks`, `logview`, `portablepython`, `projectroot`, `pythonruntime`, `scan/drivers/library`, `tools/**` and `toolhost` consume those facts and never check `runtime.GOOS`/`GOARCH` or carry platform-constrained files; [`forbidden-calls/command-environment-platform-code-lives-in-adapters`](../lycaon/test/contract/invariants/forbiddencalls/host_subprocess.go) enforces this against the adapter declaration, and `forbidden-calls/runtime-platform-checks-live-in-declared-boundaries` denies `runtime.GOOS`/`GOARCH` checks across all other `internal/` packages by default.

### Native tool-family subpackages

The `internal/tools/native` hub holds the mutating tools and their write pipeline. Self-contained tool families (`survey`, `sourceview`, `terminal`, `page`, `reporting`, `workercontrol`, `jq`, `skills`) live in subpackages that never import `native`. A family extracts only when its shared needs are the `toolkit` primitives or another family's exported API, not the hub's mutation pipeline.

[`tools/native/toolkit`](../lycaon/internal/tools/native/toolkit) holds what every family speaks: bounded argument parsing, the survey response envelope and the path-escape guard. It sits below `native` and imports the `tools` hub on purpose: the reject a family emits for a `..` escape is the hub's structured reject. A helper used by one family stays in that family.

The mutation floor is not a toolkit primitive. It is applied once, in `tools/projectpaths.ResolveWrite`, the resolver every mutating tool crosses: a guard each family opts into is a guard a family can forget. [`tools/native/source_write.go`](../lycaon/internal/tools/native/source_write.go) is the native mutation door; families never call mutating `fseffect` operations directly.

Command operations compose the same way. `toolcontract` holds the immutable operation definitions; `commandprogram` evaluates parsed programs against interfaces its consumers declare, and imports no database, `tools/native`, session or API package. `toolhost` composes the adapters. Holding an interface or recording a result does not make a package a subsystem owner.

## Session subpackages

`internal/session` is the orchestration hub: `Manager`, admission, the turn runner, and the ports its peers implement. State and logic that touch no `Manager` internals live in subpackages (`store`, `stream`, `lifecycle`, `promptassembly`, `checkpoint`, `approvalstate`, the worker completion packages and others). `session` imports each subpackage, never the reverse, and subpackages import one another only downward. Move a symbol only when it is free of `Manager` internals and creates no back-import. Consumer-side ports stay in `session`; implementations go leaf-ward.

Workflow resources reach session execution as narrow named ports, one per domain, bound by the app directly to the owning service. Workflow services never receive the session manager or a whole workflow dependency bundle.

## LLM packages

`internal/llm` is the model service: provider registry, dispatch, curation, fallback and cost attribution. Each provider protocol (`llm/providers/*`) and each shared concern (wire projection, HTTP, retry, auth, failures, compaction) has its own package below it. Provider packages import the support packages and never one another; nothing below `llm` imports `llm`.

## Scan packages

[`internal/scan`](../lycaon/internal/scan/doc.go) owns durable scan admission, assessments, finding history and ledger queries over one store. Subpackages hold everything that does not need that store (finding values, scanner catalog, output parsers, ignores, rules, bundled scanner releases) and do not import `scan`. Execution, cadence, agent scan tools and drivers sit above it and do.
