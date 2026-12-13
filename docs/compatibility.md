# Compatibility

Compatibility begins with identifying what persists independently of the code that reads it. Different surfaces need different evolution rules because their failure costs are different. Procedures are in the root `AGENTS.md` "Durable surfaces"; this page states the classes and why each rule holds.

**See also:** [SQL persistence](sql-persistence.md) · [Project overlay](project-overlay.md) · [Host contract](host-contract.md) · [Security](security.md)

## Why surfaces are classified

“Public” and “internal” are not enough. An internal field persisted in a user repository can be stickier than a private HTTP response shipped only between two co-versioned binaries. The relevant question is:

> What independent artifact would an incompatible change strand?

## Stickiness classes

| Class | What persists | Evolution rule |
|---|---|---|
| `durable-db` | local user history and state in the main store | preserve released baselines; apply registered upgrades; refuse unknown shapes unchanged |
| `bundle` | co-versioned Den/host wire and generated DTOs | regenerate all consumers together; retain breaking diffs for release review |
| `user-repo` | committed `.paintedwolf/` overlays and locks, including project model policy | additive first; advance the artifact's format for a breaking interpretation |
| `agent-public` | tool names, structured rejection codes, rule vocabulary, theme ids | never reuse a retired meaning; deprecate with a named successor |
| `device-config` | provider settings, credentials, grants, and device model policy | evolve explicitly without treating database deletion as a reset |
| `ephemeral` | indexes, caches, downloaded bytes, scratch | wipe and rebuild on mismatch |

Classification follows the artifact, not the package. A database row can point to ephemeral content-addressed bytes; the row and the bytes then have different classes. One artifact has one class even when several operations reference it, so its rule does not depend on which caller touched it last.

## Main store (`durable-db`)

The main store persists sessions, messages, workflows, evidence, authorization history, project records, and other facts that users expect to survive an application update.

