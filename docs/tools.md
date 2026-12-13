# Tools

How the agent's capabilities are shaped, admitted, settled and presented. The model proposes calls; the host validates them, and the subsystem that owns the effect states the outcome.

**See also:** [Architecture](architecture.md#subsystem-owners) · [Coordination](coordination.md) · [Grounding](grounding.md) · [Security](security.md) · [Authorization](authorization.md) · [Agent tool feedback](agent-tool-feedback.md)

**Machine truth:** `native-tools.yaml`, `schemas/`, `operation-schemas/`, `profiles/`, `tool-presentation.yaml` and `command-language-v1/` under [`platform/tools/`](../lycaon/config/packs/painted-wolf/platform/tools/) · generated contracts in `internal/toolcontract`

---

## Model and altitude

`command` is the one entry point for filesystem work, search, structural edits, Git, HTTP and process inspection. A program reaches operations such as `read`, `grep`, `find`, `edit`, `write`, `jq_edit`, `http_request` and the process operations; each binds to the subsystem that owns that effect. They appear in receipts, approvals and policy, but an operation identity is never a callable tool name.

Structured tools exist only where a program cannot carry the host lifecycle: workers and overlays, workflow, source history, decisions put to the person, managed secrets, browser and terminal sessions, waits, verification, recall, scans, web research, and `summarize`, `survey_repo` and `code_rewrite`. One entry point means one admission path, one receipt shape and one set of guards; a structured tool earns its place with a durable lease, a person in the loop or a live resource.

The preferred call is the highest-level capability that completely expresses the action: a domain tool, then a confined MCP tool, then a `command` program that composes native utilities and confined external processes.

### Native catalog

`native-tools.yaml` is the complete source for each tool's identity, schema, subsystem owner, lifecycle, batch policy, evidence kind and profile membership. Extensions, MCP providers and project configuration change the effective catalog, so this page keeps no roster; discovery, surfaces and training exports all read the one roster. Registration fails unless metadata, schema, contract and handler close over one name.

A tool name is agent-public vocabulary ([Compatibility](compatibility.md#agent-public-vocabulary)): a name is never reused for different behavior.

## Path addressing

One rule, keyed to the session's attached folders, resolves every path, so the model, approvals and receipts agree.

- A bare relative path resolves in the session folder.
- In command source, Python `cwd` and `script`, an attached folder is a shell variable: `"$api/go.mod"`. `@` in command source is literal text.
- In structured path fields, citations and worker results, a folder is named by its label: `@api/go.mod`.
- `$scratch` and `$output` (`@scratch`, `@output` in fields) are host-owned: the chat's scratch folder and retained output. No attached folder may take those names.
- Absolute paths are accepted; prompts never print them.

Git pathspecs stay repository-relative because they name index entries and revisions ([Git](git.md)). Neither expansion nor a label grants anything: scope is checked again where the effect occurs ([path grants](authorization.md#path-grants)), and a schema, prompt or earlier classification never authorizes a later write. A folder that was removed or renamed refuses with the current list ([Projects](projects.md)).

## Command programs

A `command` call is an ordinary bash program (pipes, loops, functions, substitutions, redirects, background jobs) with no shell behind it. Catalogued utilities run as native operations; other programs launch under confinement, and `external --` selects an installed program where a native form exists. An unsupported form refuses with a typed code; it never falls back to an installed binary or a shell.

- **Each reached statement is admitted when it is reached**, by the owner of its effect, with its own approval and receipt. An outer permit admits nothing on its behalf.
- **Programs are not transactions.** A refusal or failure stops what follows; earlier effects remain and the result says which completed. Ordinary non-zero status stays handleable; a host stop cannot be masked by `exit 0`.
- **Stages receive exact bytes.** Secret screening runs when output is delivered to the model or retained for the transcript, never on bytes passed to another stage or written to a file.
- **Opaque references are frozen before review.** Secret and socket references stay references through approval; only the executing owner receives resolved values.
- **Writes are staged, then published.** Overwrite, append and in-place edits capture the target's revision, stage complete output and publish through the write door. A target that changed meanwhile refuses with `COMMAND_REVISION_CONFLICT`; nothing reruns.
- **No state carries between calls.** Each call starts from its `cwd` and environment; a `cd` or `export` ends with the program.

### Portable command language version 2

[`command-language-v1/`](../lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/) defines version 2 of the syntax subset, each utility's grammar (including bare `python` and `python3` stage routing), effect modes and limits, and the disposition of every stock operation. `./task codegen:tool-command-equivalence` compiles it into the generated `toolcontract` catalog that help, parsing and admission read. Catalog facts carry no authority. The evaluator is [`internal/commandprogram`](../lycaon/internal/commandprogram/doc.go). Stored receipts and in-flight authorizations bind to the language version and catalog digest that admitted them; version 1 records are preserved as recorded and never reinterpreted under version 2 bundled Python dispatch.

### HTTP actions

HTTP runs as `curl` in a program, served by the native HTTP owner that every first-party HTTP operation shares: pinned-hop transport, egress approval, loopback and socket authority, and the outbound-secret boundary. TLS verification has no off switch, HTTP is never replayed, and an unsupported flag refuses rather than reaching an installed curl. `wait` handles readiness checks so an agent does not build polling loops.

### Web research sources

`web_search` and `fetch_url` read documents; downloads are `curl`. Providers, endpoints and enablement live in [`web-research-providers.yaml`](../lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml). Results are untrusted content, marked as data before they reach the model; outbound destination and secret policy still apply ([Privacy](privacy.md)).

## Python

Bare `python` and `python3` stages inside `command` and `verify` select their runtime automatically: an active virtual environment wins first; otherwise inline `-c`, stdin, here-documents and session-scratch scripts run in the bundled, pinned CPython compiled to WebAssembly (WASI), while workspace scripts and `-m` modules use the normal PATH interpreter. Explicit interpreter paths, project runners and shebangs keep installed process semantics. Set `python_runtime=bundled` or `python_runtime=path` to pin a program frame, or `external -- python3` to select PATH for one stage.

- **A fresh guest per stage.** No interpreter state, open file or secret value survives into the next stage, so a receipt accounts for everything its stage could touch and a failed stage leaves nothing behind.
- **Files cross one boundary.** Reads come through a per-stage workspace view, pinned at the revision the stage first saw. Writes stay in that view and are published, in order, through the ordinary file-edit path only when the stage exits 0 with no host stop; otherwise nothing is published. A file changed outside the stage stops publication there as a conflict. Published edits appear in **Files edited** and source history like any agent edit.
- **Network goes through the native HTTP owner.** `requests` calls receive the same egress approval and screening as `curl`. A managed secret is a reference in `os.environ`, resolved only at credential positions in those requests ([Secrets](secrets.md#value-metadata-and-reference)).
- **The surface's effects apply.** In a read-only turn Python can run code and read permitted files; writes and network refuse.

Each stage leaves a durable, screened receipt linked to its parent `command` or `verify` invocation: requested selection, resolved runtime, files read and changed, conflicts, refusals, network requests, exit and stop.

### Saved recipes, overlays and external clients

- **Saved `verify.yaml` recipes:** An unmarked declared recipe resolves to `path` (including verbatim submission to `verify`), preserving installed-Python behavior for existing projects. Newly saved recipes record `python_runtime` explicitly (default `auto`). Set `python_runtime: path` to pin installed PATH execution.
- **Blueprints, project overlays and external clients:** Bash source that depends on an installed host Python for inline `-c`, stdin or scratch scripts should set `python_runtime=path` on the call or prefix the stage with `external -- python3`.
- **Historical receipts and pending authorizations:** Receipts from version 1 retain their recorded language version, owner and output identities, and in-flight authorizations remain bound to the catalog version and digest that admitted them.

## Tool lifecycle

Dispatch selects one complete definition, freezes it with the arguments and opens a receipt before any check. An admitted call crosses exactly one [subsystem-owner boundary](architecture.md#subsystem-owners), and the receipt settles exactly once: completed, rejected, failed or interrupted. An unknown or unoffered name selects nothing and opens no receipt; once a definition is selected, every path settles it, including a refusal before the owner runs.

A settlement the ledger refuses is a host fault: the receipt fails with `INVOCATION_SETTLEMENT_REFUSED`, the batch's remaining calls settle as not run, and the turn ends with the `host_fault` notice. No call is left without a result.

Result prose is presentation. Outcomes, codes, handles, verdicts and evidence ride typed fields, so compaction or truncation cannot change their meaning. Den builds each action card from typed facts and never reads output text; `tool-presentation.yaml` declares labels and headlines.

## Surfaces and turn plan

A profile declares what an agent role may request: tools, filesystem scope, `command_effects` (`read_only`, `mutation`, `external_exec`, `network_egress`) and budgets. Coordinator surfaces and session posture narrow it further. The profile answers what may be requested; the effect boundary still decides each effect.

Each model call compiles one typed tool plan from the surface, profile, attached folders, live resources, activations and MCP definitions. The provider's schemas, invocation reachability and `request_tools` all read that plan. A surface's `floor` is offered on every call; `loadable` tools join when the turn decision predicts them, `request_tools` asks for them or the chat used them. A call to a tool not offered receives `TOOL_NOT_OFFERED` without running, so the model can load it. A surface that fails to compile is closed, never unrestricted.

Calls in one response run together only as their `batch_policy` allows: `serial` for anything that mutates, spawns or holds a resource; `shared` for different bounded reads; `same_tool` for calls to one name. Each keeps its own receipt.

## Long-running work

No one can predict how long a program or repository walk takes, and neither may hold the coordinator. Each gets a bounded foreground wait, then a handle.

- **Command jobs.** A program that has not settled after its foreground wait returns `running` with a handle and keeps running in order; nothing starts early or is replayed. `command_output` reads retained output and `command_stop` stops the program and its jobs. A stop is a request, not proof: `stop_requested` is reported apart from `running`. The host stops only processes it launched.
- **Held calls.** Read-only tools listed under `detach_after_budget` (`summarize`, `survey_repo`) return `{"running": true, "handle": "held-1", "tool": "summarize", "waited_ms": 30000}` when they outlive the wait. `held_result` reads the outcome and `held_stop` cancels. Only read-only tools may be held, because an effect must settle in the turn that recorded it; a restart ends a held call.
- **Waits and watches.** `wait` parks the agent without holding a worker slot until a named handle, worker, watch match, HTTP status or port settles it, or its backstop expires. A program blocked only on `sleep` or `wait` parks on the same durable lease, delivered idempotently; after a restart the program settles as interrupted, never replayed. `watch` registers alternatives while work continues; each delivered match mints a citable `watch_match#N` receipt.

### Interactive exec (PTY)

`command` with `terminal_capture` runs one process in a sealed PTY and returns its settled screen, so the approval and the evidence describe the same action. Terminal tools hold a PTY when input or several states matter. Authority is frozen when the process starts; a later need opens a new process.

## Evidence and provenance

### The open document is the file

A file open in the editor has one text, the one the person sees. Agent reads and native utilities serve the draft; agent writes land in the document and save through the person's save door, with each contributor recorded. Installed programs, Git working-tree forms and terminals read disk, so a launch first saves the person's drafts and reports any it could not. The design is in [Files live](files-live.md).

### Source provenance

The source ledger records every project change with its actor, read through one closed vocabulary: `you`, `agent`, `user`, `external`, `mixed`, `unknown`. Turn briefs, read receipts, edit rejects and `source_history` all state ledger facts. **Absence is unknown, never safe:** a failed lookup or an untracked path is stated as no record, never as unchanged. `restore_version` reverts a file to any retained version as a forward write.

### Recall

`recall` returns what a session and its worker legs already observed, as bounded, citable records ([Search](search.md#recall)). Scope derives from session topology, never from the agent's claim: a worker sees its own leg, and a root session may widen to the project. A partial result never proves absence.

### Worker scope coordination

`task` starts a named worker with a bounded brief; workers reacquire source through tools rather than inheriting a transcript. Task paths are guidance and never widen or narrow a boundary. While any worker runs, the coordinator only reads and reviews ([Coordination](coordination.md#execution-modes)).

### Promotion

Promotion checks current evidence, conflicts and the syntax health of the prepared bytes, then lands the overlay atomically. What a model sees of a worker's changes is a bounded summary; the overlay manifest stays the complete record, and a spill manifest lists anything the summary omits ([Changed paths](worker-result-contract.md#changed-paths)). A `path` naming a folder selects everything below it, to preview or to drop. Dropped paths report `dropped`, and the project keeps what it had. `shelve_overlay` keeps a result unlanded with a reason; `reject_overlay` discards it.

### Scan visibility (host inject)

The host projects scan summary and freshness into the board and workflow. Findings stay behind the scan tools, so the prompt never grows with the repository ([Scan findings](scan-findings.md)).

## Authority declared up front

### Capability request

Some authority cannot be inferred from a program: an outside write root, a listener, a direct IP route, a named socket, process control, the OS credential store or host execution. The call declares it in `capability_request` before anything starts. Declaring is not receiving: the host checks what the surface can provide, asks where needed and compiles the result into the boundary. A reusable grant matches typed facts, never similar prose or program names ([Authorization](authorization.md)).

### Managed secret references

Secret tools return references, never values, and in a program each managed secret is an unexported variable holding its reference. The value is substituted only at declared credential positions, for the services shown on the card ([Secrets](secrets.md)).

## Invariants

- Every dimension is bounded, and truncation is stated.
- The host decides from typed facts, never from output prose.
- A name, code or vocabulary term keeps its meaning; nothing is silently reused.

## Adding a tool

Choose the path by the operation's dependencies:

- **A first-party Go operation**, reached through `command` and admitted by its owner, when it reads, writes or runs within ordinary boundaries.
- **A structured tool with a subsystem owner** only when it needs host lifecycle: database state, journals, a live resource, a person in the loop. Do not hide those dependencies behind a generic command.
- **A confined MCP server** for external or arbitrary logic. The host confines it and advertises `roots` at launch, and applies caps, shaping and the code bridge on every call; a remote server gets the per-call part. The author checklist is on the website's SDK MCP page.

Every tool except the worker tools declares a label in `tool-presentation.yaml`. A coordination tool that reaches the coordinator also declares `chat_item`: `note` when the sender keeps working, `question` when it stops until answered. The spawn roster and each worker's assignment list such tools from that field, so a new one needs only its catalog entry.

### Safe-command envelope

Every bounded capability shares one envelope in [`internal/tools/safecmd`](../lycaon/internal/tools/safecmd/safecmd.go): confinement, path resolution, caps, result shaping, structured rejects and gating. An operation whose only dependencies are the boundary and read roots must use it, and `forbidden-calls/envelope-only-tools-use-safecmd` enforces that. An operation that touches worker coordination, file-edit recording, the session ledger or the process registry is host-coupled and takes that wiring from its owner.

- Choose `projectpaths.ResolveRead`, `ResolveWrite` or `ResolveGitStage` by the effect on the source. Mutations go through the write door after review; never hold a destination lock while awaiting a person.
- Caps are shipping constants. Change one as a deliberate product decision, never to make a call fit.
- Return a machine code with typed data, and add `policy/<CODE>.yaml` for each. The host never infers a code from prose; an MCP error's declared `code` becomes `mcp_error_code`, and an undeclared one gets the generic contract.
- Metadata is catalog data: the schema, the `native-tools.yaml` entry, command forms in `command-language-v1/`, profile and surface membership, and presentation. Run `./task codegen:native-tool-contracts` and its drift check.
- The host never redirects a program to a structured tool.
