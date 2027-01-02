# Compatibility

Compatibility begins with identifying what persists independently of the code that reads it. Surfaces need different evolution rules because their failure costs differ. Procedures are in the root `AGENTS.md` "Durable surfaces"; this page states the classes and why each rule holds.

**See also:** [SQL persistence](sql-persistence.md) · [Chat databases](chat-databases.md) · [Project overlay](project-overlay.md) · [Host contract](host-contract.md) · [Security](security.md)

## Why surfaces are classified

“Public” and “internal” are not enough: an internal field persisted in a user repository can be stickier than a private HTTP response between two co-versioned binaries. The question is:

> What independent artifact would an incompatible change strand?

## Stickiness classes

| Class | What persists | Evolution rule |
|---|---|---|
| `durable-db` | local user history and state in the main store and [chat databases](#chat-databases) | preserve released baselines; apply registered upgrades; refuse unknown shapes unchanged |
| `bundle` | co-versioned Den/host wire and generated DTOs | regenerate all consumers together; retain breaking diffs for release review |
| `user-repo` | committed `.paintedwolf/` overlays and locks, including project model policy | additive first; advance the artifact's format for a breaking interpretation |
| `agent-public` | tool names, structured rejection codes, rule vocabulary, theme ids | never reuse a retired meaning; deprecate with a named successor |
| `device-config` | provider settings, credentials, grants, and device model policy | evolve explicitly without treating database deletion as a reset |
| `ephemeral` | indexes, caches, downloaded bytes, scratch | wipe and rebuild on mismatch |

Classification follows the artifact, not the package: a database row and the ephemeral bytes it points to have different classes. One artifact has one class however many operations reference it, so its rule does not depend on which caller touched it last.

## Main store (`durable-db`)

The main store persists sessions, messages, workflows, evidence, authorization history, project records, and other facts that must survive an application update.

`schema.sql` is the complete fresh-install target at `SchemaVersion` (`lycaon/internal/db`). Only the revisions [`released-baselines.json`](#schema-changes) lists are upgrade sources.

### Schema changes

`lycaon/internal/db/released-baselines.json` is the only record of which schema revisions are released. It lists exactly the revisions some released build, preview or stable, holds, with each revision's shape and the ID and checksum of the step that reaches it. `./task upgrade:corpus:prepare` adds the current revision when it prepares a release; nothing else adds to the list, and nothing infers a released revision from versions, tags or fixture names.

- **If `SchemaVersion` is listed,** advance it once in `lycaon/internal/db/schema_version_lock.json` and add an adjacent step under `lycaon/internal/db/migrations`.
- **If it is not listed,** change `schema.sql` and the current step directly, then re-seed the candidate fixture: remove `lycaon/testdata/upgrade-corpus/candidate/`, run `./task upgrade:corpus:seed`, and verify it with `./task upgrade:corpus:boot -- candidate`. No store outside development holds an intermediate shape, so intermediate shapes get no step, reader or conversion.

`TestSchemaShapeMatchesItsRecordedIdentity` fails when `schema.sql` differs from its recorded identity and says which case applies. Only steps that reach a listed revision are sealed: registration refuses them unless their ID and checksum match the list.

Startup refuses an unknown or newer store into recovery without mutation, before opening a writer: guessing risks rewriting history the reader does not understand. Users may skip releases; all intermediate steps, ledger records and the revision stamp commit in one transaction, and the final shape, data invariants and foreign keys must pass before commit. A failure leaves the original intact.

Before any live schema transformation, the application holds the installation lease and durably captures a complete recovery snapshot of the database, retained bodies and backed-up device configuration. Restoring is explicit and says history returns to the capture point.

Each release records an immutable upgrade corpus whose semantic content must survive upgrade, a second startup and restore elsewhere; the unreleased revision's one editable fixture is `upgrade-corpus/candidate/`. A released table or column is dropped only through a registered rebuild that a released fixture exercises. Commands: [dev tasks](dev-tasks.md).

Files outside SQL (archive manifests, recovery manifests, worker manifests, committed overlays and device files) have their own format versions and responsible decoding subsystems. A change to one ships its own versioned decoder and staged conversion with a released fixture; an unsupported version is refused unchanged.

Confirmed damage offers recovery actions; capacity, permission and I/O failures offer retry, never discarding or restoring intact history. Recovery mechanics: [SQL persistence](sql-persistence.md).

### Chat databases

Files under `session-databases` are `durable-db`: nothing rebuilds a saved [investigation](chat-databases.md). Each records its own layout, independent of `SchemaVersion`; an unrecognized one is refused unchanged. Changing a released layout requires an upgrade step for existing files, including those in backups.

Their name history is `durable-db` in the main store: `store_meta` rows under `workspace-bindings/v1/`, where `v1` is the format. A new format takes a new prefix and converts old rows in a schema step. Unreadable history makes that chat's databases unavailable and is never dropped, because a name could then reach another folder.

### Record and blob classes

Durable identity and disposable bytes stay separate when content can be reacquired: a source snapshot's manifest is durable while referenced, and its objects are rebuildable. Compaction views are ephemeral prompt projections over retained messages and may be rebuilt on format mismatch without touching the transcript.

Deleting bytes produces an explainable unavailable state; a durable id never looks as though it never existed.

## Portable command records

Command vocabulary, operation names, limit identifiers and refusal codes are `agent-public`: models and rules name them, so a meaning never changes under a surviving name. Invocation receipts and their wire additions are co-shipped `bundle` wire generated from OpenAPI. Once recorded in invocation history, program, execution and output identities are `durable-db`, and stored receipts keep their recorded values and stay readable. Interpreter state and live handles are ephemeral, so host loss settles a program as interrupted rather than resuming it. Never persist resolved secret values.

## Layered worker workspaces, checkpoints, and retention

A worker's private changes are published as immutable checkpoints: a change set with its bases, repository state and retention references, published only after everything it captured has been copied and flushed, so later writes cannot alter a published result. Checkpoints and the transition journals for publication and promotion are persistent recovery state; startup recovery loads the last fully published checkpoint, and releasing a mount, changing adapters or failing a promotion never deletes the only copy of a worker's result. Runtime mounts (Linux FUSE, macOS loopback NFS), connections, handles and disposable caches are ephemeral and are reconstructed from validated metadata and retained checkpoints. The machine sources are `lycaon/internal/layeredfs` (including its `recovery` package), `lycaon/internal/workspace` and `lycaon/internal/workspacebaseline`.

## Workflow definitions

A run pins its definition by id and version (`durable-db`). Released workflow content changes receive a new workflow version, and the prior version is sealed byte-for-byte under its pack's `archive/<workflow>/<version>/`. A run on a sealed version renders that version's guidance and gate feedback; sealed and retired versions refuse new starts but let existing runs finish. A run whose pinned version the catalog does not define refuses to continue rather than silently switching definitions. See [Workflows](workflows.md#review_loop).

The manifest format is the engine contract, governed by `extension_api`, and grows additively: absent or zero fields keep their prior meaning.

## Bundle wire and generated code

Den and the sidecar ship together. `/v1` is their private co-versioned boundary, but every change moves through one source chain:

```text
docs/openapi/** -> bundled OpenAPI -> generated Den/Go types and operation bindings
```

A deliberate breaking change updates Den in the same release; diffs are retained for release review ([OpenAPI release review](dev-tasks.md#openapi-release-review)). Responses stay additive-friendly because Den ignores unknown properties. Request schemas are closed so an unknown field cannot silently change intent. Build no multi-version adapters between co-shipped components: the shared release rules out the mismatch.

A removed request selector is refused, never ignored: an older caller that still names a worker must not be answered from the project tree. Each operation's OpenAPI description states its fields, selectors and refusals.

View context stored with a message (`source_context.view`) is `durable-db` although it shares its schema with the wire. It grows by optional keys, so stored rows decode without migration and released builds ignore what they do not know.

The Linux launch broker's descriptor-slot layout is co-shipped native `bundle` wire, outside the store and OpenAPI. The optional layout preserves explicitly closed inherited slots across descriptor transport; an omitted one keeps all supplied slots open. The engine relay and broker move together, with validation and actual-child descriptor invariants covering both sides.

The packaged `generation/vulkan-drivers.json` is co-shipped `bundle` data. The inference host validates its exact shape; the driver files it derives are `ephemeral` and hold no device settings or model state.

Health reports product, store, and schema revisions separately. Neither product SemVer nor the Den cache revision stands in for the schema version.

## User-repository overlays

`.paintedwolf/` content is committed alongside a project and can outlive one local installation. Format numbers express structural interpretation; extension manifest and API ranges express host capability.

Prefer additive fields. A breaking shape needs an explicit discriminator: advance `overlay_format` in `overlay.yaml`, the desired-state format or the lock format rather than guessing from keys. Retain a bounded older reader only where the format contract requires one. Documents with their own version (such as `ignores.yaml` and `source-scope.yaml`) follow the same rule, and an unknown shape is refused without modification.

Project overlays never hold device credentials or grants. `model-policy.yaml` names two artifacts: the device file is `device-config`, and `{project}/.paintedwolf/model-policy.yaml` is `user-repo` content under the primary root's `overlay_format`. Formats are in [project overlay](project-overlay.md).

## Automated release compatibility

Every publication compares against the newest stable release, pinned to its source commit. Activation is a permanent boundary: a failed later step cannot make that version safe to redefine, and drafts, previews and unpublished tags cannot reset the baseline. Published preview database revisions remain upgrade sources.

Retired agent-public names require named successors in [`agent-public-retirements.json`](../schemas/agent-public-retirements.json) and never return. When a named successor is retired too, the record names what replaced it. Retired rejection codes are recorded once, with their successors, in the platform pack's [`retired-policy-codes.yaml`](../lycaon/config/packs/painted-wolf/platform/host/retired-policy-codes.yaml). A pack that needs a host fact absent from the baseline must raise its `extension_api` and platform floors. Changed pack or workflow bytes must advance their own release identity.

These checks read structured contracts, never display copy. The release contract test (`lycaon/test/contract/release`) runs on every pull request against the newest stable tag and fails without release tags. Each identity (product, store revision, archive format, pack, workflow) advances only when its own contract changes.

## Extension identities

`extension_api` selects host interpretation and capabilities. A pack's `version`
is its semantic release identity; workflow versions separately pin resumable run
content. Catalog revisions identify captured effective content and configuration.
None substitutes for another: content changes can move a catalog revision without
changing a pack version, and a version bump alone does not prove compatibility.

## Prompt overrides

Project and site prompt overrides persist independently of the bundled templates, so changing prompt composition must consider their include paths, slots and variables. A missing dependency fails rendering, never silently omitted. Author-facing rules are on the website's prompts SDK page.

### Writer and reader qualification

For a durable artifact, qualify each supported writer against the reader that will reopen its output: keep representative bytes from a published writer and assertions about behavior, and exercise the current writer through publication and a fresh reader. A failed publication must leave recoverable input. When an interpretation changes, document the discriminator and what happens to existing bytes. A document-supplied version selects its grammar; authority always comes from the operation and its current grants.

## Agent-public vocabulary

Structured tool names, `Code:` meanings, rule effects, theme tokens, and other model- or extension-authored ids are contracts because external content can name them.

Path addressing is agent-public too. Structured fields and `cwd` take `$name/path`, `@<label>/path` (`scratch` and `output` are host-owned) or host paths; command uses `$name` variables and direct Python uses `os.environ["name"]`, both treating `@` literally.

`PYTHON_PATH_OUTSIDE_FOLDERS`, `PYTHON_LOOK_OUTSIDE_FOLDERS`, `VERSION_FILE_NOT_RETAINED` and `ROW_SECRET_REPLACED` are additive `agent-public` post-invoke advisories; see [Agent tool feedback](agent-tool-feedback.md#portable-python-outside-path-advisory).

- do not reuse a retired id for a different meaning;
- mark it deprecated and name a successor;
- keep the transition explicit in the defining catalog or schema;
- remove the old path only under the published retirement rule.

Free-form display copy is not agent-public vocabulary. The structured id behind it is.

## Device configuration

Provider credentials, device model policy, extension desired state, grants, update preferences, the host identity key and application state live outside `store.db`. Deleting the database never erases or reinterprets them: they describe the device and the person's choices, not history. A store reset keeps them, and backups exclude credentials and the host identity key, so a backup restored on another machine becomes a new host with the same people. An unreadable identity key stops startup; no new identity is minted.

Approvals are one grant store for paths, ports, sockets, direct network and hosts. A once-only permit is a grant with scope `once`. Grants stay exact through every format change: a path grant never widens to its folder, a socket grant never widens to its directory, and key and credential paths are granted only by their exact path. A socket grant records the live object it was bound to; when that binding is gone the grant stays visible as unavailable and the next use needs fresh approval. Credentials stay outside backups and diagnostics in every format.

Local model activation and trust are device configuration; model payloads are reacquirable, signed content ([providers](providers.md)). Device-only paths, such as worker branch folders on other volumes, never travel in backups.

An unknown format, incompatible entry, or unknown `approval_posture` stops startup unchanged and names the file and entry; postures never default. Recover by fixing or removing only that entry (or incompatible secret lease) in a private copy and restarting; never delete the approvals file or database.

## Ephemeral data

Search, declaration, web and source-observation indexes, model and pricing feeds, downloaded extension bodies, browser cache, scan scratch, rebuildable worker branch trees and unclaimed staging can be cleared and rebuilt. Debug logs can be cleared. Clearing [worker branches](coordination.md) preserves published copies. Recovery manifests are source history. Retained attachments, artifacts, tool-result spills and source history are not scratch. Session scratch includes saved chat databases. Nothing rebuilds this data, and clearing it skips chats with work in flight. The local-data API defines the bucket inventory.

Each cache still needs a subsystem that manages its lifecycle, a size and retention policy, a clear operation and an explainable unavailable state.

## Backup & restore

A backup restores on any build that shares its store shape: product version is provenance, not a gate. What a backup contains and how restore validates and recovers are in [SQL persistence](sql-persistence.md#backup-and-recovery).

## Internal code

Internal packages can be reshaped directly: rename, update callers, delete dead code, and update tests and docs together. Once a shape crosses into `store.db`, OpenAPI, a project overlay, an extension schema, or agent-public vocabulary, follow its class above.

## Invariants

- Every persistent artifact has one explicit compatibility class across all operations.
- Database baselines and co-shipped wire move with their consumers.
- Rebuildable cache identity may outlive evictable bytes; durable history keeps its referenced bytes.
- Version fields keep distinct meanings; breaking evolution is explicit, attributable, and recoverable.