`schema.sql` is the complete fresh-install target at `SchemaVersion` (`lycaon/internal/db`). Only the revisions [`released-baselines.json`](#schema-changes) lists are upgrade sources.

### Schema changes

`lycaon/internal/db/released-baselines.json` is the only record of which schema revisions are released. It lists exactly the revisions some released build, preview or stable, holds, with each revision's shape and the ID and checksum of the step that reaches it. `./task upgrade:corpus:prepare` adds the current revision when it prepares a release; nothing else adds to the list, and nothing infers a released revision from versions, tags or fixture names.

- **If `SchemaVersion` is listed,** advance it once in `lycaon/internal/db/schema_version_lock.json` and add an adjacent step under `lycaon/internal/db/migrations`.
- **If it is not listed,** change `schema.sql` and the current step directly, then re-seed the candidate fixture: remove `lycaon/testdata/upgrade-corpus/candidate/`, run `./task upgrade:corpus:seed`, and verify it with `./task upgrade:corpus:boot -- candidate`. No store outside development holds an intermediate shape, so intermediate shapes get no step, reader or conversion.

`TestSchemaShapeMatchesItsRecordedIdentity` fails when `schema.sql` differs from its recorded identity and says which case applies. Only steps that reach a listed revision are sealed: registration refuses them unless their ID and checksum match the list.

Revision 5 preserves each session entry’s identity, order, creation time and message attachment when it retires the released resource columns. Rewinds follow `model_outputs.message_id` through the session-message index.

Startup refuses an unknown or newer store into recovery without mutation, before opening a writer, because guessing at a shape risks rewriting history the reader does not understand. Users may skip releases; every intermediate step, its ledger record and the revision stamp commit in one transaction, and the final shape, data invariants and foreign keys must pass before commit. A failure leaves the original intact.

Before any live schema transformation, the application holds the installation lease and durably captures a complete recovery snapshot of the database, retained bodies and backed-up device configuration. Restoring one is explicit and says history returns to the capture point.

Each release records an immutable upgrade corpus whose semantic content must survive upgrade, a second startup and restore elsewhere; the unreleased revision's one editable fixture is `upgrade-corpus/candidate/`. A released table or column is dropped only through a registered rebuild that a released fixture exercises. Commands are in [dev tasks](dev-tasks.md).

Files outside SQL (archive manifests, recovery manifests, worker manifests, committed overlays and device files) have their own format versions and decoder owners. A change to one of them ships its own versioned decoder and staged conversion with a released fixture; an unsupported version is refused without mutation.

Confirmed damage offers recovery actions. Capacity, permission and I/O failures offer retry without suggesting that the user discard or restore intact history. Recovery mechanics are in [SQL persistence](sql-persistence.md).

### Record and blob classes

Durable identity and disposable bytes stay separate when content can be reacquired. A source snapshot's manifest is durable while referenced and its objects are rebuildable; search indexes are projections of authoritative source records. Compaction views are ephemeral prompt projections over retained messages and may be rebuilt on format mismatch without touching the transcript.

Deleting bytes must produce an explainable unavailable state, not make a durable id look as though it never existed.

## Portable command records

Command vocabulary, operation names, limit identifiers and refusal codes are `agent-public`: models and rules name them, so a meaning never changes under a surviving name. Invocation receipts and their wire additions are co-shipped `bundle` wire generated from OpenAPI. Once recorded in invocation history, program, execution and output identities are `durable-db`, and stored receipts keep their recorded values and stay readable. Interpreter state and live handles are ephemeral, so host loss settles a program as interrupted rather than resuming it. Never persist resolved secret values. The owners are `lycaon/internal/toolcontract`, `lycaon/internal/oar/occurrence_facts.go` and the command catalog.

### Portable Python outside-path advisory

`PYTHON_PATH_OUTSIDE_FOLDERS` (`tool.post_invoke`, `effect: warn`, `x-paintedwolf-category: advisory`, `x-paintedwolf-emit: guard:python`) is an additive `agent-public` advisory emitted for both direct `python` and managed `command` invocations whenever Portable Python refuses one or more post-activation filesystem operations against paths outside its mounted folders (never emitted when a slash attachment is mounted or on ordinary commands without Python runs). Its four host occurrence facts are:

- `paintedwolf.python_outside_attempts` (`int`): saturating 32-bit positive count of refused outside-path operations across all Python runs in the tool call (ceiling `2,147,483,647`).
- `paintedwolf.python_outside_paths_display` (`string`): screened, quoted, control-escaped display of up to 8 distinct first-seen refused paths, truncated on valid UTF-8 boundaries with an omission marker within 128 UTF-8 bytes.
- `paintedwolf.python_folders_display` (`string`): usable document folder variables for the invocation with the active folder first, within 80 UTF-8 bytes including any omission marker, or `"its mounted folders"` when none apply.
- `paintedwolf.python_outside_read_route` (`string`): recovery route enum (`"command"` when `command` with native `cat` is offered, `"read"` when `read` is offered, otherwise `"attach"`). OAR projection derives the read-only copy flags `paintedwolf.python_outside_route_command` and `paintedwolf.python_outside_route_read` (`bool`) strictly from this value.

## Layered worker workspaces, checkpoints, and retention

A worker's private changes are published as immutable checkpoints: a change set with its bases, repository state and retention references, published only after the worker's writes are quiesced and flushed, so later writes cannot alter a published result. Checkpoints and the transition journals for publication and promotion are persistent recovery state; startup recovery loads the last fully published checkpoint, and releasing a mount, changing adapters or failing a promotion never deletes the only copy of a worker's result. Runtime mounts (Linux FUSE, macOS loopback NFS), connections, handles and disposable caches are ephemeral and are reconstructed from validated metadata and retained checkpoints. The machine sources are `lycaon/internal/layeredfs` (including its `recovery` package), `lycaon/internal/workspace` and `lycaon/internal/workspacebaseline`.

## Workflow definitions

A run pins its definition by id and version (`durable-db`). Released workflow content changes receive a new workflow version, and the prior version is sealed byte-for-byte under its pack's `archive/<workflow>/<version>/`. A run on a sealed version renders that version's guidance and gate feedback; sealed and retired versions refuse new starts but let existing runs finish. A run whose pinned version the catalog does not define refuses to continue rather than silently switching definitions. See [Workflows](workflows.md#review_loop).

The manifest format is the engine contract, governed by `extension_api`, and grows additively: absent or zero fields keep their prior meaning.

## Bundle wire and generated code

Den and the sidecar ship as one product. `/v1` is their private co-versioned boundary, but every change still moves through one source chain:

```text
docs/openapi/** -> bundled OpenAPI -> generated Den/Go types and operation bindings
```

A deliberate breaking change updates Den in the same release; diffs are retained for release review ([OpenAPI release review](dev-tasks.md#openapi-release-review)). Responses stay additive-friendly because Den ignores unknown properties. Request schemas are closed so an unknown field cannot silently change intent. Do not build multi-version adapters between co-shipped components: they would preserve a mismatch that the shared release already rules out.

The co-shipped `ProjectRoot` wire drops `admitted` and `admission_code`. Files presents every attached folder, and the host decides protected operations using the invocation’s own approval. The generated host and Den DTOs change together.

Co-shipped worker activity and workspace wire changes move together across OpenAPI, Go, and Den:
- **Removed selectors, fields, and tree filter.** `SourceViewFrame.outside_start` is removed in favor of `SourceViewFrame.sections` (covering project, outside-project, and worker sections). The Files tree filter (`SourceTreeIntent.filter`, `SourceTreeFilter`) is removed; the Files tree has no filter input or server-side tree filter. The `worker_id` query selector is removed from `GET /v1/projects/{id}/source` and `/source/raw`; requests still carrying `worker_id` fail with `400 invalid_request` (`details.field: worker_id`) rather than falling back to the project tree. File briefings drop it the same way: `GET /v1/projects/{id}/source/file-briefings` refuses a `worker_id` query parameter with `400 invalid_request`, and `FileBriefingRequest` no longer accepts `worker_id`, so a request body that carries it fails with `400 invalid_json`. A worker briefing names `workspace_key` and `expected_incarnation`, with the session in the `session_id` query parameter on both methods.
- **Worker workspaces and source views.** Paged source views add `include_workers`, `SourceViewFrame.sections`, and worker workspace descriptors and entry change facts (`worker_change`, `renamed_from`, `contains_changes`, `changes_unavailable`). Worker reads use `workspace_key` and `incarnation` through the project read pipeline (always `writable: false`, refusing `include_deleted` with `400 invalid_request` and mutations/editor admission with `403 source_read_only`), with typed error codes `worker_workspace_not_found` (404), `worker_workspace_replaced` (409), `worker_workspace_cleared` (410), `worker_workspace_gone` (410), and `worker_workspace_volume_unavailable` (503). Explicit restore uses `POST /v1/sessions/{id}/worker-workspaces/{workspace_key}/restore` returning `restored`, `incarnation`, `unavailable_files`, and `substituted_files`.
- **Roster, actions, navigation, and view context.** `GET /v1/workers` adds `scope=family` and `parent_worker_name`; worker detail adds `rounds`. `ActionFact` (`kind: worker`) adds `state`. `NavigationReference` adds `workspace_key` and `unavailable_reason` (`workspace_cleared`, `workspace_gone`). Project view reports add `workspace_key` and `incarnation` on `ViewReportPath`, the `preview` facet on `ReplaceProjectViewRequest`, and `worker_files` plus `ViewPath.worker_name` on `ViewContext`.
- **Additive persisted view fields (`durable-db`).** Persisted message navigation metadata (`source_context.view`) adds the optional `worker_files` list of `ViewWorkerFile` and optional `workspace_key` and `worker_name` fields on `ViewPath` (where `root_id` and `path` were already required). Existing stored rows decode unchanged without migration, and published builds ignore the new optional keys.

The Linux launch broker's descriptor-slot layout is co-shipped native `bundle` wire, not persisted state or agent vocabulary. Its optional layout preserves explicitly closed inherited slots across descriptor transport; an omitted layout keeps all supplied slots open. The engine relay and broker move together, with validation and actual-child descriptor invariants covering both sides. No store migration or OpenAPI consumer changes are involved.

The packaged `generation/vulkan-drivers.json` resource is co-shipped internal `bundle` data. Format 1 declares the closure's Mesa ICD paths. The inference host validates the exact shape and prepares process-local NVIDIA driver selection when needed. Its temporary ICD files are ephemeral and remain alive until their reader process exits; they contain no device settings or model state.

Health reports product, store, and schema revisions as distinct facts. Product SemVer does not stand in for the database schema version, and the Den cache revision does not stand in for either.

## User-repository overlays

`.paintedwolf/` content is committed alongside a project and can outlive one local installation. Format numbers express structural interpretation; extension manifest and API ranges express host capability.

Prefer additive fields. A breaking shape needs an explicit discriminator: advance `overlay_format` in `overlay.yaml`, the desired-state format or the lock format rather than guessing from keys. Retain a bounded older reader only where the format contract requires one. Documents with their own version (such as `ignores.yaml` and `source-scope.yaml`) follow the same rule, and an unknown shape is refused without modification.

Project overlays never hold device credentials or grants. `model-policy.yaml` names two artifacts: the device file is `device-config`, and `{project}/.paintedwolf/model-policy.yaml` is `user-repo` content under the primary root's `overlay_format`. Formats are in [project overlay](project-overlay.md).

## Automated release compatibility

Every publication compares against the newest stable release, pinned to its source commit. Activation starts a permanent publication boundary: a failed later step cannot make that version safe to redefine, and drafts, previews and unpublished tags cannot reset the baseline. Published preview database revisions remain upgrade sources.

Retired agent-public names require named successors in [`agent-public-retirements.json`](../schemas/agent-public-retirements.json) and never return. A pack that needs a host fact absent from the baseline must raise its `extension_api` and platform floors. Changed pack or workflow bytes must advance their own release identity.

These checks read structured contracts, never display copy. The release contract test (`lycaon/test/contract/release`) runs on every pull request against the newest stable tag, and a checkout without release tags fails it rather than skipping. Each identity (product, store revision, archive format, pack, workflow) advances only when its own contract changes.

## Extension identities

`extension_api` selects host interpretation and capabilities. A pack's `version`
is its semantic release identity; workflow versions separately pin resumable run
content. Catalog revisions identify captured effective content and configuration.
None substitutes for another. Content changes can move a catalog revision without
changing a pack version, while a version bump alone does not prove compatibility.

## Prompt overrides

Project and site prompt overrides persist independently of the bundled templates, so changing prompt composition must consider their include paths, slots and template variables. A missing dependency fails rendering; the host never silently omits it. The author-facing rules are on the website's prompts SDK page.

### Writer and reader qualification

For a durable artifact, qualify each supported writer against the reader that will reopen its output: keep representative bytes from a published writer and assertions about behavior, and exercise the current writer through publication and a fresh reader. A failed publication must leave recoverable input. When an interpretation changes, document the discriminator and what happens to existing bytes. A document-supplied version selects its grammar; authority always comes from the operation and its current grants.

## Agent-public vocabulary

Structured tool names, `Code:` meanings, rule effects, theme tokens, and other model- or extension-authored ids are contracts because external text or content can name them.

Path addressing is agent-public too. Structured path fields and `cwd` address an attached folder as `@<label>/path`, with `@scratch` and `@output` as host-owned virtual labels no folder may take. Command source and Python address folders through `$name` variables (and `os.environ["name"]` in direct Python) using host paths, treating `@` as a literal inside programs.

Python settlement receipts include the additive publication operation `set_times` (zero written bytes, metadata-only recovery and display) alongside `create`, `write`, `delete`, `move`, and `mkdir`. Historical receipts and submitted-source digests remain readable without remapping against current attachments.

- do not reuse a retired id for a different meaning;
- mark it deprecated and name a successor;
- keep the transition explicit in the defining catalog or schema;
- remove the old path only under the published retirement rule.

Free-form display copy is not agent-public vocabulary. The structured id behind it is.

## Device configuration

Provider credentials, device model policy, extension desired state, grants, update preferences, the host identity key and application state live outside `store.db`. Deleting the database must not erase or reinterpret them, because they describe the device and the person's choices rather than history. A store reset keeps them, and backups exclude credentials and the host identity key, so a backup restored on another machine becomes a new host with the same people. An unreadable identity key stops startup rather than minting a new identity.

Approvals are one grant store for paths, ports, sockets, direct network and hosts. A once-only permit is a grant with scope `once`. Grants stay exact through every format change: a path grant never widens to its folder, a socket grant never widens to its directory, and key and credential paths are granted only by their exact path. A socket grant records the live object it was bound to; when that binding is gone the grant stays visible as unavailable and the next use needs fresh approval. Credentials stay outside backups and diagnostics regardless of format.

Local model activation and trust are device configuration; model payloads are reacquirable, signed content ([providers](providers.md)). Device-only paths, such as worker branch folders on other volumes, never travel in backups.

An unknown format, an incompatible entry or an unknown `approval_posture` stops startup with the file unchanged, and the error names the file and the entry. A posture is never read as the default, which would quietly lower an ask-line someone chose. To recover, make a private copy of the file, correct or remove only the reported entry (for an incompatible secret lease, remove only that grant and approve its next request), and restart. Do not delete the approvals file or the database to recover.

## Ephemeral data

Search and web indexes, source-observation indexes, model and pricing feeds, downloaded extension bodies, browser cache, debug logs, scan scratch, sealed worker branch trees and unclaimed staging can be cleared and rebuilt. A worker tree is rebuildable only once its overlay is sealed; the manifests that rebuild it are source history. Retained attachments, artifacts, tool-result spills and source history are not scratch. Session scratch is clearable working data, not a cache: nothing rebuilds it, so clearing skips chats with work in flight. The local-data API defines the bucket inventory.

Ephemeral does not mean unbounded or invisible. Each cache needs a lifecycle owner, a size and retention policy, a clear operation and an explainable unavailable state.

## Backup & restore

A backup is the durable installation minus what must be reacquired or configured separately: credentials, MCP definitions and OAuth state, extension desired state, live process tokens, caches and code-loading control files. Durable user choices such as approvals, limits and preferences are restored. The manifest records the format, product and schema identity, exact replacement scope and file hashes; a manifest is a claim, and the extracted bytes are validated independently.

Restore never replaces blindly. The host stages and validates the whole archive, including SQLite integrity and retained references, upgrades only the staged copy from a recognized released schema, creates a recovery copy, and applies the snapshot at the next startup. A failed apply is recoverable: recovery offers restore, a recovery snapshot or a fresh start, and keeps the pre-image the transaction displaced. Product version is provenance, not a gate; two builds with one identical shape restore each other's backups. Mechanics are in [SQL persistence](sql-persistence.md).

## Internal code

Internal packages that do not leak into a sticky surface can be reshaped directly: rename and update callers without an alias forwarder, delete dead implementations, and let tests and docs follow the intended design. The moment a shape crosses into the main database, OpenAPI, a project overlay, an extension schema, or agent-public vocabulary, use the matching class above.

## Invariants

- Every persistent artifact has an explicit compatibility class.
- Database baselines and wire synchronization move with their consumers.
- One artifact has one class even when several operations reference it.
- Rebuildable cache identity may outlive its evictable bytes; durable history keeps the bytes it names.
- Version fields keep distinct meanings.
- Breaking evolution is explicit, attributable, and recoverable.
