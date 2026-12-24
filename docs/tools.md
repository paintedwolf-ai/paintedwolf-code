# Tools

How the agent's capabilities are shaped, admitted, settled and presented. The model proposes calls; the host validates them, and the subsystem that owns the effect states the outcome.

**See also:** [Architecture](architecture.md#subsystem-owners) · [Coordination](coordination.md) · [Grounding](grounding.md) · [Security](security.md) · [Authorization](authorization.md) · [Agent tool feedback](agent-tool-feedback.md)

**Machine truth:** `native-tools.yaml`, `schemas/`, `operation-schemas/`, `profiles/`, `tool-presentation.yaml` and `command-language-v1/` under [`platform/tools/`](../lycaon/config/packs/painted-wolf/platform/tools/) · generated contracts in `internal/toolcontract`

---

## Model and altitude

`command` is the single entry point for filesystem, search, structural edit, Git, HTTP and process work. Operations such as `read`, `grep`, `find`, `write` and `http_request` bind to their subsystem owners for receipts, approvals and policy, never as callable tool names.

Structured tools exist only where a program cannot carry the host lifecycle (durable leases, a person in the loop or a live resource): workers and overlays, workflow, source history, decisions, managed secrets, browser and terminal sessions, waits, verification, Python, recall, scans and web research.

Prefer the highest-level capability that expresses the action: a domain tool, then a confined MCP tool, then `command`.

### Native catalog

`native-tools.yaml` is the complete source for each tool's identity, schema, subsystem owner, lifecycle, batch policy, evidence kind and profile membership. Extensions, MCP providers and project configuration change the effective catalog, so this page keeps no roster; discovery, surfaces and training exports all read the one roster. Registration fails unless metadata, schema, contract and handler close over one name.

A tool name is agent-public vocabulary ([Compatibility](compatibility.md#agent-public-vocabulary)): a name is never reused for different behavior.

## Path addressing

One rule, keyed to the session's attached folders, resolves every path, so the model, approvals and receipts agree.

- A bare relative path resolves in the session folder.
- Structured path fields, citations, and worker results use `@label/path` (`@output` host-owned) or host paths; `cwd` and Python `script` also accept `$name`.
- Session scratch is written `$scratch/path` everywhere the host gives a path. Path fields, `save_as`, `cwd`, Python `script` and command source all accept it; path fields also read `@scratch`, which command source refuses.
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

## Kept results

A result that a later call cannot get again is kept as a file under `@output`. `fetch_url`, `web_search`, `page_snapshot`, `terminal_snapshot`, `command_output` and every terminal read hand theirs over with `KeepResult`; [`kept_result.go`](../lycaon/internal/coordinator/promptloop/kept_result.go) keeps it. `verify` names the output files that its program has anyway.

- **The last line of the reply names the file** as `output_path: @output/…`, in every tool and also after JSON. A check with output on both streams has one line for each.
- **The reply may be shorter than the file.** Above 8,000 bytes it is a short view: long lists keep both ends, and long texts their beginning and end.
- **A job says how it ended.** The last read of a job has the settled result of its program: status, verdict, failed steps, changed files and output files.
- **The file holds only what the agent may read.** Screening and the policy for tool results see the whole text before the file is made. A result that policy withholds is not kept.
- **Its origin comes first.** Where the text came from is recorded under the file's path before the file appears, in the record that commands use. A reply that names no path was not kept; the cause is logged.
- **Copies keep the origin.** `cp`, `mv`, a redirect, `command` and Python carry it to what they write, also after a restart. A file made from several sources has all of them. For what a Python program writes, that is everything it read.
- **The same text from the same source is one file**, however often it is read.

To change a kept result, copy it into the project or `$scratch` with `cp`.

## Saved results

A tool whose catalog entry declares `save_as` can write its full result to a new file in session scratch. [`internal/scratchexport`](../lycaon/internal/scratchexport/errors.go) owns the write.

- **The reply says what is on disk.** The result is staged, then renamed into place. Until the rename a stop or an error leaves no file; after it the save has happened, and a stop changes neither the file nor the reply.
- **Permission is asked right before the file appears**, also when a save interrupted by an app stop is finished at the next start.
- **A check that could not be made is not a refusal.** When the app cannot read whether the session may write, the reply reports a failed save and the cause is logged. An interrupted save then stays open until a later start gets an answer.
- **Room is what the folder holds.** Every file in scratch counts. A result that can be cut is cut to the room that is left, and deleting files makes room again.
- **Origin stays with the file.** A saved result that came from outside stays marked as such after a restart and after edits. Commands and Python name the same source for it, and only its digest shows that it is unchanged.
- **A saved check still says how it ended.** The reply to `verify` with `save_as` gives the exit code whether the call, its background program or a restart settles it, and the verdict where one was recorded. A check that was stopped has no result: the reply says so and no file appears.
- **A repeated call returns the recorded reply** and does not run the tool again. The registry checks the destination and looks for that reply before any of these tools runs.

## Python

The `python` tool runs a bundled, pinned CPython compiled to WebAssembly (WASI), with a fixed package set from its verified image manifest. No Python install is needed, and the guest has no host subprocesses.

- **A fresh guest per call.** No interpreter state, open file, or secret value survives across calls.
- **Host-spelled mounts.** Admitted project folders, session scratch, and read-only session output mount at their host paths (workers see their branch view); direct Python receives usable folder variables in `os.environ`. Literal `/workspace` and `/tmp` name host paths when admitted, not synthetic storage. Reserved image subtrees (`/usr/local/lib`, `/packages`, `/dev`, `/.pw_http`) are never shadowed; attachments under them use host file tools.
- **Temporary storage.** Writable runs with session scratch mount `$scratch/.tmp` (`TMPDIR`/`TMP`/`TEMP`) as confined, untracked temp shared with `command`. Read-only or scratchless runs get a private per-call temp directory removed on exit.
- **Files cross one boundary.** Reads use a per-call pinned view. Writes and explicit timestamp updates (`set_times`) publish in order through file-edit and metadata doors only on exit 0 without a host stop; conflicts stop publication.
- **Network & effects.** `requests` uses the native HTTP owner (egress approval, screening, secret refs at credential positions; see [Secrets](secrets.md#value-metadata-and-reference)). Read-only surfaces permit code and reads; writes and network refuse.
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

Programs return handles after a bounded foreground wait.

- **Command jobs.** A `running` program continues in order without replay. `command_output` reads retained output from a cursor. `command_stop` requests cancellation of the program and its jobs, limited to host-launched processes. Check `running` separately from `stop_requested`.
- **Held calls.** Only read-only tools under `detach_after_budget` can return `{"running": true, "handle": "held-1", "tool": "<tool>", "waited_ms": 30000}`. Effects settle within their turn. `held_result` reads outcomes. `held_stop` or restart ends the call.
- **Waits and watches.** `wait` parks without occupying a worker slot until a handle, worker, watch match, HTTP status, port or timeout settles it. Programs blocked solely on `sleep` or `wait` share this durable, idempotent lease. Restart interrupts them without replay. `watch` registers alternatives while work continues. Delivered matches earn citable `watch_match#N` receipts. One-shot timers select the earliest alternative. Delays must end before expiry. Local timers use the first repeated minute or first valid minute after a gap. After sleep or restart, agent timers group missed ticks. Standing timers record each miss and consider only the newest instant for catch-up within one period or 24 hours, whichever is shorter.

### Interactive exec (PTY)

`command` with `terminal_capture` runs one process in a sealed PTY and returns its settled screen. Terminal tools hold a PTY for input or several states. New authority requires a new process.

`terminal_read` returns output since the last read. The files under a job's or terminal's `output_path` can be read without moving a cursor; `shell_output_path` is its quoted `command` operand.

While the process runs, secret screening can withhold the last 64 KiB of those files. `command_output`, `terminal_read` and `output_idle` do not wait for it.

## Evidence and provenance

### The open document is the file

A file open in the editor has one text, the one the person sees. Agent reads and native utilities serve the draft; agent writes land in the document and save through the person's save door, with each contributor recorded. Installed programs, Git working-tree forms and terminals read disk, so a launch first saves the person's drafts and reports any it could not. The design is in [Files live](files-live.md).

Tool classes live in `native-tools.yaml`'s `tool_classes`, compiled into `internal/toolcontract` (refusing members without contracts). OAR facts (`tool_is_task`, `tool_is_delegation`, etc.), workflow conditions, guards, execution state and prompt facts all read those generated contracts; `tool_is_state` and `tool_is_handoff` follow the contract owner (`workflow_state` or `handoff`). A tool belongs to a class only through its catalogued contract, so an MCP or other uncatalogued tool belongs to none. File-changing tools are those declaring `file_change`.

### Source provenance

Turn briefs, read receipts, edit rejects and `source_history` report ledger actors (`you`, `agent`, `user`, `external`, `mixed`, `unknown`). A failed lookup or untracked path means no record, never unchanged. `restore_version` writes a retained version forward.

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
