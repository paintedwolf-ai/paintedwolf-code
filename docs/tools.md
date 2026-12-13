# Tools

How the agent's capabilities are shaped, admitted, settled and presented. The model proposes calls; the host validates them, and the subsystem that owns the effect states the outcome.

**See also:** [Architecture](architecture.md#subsystem-owners) · [Coordination](coordination.md) · [Grounding](grounding.md) · [Security](security.md) · [Authorization](authorization.md) · [Agent tool feedback](agent-tool-feedback.md)

**Machine truth:** `native-tools.yaml`, `schemas/`, `operation-schemas/`, `profiles/`, `tool-presentation.yaml` and `command-language-v1/` under [`platform/tools/`](../lycaon/config/packs/painted-wolf/platform/tools/) · generated contracts in `internal/toolcontract`

---

## Model and altitude

`command` is the one entry point for filesystem work, search, structural edits, Git, HTTP and process inspection. A program reaches operations such as `read`, `grep`, `find`, `edit`, `write`, `jq_edit`, `http_request` and the process operations; each binds to the subsystem that owns that effect. They appear in receipts, approvals and policy, but an operation identity is never a callable tool name.

Structured tools exist only where a program cannot carry the host lifecycle: workers and overlays, workflow, source history, decisions put to the person, managed secrets, browser and terminal sessions, waits, verification, Python, recall, scans, web research, and `summarize`, `survey_repo` and `code_rewrite`. One entry point means one admission path, one receipt shape and one set of guards; a structured tool earns its place with a durable lease, a person in the loop or a live resource.

The preferred call is the highest-level capability that completely expresses the action: a domain tool, then a confined MCP tool, then a `command` program that composes native utilities and confined external processes.

### Native catalog

`native-tools.yaml` is the complete source for each tool's identity, schema, subsystem owner, lifecycle, batch policy, evidence kind and profile membership. Extensions, MCP providers and project configuration change the effective catalog, so this page keeps no roster; discovery, surfaces and training exports all read the one roster. Registration fails unless metadata, schema, contract and handler close over one name.

A tool name is agent-public vocabulary ([Compatibility](compatibility.md#agent-public-vocabulary)): a name is never reused for different behavior.

## Path addressing

One rule, keyed to the session's attached folders, resolves every path, so the model, approvals and receipts agree.

- A bare relative path resolves in the session folder.
- Structured path fields, citations, and worker results use `@label/path` (`@scratch`, `@output` host-owned) or host paths; `cwd` and Python `script` also accept `$name`.
- Command source uses `$name` variables; direct Python uses `os.environ["name"]`. Both treat `@` as literal text.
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

### Portable command language version 1

[`command-language-v1/`](../lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/) defines the syntax subset, each utility's grammar, effect modes and limits, and the disposition of every stock operation. `./task codegen:tool-command-equivalence` compiles it into the generated `toolcontract` catalog that help, parsing and admission read. Catalog facts carry no authority. The evaluator is [`internal/commandprogram`](../lycaon/internal/commandprogram/doc.go).

### HTTP actions

HTTP runs as `curl` in a program, served by the native HTTP owner that every first-party HTTP operation shares: pinned-hop transport, egress approval, loopback and socket authority, and the outbound-secret boundary. TLS verification has no off switch, HTTP is never replayed, and an unsupported flag refuses rather than reaching an installed curl. `wait` handles readiness checks so an agent does not build polling loops.

### Web research sources

`web_search` and `fetch_url` read documents; downloads are `curl`. Providers, endpoints and enablement live in [`web-research-providers.yaml`](../lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml). Results are untrusted content, marked as data before they reach the model; outbound destination and secret policy still apply ([Privacy](privacy.md)).

## Python

The `python` tool runs a bundled, pinned CPython compiled to WebAssembly (WASI), with a fixed package set from its verified image manifest. No Python install is needed, and the guest has no host subprocesses.

- **A fresh guest per call.** No interpreter state, open file, or secret value survives across calls.
- **Host-spelled mounts.** Admitted project folders, session scratch, and read-only session output mount at their host paths (workers see their branch view); direct Python receives usable folder variables in `os.environ`. Literal `/workspace` and `/tmp` name host paths when admitted, not synthetic storage. Reserved image subtrees (`/usr/local/lib`, `/packages`, `/dev`, `/.pw_http`) are never shadowed; attachments under them use host file tools.
- **Temporary storage.** Writable runs with session scratch mount `$scratch/.tmp` (`TMPDIR`/`TMP`/`TEMP`) as confined, untracked temp shared with `command`. Read-only or scratchless runs get a private per-call temp directory removed on exit.
- **Files cross one boundary.** Reads use a per-call pinned view. Writes and explicit timestamp updates (`set_times`) publish in order through file-edit and metadata doors only on exit 0 without a host stop; conflicts stop publication.
- **Network & effects.** `requests` uses the native HTTP owner (egress approval, screening, secret refs at credential positions). Read-only surfaces permit code and reads; writes and network refuse.
- **Receipts & preview.** The host executes the resolved script target separately while the ledger hashes submitted `script` spelling before screening it for display, records root-qualified preview directories, and preserves historical receipt readability.

Migration examples:

| Need | Spelling |
|---|---|
| Current directory | `Path.cwd() / "report.json"` |
| Another folder (direct Python) | `Path(os.environ["api"]) / "input.json"` |
| Tracked scratch / temp | `Path(os.environ["scratch"]) / "out.json"` / `tempfile.TemporaryDirectory()` |
| Structured `cwd` + `script` | `cwd: "$api/tests"`, `script: "check.py"` |
| Image package asset | `/packages/fonts/DejaVuSans.ttf` |

Each call leaves a durable, screened receipt (reads, changes, conflicts, refusals, network, exit, stop); activity rows title from `purpose` and show host-fact outcomes.

## Tool lifecycle

Dispatch selects one definition, freezes it with the arguments, and opens a receipt before any check. An admitted call crosses one [subsystem-owner boundary](architecture.md#subsystem-owners) and settles once: completed, rejected, failed, or interrupted. An unoffered name opens no receipt; once selected, every path settles it.

If the ledger refuses settlement, the receipt fails with `INVOCATION_SETTLEMENT_REFUSED`, remaining calls settle as not run, and the turn ends with `host_fault`.

Result prose is presentation; outcomes, codes, handles, verdicts, and evidence ride typed fields. Den builds action cards from typed facts (`tool-presentation.yaml`).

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

Choose by dependency:

- **First-party Go operation** via `command` when it reads, writes, or runs within ordinary boundaries.
- **Structured tool with a subsystem owner** only for host lifecycle (database state, journals, live resources, or a person in the loop).
- **Confined MCP server** for external logic; the host confines it, advertises `roots` at launch, and applies caps, shaping, and the code bridge per call (remote servers get the per-call part). See the website's SDK MCP page.

Every tool except the worker tools declares a label in `tool-presentation.yaml`. A coordination tool that reaches the coordinator also declares `chat_item`: `note` when the sender keeps working, `question` when it stops until answered. The spawn roster and each worker's assignment list such tools from that field, so a new one needs only its catalog entry.

### Safe-command envelope

Every bounded capability shares one envelope in [`internal/tools/safecmd`](../lycaon/internal/tools/safecmd/safecmd.go): confinement, path resolution, caps, result shaping, structured rejects and gating. An operation whose only dependencies are the boundary and read roots must use it, and `forbidden-calls/envelope-only-tools-use-safecmd` enforces that. An operation that touches worker coordination, file-edit recording, the session ledger or the process registry is host-coupled and takes that wiring from its owner.

- Choose `projectpaths.ResolveRead`, `ResolveWrite` or `ResolveGitStage` by the effect on the source. Mutations go through the write door after review; never hold a destination lock while awaiting a person.
- Caps are shipping constants. Change one as a deliberate product decision, never to make a call fit.
- Return a machine code with typed data, and add `policy/<CODE>.yaml` for each. The host never infers a code from prose; an MCP error's declared `code` becomes `mcp_error_code`, and an undeclared one gets the generic contract.
- Metadata is catalog data: the schema, the `native-tools.yaml` entry, command forms in `command-language-v1/`, profile and surface membership, and presentation. Run `./task codegen:native-tool-contracts` and its drift check.
- The host never redirects a program to a structured tool.
