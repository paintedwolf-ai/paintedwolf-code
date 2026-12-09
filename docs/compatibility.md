# Compatibility

Compatibility begins with identifying what persists independently of the code that reads it. Different surfaces need different evolution rules because their failure costs are different.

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
| `device-config` | provider settings, credentials, and device model policy | evolve explicitly without treating database deletion as a reset |
| `ephemeral` | indexes, caches, downloaded bytes, scratch | wipe and rebuild on mismatch |

Classification follows the artifact, not the package. A database row can point to ephemeral content-addressed bytes; the row and bytes then have different compatibility classes. Lifecycle deletion recovery manifests and their referenced source objects are `durable-db` history: they travel in backups and remain retained with their pending operation or lifecycle undo entry. New human Trash operations, agent removals into `.paintedwolf/recovery/`, and create/copy history plans use an additive `native_trash` receipt in the durable plan; its presence selects native recovery, and its absence preserves the retained recovery contract of existing rows. The receipt identifies an OS-owned or host-protected entry and retains no bytes; removal, reclamation, or replacement of that entry makes restoration unavailable. Trash failure/retry fields are co-shipped `bundle` wire.

## Main store (`durable-db`)

New source-ledger row identities use time-ordered UUIDs in the existing opaque string columns. Stored identities and causal operation keys keep their exact values. Readers take history order, timestamps, authorization and ownership from their recorded facts, without inferring them from identifiers. This changes neither the stored shape nor existing references.

The main store persists sessions, messages, workflows, evidence, authorization history, project records, and other facts that users expect to survive an application update.

`schema.sql` is the current fresh-install target at `SchemaVersion` (`internal/db`). Released revisions cannot be redefined, and development shapes have no reader or conversion. Only stores written by a released build are upgrade sources; preview builds that preceded 1.0.0 are not released baselines. Startup refuses any other store's unknown shape into recovery without opening a writer.

The upgrade corpus records the shape a release ships. `./task upgrade:corpus:prepare` writes a versioned fixture with an archive, semantic expectations, and checksums; preparing a candidate does not register a shipped baseline, and candidate fixtures stay editable until release. After a schema change in a candidate, seed a replacement with `./task upgrade:corpus:seed -- --out <directory>`, verify it with `./task upgrade:corpus:boot -- <directory>`, and replace the candidate fixture. `./task release:preflight -- --require-corpus` verifies the candidate's exact baseline, both database payloads, and archive integrity; a matching product version alone is insufficient. The contract suite checks the same identity during ordinary full verification. A later step may drop a released table or column only through `migrations.DropReleased` with a registered rebuild, and the contract suite requires a released fixture to hold those rows. In-flight scratch that settlement or startup recovery already clears is registered as a discard instead, stating why no reader needs the rows; the contract suite then requires every released fixture that has the table to lose it on upgrade. Seed rows into tables a future step might retire while preparing the candidate, when its own write paths still exist and its fixture is still editable.

The directory-identity migration replaces the flat current-path projection with directory relationships and entry names. It preserves immutable source versions, effects, saved pins, their ordinal and Git boundaries, and lifecycle recovery. The former `source_checkpoint_entries` table was a redundant derived projection with no read consumer; migration retires it, while comparisons continue to resolve the preserved ordinal boundaries. It does not discard retained content or user-created pins.

The manifest-layout migration (revision 5) moves every retained source snapshot onto per-root manifests and keeps its id, counts, quality, and boundaries, so scans, inventories, and command windows that name it still resolve. Chunks no snapshot referenced, and in-flight survey staging, are dropped rather than converted; content they alone named is queued for the blob reclaimer to re-check. The reviewed revision-4 route prepares a released-shape working file. When every chunk is referenced, staging is empty, and declared counts match measured primary rows, it clones or copies the sealed whole source, preserving unrelated tables, FTS shadow rows, row identities, counters and indexes directly. Recovery capture verifies the sealed bytes and exact source shape, without an exhaustive audit of historical secondary indexes. Incomplete retention or a structured integrity failure encountered during preparation uses primary-row reconstruction with rebuilt indexes instead; operational failures refuse without an expensive repair retry. The reconstructed path selects retained rows rather than copying discarded rows. The migrated replacement passes a structural `quick_check`, foreign-key checks and each migration’s data invariants before publication.

The outside-namespace transformation in revision 5 rebuilds `project_roots` to admit the `outside` kind, gives every project its outside namespace with an id derived from the project id, so each upgrade route writes the same row, and adds empty per-chat file references. Folder roots, their ids, and every ledger row keep their values.

The first schema change after a published build, preview or stable, records that build's source identity in `internal/db/released-baselines.json`, advances `SchemaVersion` once, and adds an explicit adjacent step under `internal/db/migrations`. While the current revision has no published build, later schema changes join its step and keep its number: no store outside development can hold the intermediate shapes. Publishing a release candidate freezes its revision, so a change after that candidate advances again. A step's `ID`, `Checksum`, source and destination revisions, and exact shapes identify the transformation. Every step embeds its implementation source or executed SQL as `Source`; registration verifies its SHA-256 against `Checksum` before planning. Each step declares its temporary disk requirement in `ScratchBytes`; the reviewed retained route also derives checked phase-specific reservations from source facts. Startup recognizes both revision and shape, validates the entire route and its applied ledger, and refuses unknown or newer stores without opening a writer. Users may skip releases: all registered intermediate steps execute in one immediate transaction, including their ledger records and revision stamp; destination shape, structural validity, migration data invariants, and foreign keys must pass before commit. In-place failures roll back the chain; a failed or canceled discardable replacement is removed while the original remains intact. Fresh installs do not manufacture an applied-migration history. One final structural check runs after transformation, inside the transaction. Retained recovery requires byte-consistent, hash-verified released-shape material; reconstructed source images receive structural and foreign-key checks before capture. Healthy whole-file candidates preserve the sealed source directly. Exhaustive secondary-index correspondence and uniqueness auditing runs after the application starts serving, with a durable pending obligation committed alongside the upgraded schema. Pending work survives cancellation and clean shutdown; confirmed damage still stops writes. Irreversible recovery/pre-image and database-dependent orphan cleanup waits for successful completion. Recorded damage still refuses the upgrade and recovery capture still precedes schema transformation.

The frozen 1.0.3-rc2 recovery archive also has an explicit conversion at revision 5. It creates the recovery-format table before sealing legacy prompt and editor rows. Older executables refuse the resulting physical schema during read-only inspection. The conversion preserves the released upgrade ledger and accepts only the recorded RC shape. On an installation that ran both RC editor formats, verified envelopes remain readable on their original device. Restoring without its original vault requires source recovery or re-entry for affected editor content. Keep the original archive for recovery on the original device.

The application holds the installation lease before inspecting or upgrading. `db.OpenWithOptions` requires its `Before` hook to durably capture a complete recovery snapshot before any live schema transformation: copies of the database, retained bodies, and backed-up device configuration, which later live-store garbage collection cannot erase. Credentials and code-loading controls keep their separate custody rules. For a retained upgrade, recovery capture uses the verified released-shape working file and the complete installation payload, after SQLite checkpoints committed WAL data into the original and seals it without sidecars. This preserves the logical source while changing its physical representation; the sealed original remains available throughout copying and recovery capture. Both publication candidates are self-contained before their names are exchanged. The `After` hook records the database commit; readiness is marked only after required retained references initialize. Failure retains the recovery point, and restoring one is explicit and explains that history returns to the capture point. A database-only `.bak` is not an installation rollback point, and opening the database does not create one merely because the product version changed.

The local `store.db.upgrade.json` journal (or the configured database filename plus `.upgrade.json`) and its `.store-upgrade-*` directory are versioned publication recovery state, excluded from exports and user-clearable caches. A building journal can discard its unpublished replacement and retry. A prepared journal identifies two sealed databases. Publication exchanges their names atomically and syncs both directories, then archives the original. Before exchange, a restart discards the unpublished candidate and rebuilds from the current original, preserving writes a journal-unaware older build may have made after interruption. After exchange, restart recognizes the replacement by filesystem identity and finishes archiving; the live pathname is never absent. Before checkpointing or copying, an empty-file probe exercises the same cross-directory exchange and directory syncs. A filesystem that cannot support publication refuses promptly, without rebuilding on every launch or falling back to an absent-path sequence. An installed journal permits ordinary startup; its original files are retired only after the self-contained recovery point and retained live references reach readiness. The staged restore path can retire its working pre-image after publication because its original archive remains intact.

`db.UpgradeStaged` applies the same registered transformations to an extracted backup before publication; the original archive stays untouched. A cross-file conversion prepares immutable replacement objects before committing their references and retains old material until its recovery point is released. Device-file replacements use the restore transaction's staging, pre-images, exact paths, and resume journal; a SQLite transaction never claims atomicity over filesystem writes.

The reviewed revision-4 retained route inventories only primary trees needed by its frozen transformation; row-reconstruction fallback surveys the remaining source/index trees before its bulk index work and reuses already measured facts. Sort reservations distinguish manifest roots, root lists, metadata, later populated indexes, and bounded checkpoint batches. Blocking structural and foreign-key checks use a 64 MiB cache on one held connection, restoring the prior setting before sorting or commit. The upgrade measures the project root table for the outside namespace index rebuild and charges space for one added root per project. Private work disables journaling and remains discardable. Capacity reserves bounded single-threaded FILE-sort work on eligible temporary volumes, separately accounts existing-original sharing and canonical recovery cloning or copying, and measures available space again after each allocating phase. One full remaining replacement divergence covers immutable clone readers; earlier divergence is already consumed in the fresh measurement. SQLite's admitted page limit charges actual records, indexes, overflow, free-list, and pointer-map growth. Publication still requires sealing, file/directory sync, and atomic exchange; normal activation opens the published store in WAL mode. The resource proof pins the complete reviewed route and SQLite source identity, including the separately reviewed authority-decoder correction; unreviewed routes retain conservative admission.

Worker baseline manifests keep their own format. Published v1.0.2 wrote Format 1,
which keys entries by display path; its reader remains supported. Format 2 is
unreleased and keys entries by root identity and root-relative path. Its capture
contract requires the recorded topology; an unavailable topology leaves the
worker's branch retained for retry. Display labels cannot substitute for a missing
Format-2 identity or reinterpret a sealed entry after a label changes.

Worker baseline manifests keep their own format. Published v1.0.2 wrote Format 1,
which keys entries by display path; its reader remains supported. Format 2 is
unreleased and keys entries by root identity and root-relative path. Its capture
contract requires the recorded topology; an unavailable topology leaves the
worker's branch retained for retry. Display labels cannot substitute for a missing
Format-2 identity or reinterpret a sealed entry after a label changes.

The SQL registry transforms database contents only. Archive manifests, local recovery manifests, worker manifests, committed overlays, and device files have their own format versions and decoder owners. A release that changes one of those formats, or the exact backup replacement scope, supplies its versioned decoder and staged transformer with a released fixture proving the conversion. Unsupported versions are refused without mutation; no reader ships for a shape that no release wrote.

Archive format 2 adds `command-programs.yaml` to the complete replacement
scope, and format 3 adds `worker-recovery`. A reader for each earlier format
accepts its exact released file and directory sets, then stages the absence of
what later formats added as part of the restore. Any current file or directory
is captured in the transaction's recovery pre-image before publication. Unknown
scopes and versions remain refused; released ZIP bytes are never rewritten.

Release rehearsal requires a healthy candidate whose semantic content survives ordinary APIs, a second startup, and restoration of the released archive into another configuration root. The retained-history fixture covers transcript content, preferences, a durable approval grant, artifact media, source versions, checkpoint pre-images, a completed worker's baseline and overlay, and collaborative editing state (host draft and saved base, CRDT checkpoint and pending update, undo/redo, authorship, save receipts and reservations), which both the host and the shipped editor codecs read. An incompatible released fixture entering recovery fails the gate; separate tests prove non-destructive refusal of unsupported or corrupt stores, and synthetic migrations exercise skipped revisions, snapshot failure, cancellation, and rollback without adding obsolete production readers.

Confirmed damage offers recovery actions. Capacity, permission, and I/O failures offer retry without suggesting that the user discard or restore intact history.

Recovery details are in [SQL persistence](sql-persistence.md).

### Record and blob classes

Durable identity and disposable bytes should be separate when content can be reacquired:

| Example | Record | Bytes |
|---|---|---|
| Visual artifact | durable id, provenance, state, tombstone, and content-addressed bytes | retained until explicit deletion of the artifact or its project |
| Source snapshot | durable manifest while referenced | rebuildable objects protected only while referenced |
| Search | authoritative source records | rebuildable index projection |

Compaction views are ephemeral prompt projections over retained canonical messages. Their versioned envelope may be rebuilt on format mismatch without modifying the transcript. Canonical recovery coordinates, source identities, and user records retain their durable meaning; projection invalidation does not delete them.

The recorded-tool-result path migration repairs search projections from immutable tool argument snapshots. It preserves transcript bytes and evidence bodies, updates the full-text index through its existing triggers, and uses the registered upgrade and recovery-snapshot path.

Deleting bytes must produce an explainable unavailable state, not make a durable id look as though it never existed.

## Portable command records

Portable Python adds the `agent-public` advisory `SECRET_REFERENCE_NOT_RESOLVED`, the reader fact `python_resolves_secrets`, and the occurrence facts `paintedwolf.secret_unresolved_places`, `paintedwolf.python_guest`, `paintedwolf.python_http_request`, and `paintedwolf.redirect_secret_references`. The HTTP flag identifies a stopped operation whose recorded effect family is HTTP. The unresolved places fact is an ordered list of maps with a kind and integer count. File entries also carry a screened path. The stream entries precede the files, which are sorted by path. A Python request stopped for placing a reference outside a supported field records `paintedwolf.secret_request_position`. The host sets the corresponding boolean used by the refusal rule.

| Recorded position | Occurrence fact |
| --- | --- |
| `url` | `paintedwolf.secret_request_url` |
| `header_name` | `paintedwolf.secret_request_header_name` |
| `header` | `paintedwolf.secret_request_header` |
| `json_key` | `paintedwolf.secret_request_json_key` |
| `form_name` | `paintedwolf.secret_request_form_name` |
| `body` | `paintedwolf.secret_request_body` |

Existing native HTTP and secret resolution refusal codes retain their meanings.

Command diagnostic categories and recovery actions are additive `agent-public`
facts. Existing rejection codes retain their meanings. Explanations and bounded
source context are co-shipped `bundle` presentation; they do not authorize an
operation, repair source, or establish replay eligibility. Execution and effect
claims remain projections of the invocation recorder. This work changes no
persisted schema or command language version.

The `unsaved_documents` and `omitted_unsaved_documents` result fields of
`command`, `verify`, `terminal_open` and `terminal_send`, and their `cause`
values (`changed_outside`, `not_written`, `agent_edit_held`), are additive
`agent-public` vocabulary defined in `internal/toolcontract`. A cause keeps its
meaning; a new reason takes a new value.

Recovery availability and diagnostic-knowledge facts are additive host facts in
the `paintedwolf` namespace. They distinguish missing observations from the
standard typed zero values without changing OAR defaults. Structural argument
repairs carry the validating tool identity; unrelated operation schemas do not
authorize a replacement outer call. Unproven name guesses and remedies are not
part of the recovery contract. Canonical rejection identities remain readable.

The command language v1 summary output projects follow-up actions onto `command` arguments. Native `summarize --cursor` continues the same path and focus. This command interface is unpublished; released structured summary results and internal routing identities retain their existing shape and meaning.

The compiled catalog freezes the language, operation definitions and limits for each invocation. The model call owns the aggregate receipt; child identities are host operations. Persistence and wire consumers follow the classifications below.

Command limit identifiers are `agent-public` vocabulary. The shared text-search
regex owner uses bounded parser and VM work under `regex_work_steps`, caller cancellation and
allocation admission. Query `query_elapsed_ms` accumulates time inside compiled
jq evaluation, including its input/output callbacks; reached-input preparation
between evaluations is outside the clock. Cancellation remains cooperative at
existing VM boundaries. Neither owner promises CPU accounting or a hard
wall-time upper bound. Refusal elapsed milliseconds round the measured total up.

The handwritten `command` result uses `refusal.code`, `refusal.feedback` and
optional `refusal.details` from the actual screened typed rejection, including
reached limit and source coordinates. This co-shipped `bundle` tool-result shape
has `agent-public` fact meanings; the generic API tool-result payload has no
dedicated command-refusal OpenAPI schema. Both native and evaluator feedback
keep their projection admission through serialization. A frame prepays one
bounded feedback allowance before effects. An optional `refusal.delivery_failure`
records capacity, cancellation or unavailable rendering with typed capacity facts
when present; its feedback and details remain empty. Authority failures propagate
as errors rather than publishing a result under a changed frame.

Invocation receipt settlement is `bundle` wire and an `agent-public` contract
where the model sees the status, invocation flag and refusal code. For newly
settled command programs, a refusal reports the existing `rejected` status and
its stop code. The `invoked` flag records whether any operation started, so a
refusal before execution has `invoked: false` and a refusal after execution began
has `invoked: true`. Review this behavior change from `completed` for refused
programs at release. The enum and wire shape are unchanged. Stored receipts
retain their recorded values and remain readable.

| Artifact | Class and retention | Owner |
|---|---|---|
| Immutable language/operation version, identity and catalog digest | Internal compiled facts; snapshot frozen for each invocation. Public operation/rejection meanings are `agent-public` and cannot be reused. | Compiled catalog and typed utility operations |
| Program id, static node id, dynamic execution id, parent execution id, explicit actor/session/scope and source span | Live values are ephemeral. Once recorded in invocation history they are `durable-db`; receipt retention follows the session and preserves explainable unavailable states. Same node in a loop has fresh executions; held resumption retains one execution. | Invocation recorder, migrations and generated receipt consumers |
| Screened program source and complete output references, output cursor/tombstone and source/delivery mappings | Identity/provenance rows are `durable-db`; screened blobs are retained while referenced by receipts, held effects, review or recovery. Unreferenced output expires after the versioned retention period and obeys its byte ceiling. Preview truncation never truncates complete downstream bytes. Missing bytes produce an unavailable state. Never persist resolved secret values. | Shared output store and invocation output retention |
| Model delivery window (kind `command_output_window`, version 1) | `durable-db` retained detail body with a complete bounded presentation preview; the output owner's existing claims retain it. The receipt exposes the typed window and full stream reference. Unknown kind/version or incomplete descriptors are refused. No interpreter state or diagnostic `detail_ref` is replaced. | Invocation output owner and generated receipt field |
| Exact execution input pin (revision, captured representation, hash, ranges) | Live snapshot ephemeral until a receipt, review or held effect references it; retained referenced bytes follow that durable record. An internal read is not model-observation evidence. | Source capture and effect owners |
| Delivered mapping (response/delivery identity, exact revision, representation and input/output ranges) | `durable-db` when persisted as observation evidence. Only bytes actually delivered may establish a conversational basis. External printed paths and internal captures grant none. | Source delivery and evidence owners |
| Prepared/held effect and accepted-but-unpublished document version | Existing domain journal/history is `durable-db`; protect exact prepared inputs and recovery references until authoritative settlement. Revalidate before the single approved attempt. Accepted document state and saved publication remain distinct. | Mutation journal and editor publication owners |
| Progress admission, child terminal outcome and aggregate terminal outcome | Separate attributed facts, `durable-db` when recorded. Progress remains its current owner; child recovery stays with the invoked domain; aggregate supervision remains `processes` with `effect_attempt`, not a restartable durable interpreter job. | Progress, process supervision and invocation recorder |
| Parked command call: `program_done` lease condition with `program_id`, and its winner's outcome and report | The `wait_leases` row is cache-lifetime state; the condition is an additive key in its JSON, so older rows read unchanged. The parked call's `completion.reason` and the awaiting_wake activity's `tool_name`/`tool_call_id` are `bundle` wire, generated from OpenAPI. `program_done` is host vocabulary a wait call cannot subscribe to. | Wait lease store, loop wake delivery and generated wire consumers |
| Session job/listener/resource handles and lifecycle events | Live registry entries ephemeral, PID optional. Retained receipt/resource identity is `durable-db`; UI/event shapes are `bundle`. A receipt's `job_handle` is the registry handle; the numeric job ID `$!` expands to is ephemeral, and rows that recorded it name no live job. Session ownership survives wrappers/functions; host loss interrupts rather than resumes instructions. | Process supervision, resource registry and generated wire consumers |
| Variables, functions, expansion state, pipe buffers/spill staging, live capabilities, one-use permits | Ephemeral only. Bound allocations obey the versioned ceilings. No serialized instruction pointer, interpreter checkpoint, whole-program retry or crash replay. Spill retained as history follows the output rules above. | Evaluator, stream and admission owners |
| Agent-visible command names, syntax version, status/rejection meaning, output-handle vocabulary | `agent-public`. Retire with a named successor; never reuse a meaning. DTO additions are `bundle`, authored through OpenAPI and generated together. | Catalog, operation owners and generated wire consumers |
| Command result presentation and receipt-bound compaction provenance | Readable refusal/stream framing is `agent-public` presentation. The detached compaction descriptor is ephemeral and excluded from serialization. Canonical history, receipt identities, source bytes and output references are unchanged. | Transcript projection and compaction |

Host-loss recovery reconciles existing mutation journals and releases process/network resources, settles the aggregate interrupted, and preserves completed child outcomes. A later cancellation, refusal or stream error cannot rewrite a prior publication or HTTP effect. The invocation recorder records owner facts and cannot reclassify them. The evaluator delegates remaining obligations to existing workflow/grounding authority rather than inferring completion from stdout.

Compiled native selection, the program attribution frame and conditional
listener admission are ephemeral, with no serialized interpreter.
`command_effects` on tool profiles, coordinator surfaces and posture
catalogs is additive configuration vocabulary; absent declarations close the native surface. Posture overlays intersect their shipped restriction. Operation and effect refusal codes are agent-public and keep actual owner and source
facts. Existing egress endpoint records may carry the additive
`authority_refused` outcome after a later payload refusal; prior connected facts
remain distinct. These changes add no OpenAPI fields or generated DTOs.

A tool schema may declare `description_effects` (`mutation`, `external_exec`,
`external_exec_selector`, `network_egress`) to append effect-specific description
fragments for the reader's admitted command effects. When `description_effects`
is absent, the tool description is static.

The durable checkpoint authority descriptor includes `execution_id` for
socket/direct-IP once permits. Its canonical reader keeps session and real
model-call identity distinct from the native child. Absence or an empty value
preserves structured-only authority and grants no native child. Schema revision
5 includes the explicit checkpoint-data transformation. Shipped revisions 1
through 4 and their migration checksums remain unchanged. The transformation makes old structured-only scope explicit,
preserves semantic grant and plan identities, and refuses unknown authority
shapes without committing any part of the transaction. Checkpoint/session
retention remains unchanged; live permit caches remain ephemeral. The wire
projection does not publish these private authority descriptors, so this field
adds no OpenAPI DTO. The invocation recorder owns persisted reviewed-input,
inspection and progress records with their migrations.

Native checkpoint inspection adds a `native_arguments_representation` marker
and an explicit argument-view wrapper containing representation, canonical
inspection bytes, their digest, and the distinct original reviewed-input
digest. Schema 4 cannot assert this native format; its conversion refuses that
marker. Absence preserves the existing structured inspection shape. This data
is private `durable-db` presentation metadata under checkpoint retention and
never restored owner input or an executable argument map. The plan's original
semantic action digest remains the authority identity.

Screening traverses original scalar bytes and field names before the lossless
view is encoded. Introducing publication/export consumers must use the same
admitted lossless decoder and existing raw-value capture screening boundary;
screening Base64 text as ordinary JSON cannot prove the protected bytes were
screened. Versioned restore refuses unknown representation, digest mismatch,
noncanonical keys/tags and malformed scalar values under the host resource
ledger. A screened view's digest never replaces the original reviewed digest.

## Layered worker workspaces, checkpoints, and retention

> [!NOTE]
> **Milestone 14 target contract ([#1656](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1656)).** On current `main`, worker workspaces persist format-1 materialized branch metadata (`lycaon/internal/workspace`), full-tree baseline manifests (`lycaon/internal/workspacebaseline`), and sealed overlay manifests. The section below defines the Milestone 14 target persistence, durability, retention, and recovery contract tracked in [#1657](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1657), [#1658](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1658), [#1662](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1662), [#1663](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1663), [#1665](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1665), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666), and [#1671](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1671); this transition note will be removed once those implementations land.

In the Milestone 14 target architecture (planned `lycaon/internal/layeredfs` and `lycaon/internal/workspace`), layered worker workspaces separate durable worker results and recovery journals from live runtime mounts and disposable caches. Six terms govern persisted state and runtime reconstruction:

- **View spec:** worker and project identities, selected root mappings, source generation, adapter, private storage, and retained parent checkpoint IDs.
- **Working storage:** mutable private content and a journal of namespace changes. It is not a published checkpoint.
- **Base:** the captured bytes, absence, or namespace state against which a particular mutation is integrated. File content and its private initial copy come from the same capture.
- **Checkpoint:** an immutable private change set, its bases and metadata, repository state, object-retention references, and source observations, published durably under one ID.
- **Source observation:** what the host actually observed, with its version and provenance. An index timestamp does not prove which bytes a command read.
- **Promotion:** the host transaction that previews and applies one checkpoint against an integration target.

| Target artifact and owning issue | Class and storage | Lifecycle and compatibility contract |
|---|---|---|
| **View spec** and branch metadata ([#1662](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1662), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666)) | Persistent host storage (`durable-db` and versioned workspace metadata) | Advances the branch metadata format with upgrade fixtures, recording worker/project identity, source generation, selected root mappings, adapter and fallback facts, view identity, working-journal location, retained parent checkpoint IDs, and latest published checkpoint ID. Retained format-1 materialized branches load with their actual captured seed bases and fixed-source visibility (including `state.json` and `materialized-git.json` with additive relative `worktree_rel`); they are never relabeled as live layered views. Unknown or inconsistent format versions fail closed without speculative repair or deletion. |
| **Working storage** and namespace/metadata mutation journal ([#1657](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1657), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666)) | Persistent host storage (never `tmpfs`) | Holds mutable private content and the versioned structured journal of namespace and metadata operations before checkpoint publication. Interrupted working storage is preserved separately on startup for inspection or salvage rather than treated as a published checkpoint or silently deleted. |
| Captured **Base** blobs, private file versions, and engine-retained Git objects ([#1657](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1657), [#1663](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1663), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666), [#1671](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1671)) | Persistent content-addressed storage (`worker-recovery/checkpoints`, `worker-branches/.adapter/recovery/checkpoints`, `worker-branches/.adapter/privategit/retained-store`, and `worker-branches/.adapter/<project>/retained-git-store`) | Protected by explicit retention references registered before view readiness and atomically published with each `Checkpoint`. Garbage collection, branch working-tree eviction, and backup archive capture preserve every checkpoint manifest, base/final blob, and retained Git object still reachable from an active worker, retained checkpoint, stacked child, or in-flight promotion/ref import. |
| **Checkpoint** manifest ([#1663](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1663), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666)) | Persistent host storage (versioned, immutable once published) | Published atomically only after worker writers are quiesced, dirty client buffers and writable mappings are flushed, and all referenced content, bases, private Git refs/objects, and parent checkpoint references are synced. Continuing worker writes cannot overwrite published checkpoint content, including through already-open descriptors. A checkpoint is reconstructible only when all referenced content, parent layers, and repository objects remain retained. |
| **Source observation** records ([#1663](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1663), [#1665](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1665)) | `durable-db` when bound to a checkpoint, verification receipt, or promotion preview; `ephemeral` in rebuildable index caches | Records root/path, observed object/version or digest, source generation/time, and provenance (exact native read, server-observed filesystem request, or index-derived inventory). Watcher overflow or missing per-command attribution is recorded explicitly rather than fabricated. |
| Transition journals for preparation, checkpoint publication, **Promotion**, release, and per-view private Git repository state ([#1663](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1663), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666), [#1671](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1671)) | Persistent recovery state | Journals multi-step filesystem and Git transitions—including file promotion, namespaced ref import (such as `refs/paintedwolf/workers/<job>/<checkpoint>/<ref>`), and per-view repository status records (`<BackingDir>/views/<viewID>/repo-state/<repoKey>.json`, `format_version: 1`)—so an interrupted promotion rolls back to its original target, a later attempt cannot double-apply file edits or overwrite conflicting refs, and an established or failed private repository cannot be misclassified as a non-repository across restarts. |
| Runtime FUSE/NFS mounts (`fuselinux`, `nfsdarwin`), NFS loopback listeners/connections, open view-scoped node/generation handles, and explicitly disposable caches ([#1657](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1657)–[#1661](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1661), [#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666)) | `ephemeral` runtime state (with persistent restart-recovery connection records in the runtime view's `connections/` directory) | Reconstructed from validated `View spec` metadata and retained `Checkpoint` references. On macOS (`nfsdarwin`), an embedded loopback NFSv3 server issues HMAC-authenticated bearer file handles bound to a non-repeating `uint64` view incarnation and export root, staging each export for root bootstrap metadata only until OS mount verification (exact `exportSource`, canonical mountpoint, and device ID) activates it. Handles survive rename and additional root registrations while the view incarnation is active; releasing a view retires its incarnation irreversibly so a subsequent re-registration receives a new incarnation, and captured incarnation identity prevents in-flight operations from crossing into a replacement incarnation. Persisted `RecordedConnection` records (`format_version: 1`) are restart-recovery state (not disposable caches): FUSE records use their recorded mount/connection identity, and NFS records store a SHA-256 export-source digest matched against the live mount's `FSName` digest with no raw-token or prefix fallback; unknown or mismatched records remain preserved and fail closed. Only explicitly disposable caches may live on temporary storage (`tmpfs`). |

Every promotion runs through one transaction, whose `transaction.json` is format-1 persistent recovery state in that promotion's own directory. It records target-root identities, file and metadata before-images with their original bytes and retained inodes, planned post-images, prior namespaced Git refs per root, and the durable records the promotion writes, all before any of them changes. Creation-time attributes are recorded from owned staging objects before publication. A worker promotion's SQL completion is its commit boundary. A failed promotion restores the original target before it returns, and a crash leaves a record that recovery rolls back; nothing waits on a retry to complete a partial promotion. Recovery refuses unknown fields or versions, malformed paths and digests, changed roots, and divergent targets or refs without discarding the record. This record is not a disposable cache.

Checkpoint Git object publication into a target repository keeps no record of its own in that repository. The worker's new objects are packed against the target's ref tips as publication starts, the target's Git indexes the pack, recomputing every object's identity, and the pack is published with its index last, so an interrupted publication leaves at most a pack Git ignores. Connectivity is proved from the worker's tips down to those ref tips before any ref moves; a target missing an object its own history needs refuses the publication without moving refs.

Each managed view also persists a bounded format-1 repository state record (`<BackingDir>/views/<viewID>/repo-state/<repoKey>.json`, `format_version: 1`, bounded to 64 KiB) as part of its private Git state transition before announcing readiness or non-repository fallback, paired with a per-repository initialization intent marker (`<BackingDir>/views/<viewID>/repo-intent/<repoKey>.intent`) written once source discovery succeeds and a format-1 store lease record (`<BackingDir>/retained-store/leases/<leaseID>.json`, `format_version: 1`) capturing the full reachable object and pack closure for `lease_id`. The repository state record binds `repo_rel`, status (`established`, `no_source_repo`, or `failed`), the view's private `.git` directory path, retention lease ID, and initial `HEAD` OID. Readers enforce strict schema decoding, field/path correspondence, and explicit lease binding and reachable-dependency validation before readiness, propagating any read, permission, or validation error fail-closed (`ErrGitPending` / `ErrInvalidRepoStateRecord` / `ErrCorruptObjectStore`) without overwriting the file; when a record is absent, existing private `.git`, intent, or staging evidence on disk is preserved and verified rather than reclassified as a newly absent source repository.

The released build's `promote-transactions/<digest>.json` journal, version 1, still recovers. No other shape of that file was released, and any other is refused without touching a primary.

**Target startup recovery, adapter changes, and stacked workers ([#1666](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1666)):**

- On startup, the host validates worker identity and transition journals, then loads the last fully published `Checkpoint`. A half-written manifest is never exposed as a published result.
- A same-boot engine restart cannot assume child processes or mount clients have stopped or that kernel page-cache survival proves a complete operation. Recovery establishes custody and quiescence over surviving writers before reconstructing or settling the worker view.
- A mounted view's `Working storage` carries a versioned log with one record per namespace or metadata mutation, written as the mutation completes and never flushed per record. After an engine exit in the same boot, with no other lifecycle operation in progress, recovery resumes the view from that log: every name and byte as of the last complete record. A torn final record is dropped and reported. After a reboot, or with a log that is missing or of another version, the working storage is not resumed.
- Incomplete `Working storage` that is not resumed is preserved separately for inspection or salvage, identifying interrupted operations and paths from the durable journal where known and reporting unknown scope honestly.
- Mount, connection, and process reconciliation acts only on resources owned by this engine's worker using held or recorded identities and actual process/mount facts, never by sweeping mounts under a pathname prefix or killing unrelated processes. A FUSE connection is aborted through its kernel control file only with a recorded connection identity and a proven-dead serving process; an NFS mount is settled only when the live OS mount entry matches both the canonical mountpoint and the recorded SHA-256 export-source digest (unmatched or legacy development mounts remain preserved and fail closed until settled by their matching build).
- Releasing a mount or failing a promotion never deletes the only copy of a worker's result. If the selected adapter changes across restarts or after a mount failure, recovery reconstructs a usable view from the validated `Checkpoint` state before marking the workspace ready; it never switches a mutated worker silently to an empty workspace or relabels a live mount.
- A stacked worker layers over its parent's retained immutable `Checkpoint` plus its own live trunk mapping. Parent continuation or eviction cannot mutate or collect that parent checkpoint. Child checkpoints reference their parent checkpoint ID, preserve parent namespace changes, bases, and transitive Git object retention, and resolve the complete parent chain alongside recorded ancestry/landing facts so promotion never double-applies changes after the parent lands.

## Workflow definitions

A run pins its definition by id and version (`durable-db` state). Released
workflow definitions are contracts for existing runs. An unreleased candidate
can be corrected under its current version. Security workflow `2.0.0` shipped
in product `v1.0.2`; command-oriented guidance belongs to workflow `2.0.1`.

Released workflow content changes receive a new workflow version. The prior
version is stored byte-for-byte under its pack's `archive/<workflow>/<version>/`,
with `SHA256SUMS` sealing the manifest, phase guidance, and gate feedback. The
archive is catalog content like any other unit, so a revision pins its bytes.
Runs on a sealed version render that version's guidance and gate feedback
before project or site overlays; sealed and `retired: true` versions refuse new
starts but let existing runs resume and finish. A run whose pinned version the
catalog no longer defines refuses to continue with `WORKFLOW_VERSION_UNAVAILABLE`.
See [Workflows](workflows.md#review_loop).

The manifest format is the engine contract, governed by `extension_api`. It
grows additively: absent or zero fields retain their prior meaning. Engine
implementation bugs can be fixed directly without inventing a new workflow
version. The optional `fanout.require_task_charter` field, for example, adds
requirements only to manifests that declare it.

Surface templates, posture rules, worker personas, and rating questions remain
shared host presentation and are not sealed with phase guidance.

Review repair episodes and blocked report snapshots are durable workflow
variables committed through the existing workflow command journal. Their new
reserved key is additive; existing runs without it have no repair episode.

Review subjects and assignments are durable run-scoped records. Schema revision
2 adds them and a review-input revision through a registered migration from the
released revision-1 shape. Existing results and verdicts remain unchanged. Released verdict receipts in
`evidence_applied` or `committed` state retain their publication acknowledgement;
upgrading does not replay already-published evidence. Active
reviews without recorded assignment context require replacement work; the host
does not reconstruct historical inputs from current state. The optional
`assignment_binding` manifest member affects only definitions that declare it.

Schema revision 3 widens the authenticator sets of the `managed_secret_reveals`
and `vault_unlocks` audits to admit `linux_user_presence` and
`linux_app_password`. The registered migration rebuilds both tables from the
released revision-2 shape and keeps every recorded reveal and unlock.

Worker `coverage_gaps` is an additive completion-report field. Co-shipped Go and
Den wire types move together, and archived workflows do not acquire the new
plan-charter requirement.

## Bundle wire and generated code

Den and the sidecar ship as one product. `/v1` is their private co-versioned boundary, but every change still moves through one source chain:

```text
docs/openapi/** -> bundled OpenAPI -> generated Den/Go types and operation bindings
```

A deliberate breaking change updates Den in the same release. `./task openapi:diff` reports against the committed baseline for release review; findings are informational, only a failure to produce the report fails the command, and it does not gate `check`. After review, advance the baseline by copying the generated bundle; Git retains the previous snapshots. See [OpenAPI release review](dev-tasks.md#openapi-release-review).

The co-shipped `ProjectRoot` wire drops `admitted` and `admission_code`. Files presents every attached folder, and the host decides protected operations using the invocation’s own approval. The generated host and Den DTOs change together.

Co-shipped worker activity and workspace wire changes move together across OpenAPI, Go, and Den:
- **Removed selectors, fields, and tree filter.** `SourceViewFrame.outside_start` is removed in favor of `SourceViewFrame.sections` (covering project, outside-project, and worker sections). The Files tree filter (`SourceTreeIntent.filter`, `SourceTreeFilter`) is removed; the Files tree has no filter input or server-side tree filter. The `worker_id` query selector is removed from `GET /v1/projects/{id}/source` and `/source/raw`; requests still carrying `worker_id` fail with `400 invalid_request` (`details.field: worker_id`) rather than falling back to the project tree. File briefings drop it the same way: `GET /v1/projects/{id}/source/file-briefings` refuses a `worker_id` query parameter with `400 invalid_request`, and `FileBriefingRequest` no longer accepts `worker_id`, so a request body that carries it fails with `400 invalid_json`. A worker briefing names `workspace_key` and `expected_incarnation`, with the session in the `session_id` query parameter on both methods.
- **Worker workspaces and source views.** Paged source views add `include_workers`, `SourceViewFrame.sections`, and worker workspace descriptors and entry change facts (`worker_change`, `renamed_from`, `contains_changes`, `changes_unavailable`). Worker reads use `workspace_key` and `incarnation` through the project read pipeline (always `writable: false`, refusing `include_deleted` with `400 invalid_request` and mutations/editor admission with `403 source_read_only`), with typed error codes `worker_workspace_not_found` (404), `worker_workspace_replaced` (409), `worker_workspace_cleared` (410), `worker_workspace_gone` (410), and `worker_workspace_volume_unavailable` (503). Explicit restore uses `POST /v1/sessions/{id}/worker-workspaces/{workspace_key}/restore` returning `restored`, `incarnation`, `unavailable_files`, and `substituted_files`.
- **Roster, actions, navigation, and view context.** `GET /v1/workers` adds `scope=family` and `parent_worker_name`; worker detail adds `rounds`. `ActionFact` (`kind: worker`) adds `state`. `NavigationReference` adds `workspace_key` and `unavailable_reason` (`workspace_cleared`, `workspace_gone`). Project view reports add `workspace_key` and `incarnation` on `ViewReportPath`, the `preview` facet on `ReplaceProjectViewRequest`, and `worker_files` plus `ViewPath.worker_name` on `ViewContext`.
- **Additive persisted view fields (`durable-db`).** Persisted message navigation metadata (`source_context.view`) adds the optional `worker_files` list of `ViewWorkerFile` and optional `workspace_key` and `worker_name` fields on `ViewPath` (where `root_id` and `path` were already required). Existing stored rows decode unchanged without migration, and published builds ignore the new optional keys.

Responses remain additive-friendly: Den ignores unknown properties. Request object schemas are closed so unknown fields cannot silently change intent. Do not create multi-version adapters between co-shipped components.

The Linux launch broker's descriptor-slot layout is co-shipped native `bundle` wire, not persisted state or agent vocabulary. Its optional layout preserves explicitly closed inherited slots across descriptor transport; an omitted layout keeps all supplied slots open. The engine relay and broker move together, with validation and actual-child descriptor invariants covering both sides. No store migration or OpenAPI consumer changes are involved.

The packaged `generation/vulkan-drivers.json` resource is co-shipped internal `bundle` data. Format 1 declares the closure's Mesa ICD paths. The inference host validates the exact shape and prepares process-local NVIDIA driver selection when needed. Its temporary ICD files are ephemeral and remain alive until their reader process exits; they contain no device settings or model state.

Health reports product, store, and schema revisions as distinct facts. Product SemVer does not stand in for the database schema version, and the Den cache revision does not stand in for either.

## User-repository overlays

`.paintedwolf/` content is committed alongside a project and can outlive one local installation. Format numbers express structural interpretation, while extension manifest/API ranges express host capability.

Prefer additive fields. If a breaking shape needs a new explicit discriminator, advance `overlay_format` in `overlay.yaml`, the desired-state format, or the lock format rather than guessing from keys. Retain an explicitly bounded older reader only where the format contract requires one.

The shared `ignores.yaml` document requires `overlay_format: 3` in `overlay.yaml` and document `version: 1`. The `findings` and `secrets` sections have independent entry validation. Retired `scan-suppressions.yaml` and `scan-ignores.yaml` files are refused without modification, regardless of the marker. There is no migration or dual reader. Host writes publish the format marker first and preserve other keys and comments; an existing ignore document without the marker is refused. Supported older overlays without ignore artifacts remain accepted.

Secret declarations are `user-repo` content governed by the project's existing `scan_config` trust surface, without separate per-entry device approvals. Editor and chat actions write the same repository declarations. Chat review handles are ephemeral, bounded host memory and never contain plaintext in checkpoint history. Private scanner value fingerprints are `durable-db` evidence in revision 1 and are never part of scan exports. Raw findings remain authoritative when classifications change.

`source-scope.yaml` is an additive `user-repo` artifact with its own document `version: 1`: every key is optional and an absent file declares nothing, so a project that predates it reads exactly as before.

Project overlays never hold device credentials or grants. `model-policy.yaml` has two distinct artifacts: the device file is `device-config`; `{project}/.paintedwolf/model-policy.yaml` is `user-repo` content under the primary root's `overlay_format` contract.

## Automated release compatibility

Both preview and stable publication compare against the newest stable release
recorded by the signed updater feed, GitHub mirror, or immutable activation
receipt, pinned to its source commit. Activation starts a permanent publication
boundary: a failed later step cannot make that version safe to redefine. Drafts, previews, and unpublished tags
cannot reset that baseline. Missing release history, mismatched source identity,
unchanged pack versions with changed bytes, workflow version or archive violations,
insufficient extension API declarations, and corpus mismatches block publication.
Published preview database revisions remain supported upgrade sources even though
they do not become the stable compatibility baseline.

The first release stages check channel progression, packaging versions, release notes,
and static corpus integrity before native setup or application builds. When publishing,
the candidate must be newer than every publication in its channel (or match the exact
tagged commit on a rerun after partial publication), and `RELEASE_BUILD` must
exceed every other published build across both channels; dry runs still reject downgrades
and reused versions at different commits. Signed pointers, all published GitHub releases, and immutable activation receipts
count; drafts and unactivated tags do not. Activation receipts retain obligations
when a GitHub mirror fails or a channel pointer later advances. SemVer 2.0 precedence applies to preview names: use dot-separated numeric prerelease identifiers (`-rc.N`) so multi-digit candidates sort numerically (`1.0.2-rc.10 > 1.0.2-rc.9`) across both release gates and the native updater.
Full database shape and upgrade rehearsal checks follow with the built candidate.

The native command cutover retires `paintedwolf.habit_redirect_match` in favor of
`paintedwolf.native_operation` and `paintedwolf.native_command`. The former
`USE_*_NATIVE` command-to-tool redirects are retired: supported native forms run
directly, and unavailable forms use `COMMAND_NATIVE_FORM_UNSUPPORTED`. The
retirement catalog records this lineage; it does not translate old facts or
restore retired rules.

Painted Wolf 1.0.2 shipped the OAR 1.0 candidate, whose rule documents name
their version with `oar` rather than `spec_version`. Extension packs written
for it keep loading: the pack inventory reads each candidate rule in the
published OAR 1.0 shape (`internal/oardraft`), leaving the file untouched. A
candidate rule that relies on something OAR 1.0 removed, such as a `transform`
effect, `overrides`, `enforcement: off` or a selector clause other than `tool`,
is refused on its own with a diagnostic naming the file; the rest of the pack
loads. `pw rules upgrade PATH…` rewrites candidate rules in place when their
author chooses. A release contract reads every candidate rule a post-v1 release
shipped and checks the result against the vendored OAR 1.0 schema.

The release controller is pinned to `refs/heads/main` and reads the selected candidate tree
(including [`agent-public-retirements.json`](../schemas/agent-public-retirements.json)),
so neither a tag push nor an older qualified source can select an older compatibility gate.
OAR fact signatures and rejection-code meanings (`category`, `emit`, `severity`) cannot change under a surviving name. Removed facts and
rejection codes require named successors in
[`agent-public-retirements.json`](../schemas/agent-public-retirements.json), and
retired names cannot return; retiring a vocabulary item with a named successor does not
force a major bump of `painted-wolf/platform`, preserving `^1.0.0` compatibility for
existing extension locks. Conversely, any pack whose `policy/*.yaml` requires a host fact
absent from the baseline release must advance at least a minor version and raise both its
`extension_api` and `painted-wolf/platform` floors above the baseline. These checks validate structured contracts; they do
not infer behavioral equivalence from display copy.

A retirement's successor is either a list of names that exist in the same vocabulary, or
an object such as `{"content_contract": "paintedwolf.markdown_note", "version": 1}` when
the meaning moves out of the vocabulary into a non-callable content contract. The object
must match an entry in the catalog's `content_contracts` map at its declared version.
Contract identifiers are dotted namespaces that never name a tool, and a released
contract stays declared at its version or later. A candidate's catalog uses format 2,
which adds the `theme_keys` and `virtual_roots` vocabularies. Released format-1 catalogs
still parse, so the records they published are compared unchanged.

The same check runs on every pull request through the release contract test
(`lycaon/test/contract/release`), against the newest stable tag merged into the
candidate. A checkout without release tags fails that test rather than skipping it.

### Release coverage

Product versions identify publications. Other identities advance only when their
own contract changes, and at most once between publications. An additive configuration field does not require a new
store schema, and a regenerated cache does not justify changing an archive format.

| Surface | Independent contract | Automated assurance |
|---|---|---|
| Product and packages | `VERSION`, `RELEASE_BUILD`, native projections, channel | Early checks require channel advancement, globally increasing builds, matching package metadata, and release notes. Source tags and exact-commit qualification are mandatory. |
| Main store and migration history | Revision plus canonical shape; immutable migration IDs and checksums | Every published post-v1 corpus must remain byte-for-byte identical to its tag and retain a supported schema identity. Early checks also preserve published migration IDs and checksums. Compiled migration registration validates complete routes; built-candidate preflight and upgrade/restore rehearsal validate actual stores. |
| Backups and recovery | Archive format, store identity, exact replacement scope, journal formats | Corpus integrity checks run early. Backup integrity, relocation, recovery, unknown-format refusal, and restart tests run during qualification; release rehearsal restores a released archive. |
| Worker branches and retained source | Worker metadata, seed/package manifests, promotion and rewind journals | Workspace, checkpoint, source-ledger, and promotion recovery tests preserve retained bytes and resumable operations. These formats are independent of product SemVer. |
| Project configuration | Overlay format, extension manifest/desired-state/lock formats, ignore document version | Every overlay a published release carried (each corpus's project overlay and the repository's own at each post-v1 tag) must still load through the shipped loaders; each new corpus records an example of every overlay setting (`lycaon/testdata/overlay-example/overlay-dir`). Format, transition, unknown-shape refusal, dependency-lock, and catalog publication tests run during qualification. Compatible stock updates are resolved against declared constraints. |
| Extension and suite releases | Pack version, suite version, extension API requirement | Early checks require changed pack/suite bytes to advance their own release identity and reject API regressions or unavailable capabilities. Suite membership has its own version; member content changes do not change membership. |
| Workflows and prompt content | Workflow ID/version, sealed archives, persona contract, prompt-unit identity | Early checks preserve released workflow bytes and archives. Persona, prompt rendering, bindings, and unit/catalog validation run during qualification. Copied prompt overrides need the explicit repairs above. |
| Agent and extension vocabulary | OAR facts, rejection codes, tool names/runtime prefixes, workflow terms, anchors, theme IDs, theme unit keys, virtual root labels | Early checks reject unnamed removals, retired-name reuse, changed fact/term signatures, and missing successors. Anchor contract changes advance the catalog's minor or major version as appropriate. |
| OAR language and authoring schemas | Vendored spec/capability version and pinned source digests | Vendor integrity, schema synchronization, conformance, and catalog tests run during qualification. A pack version does not authorize changing a language contract. |
| Den/host and native IPC | Generated OpenAPI, startup/document/decision protocols | OpenAPI evidence is retained against the pinned stable source. Drift, generated-consumer, native protocol, and platform tests run on the qualified commit. Co-shipped protocols move with both consumers. |
| Device settings and credentials | App-state/preferences formats, exact grants, identity and vault custody | Strict decoding, explicit updater format-1 conversions, unknown-journal preservation, app-state normalization, credential custody, and store-reset tests run during qualification. A database wipe is never their migration. |
| Update distribution | Feed schema, signatures, signing generations, platform/package manifests | Early reads verify signed channel pointers and retain every published public key, closed bridge, and signing/embedded generation. Registry, key-transition, manifest, platform, credential, immutable-publication, and replay checks gate later publication stages. |
| Browser/media artifacts and exported findings | Timeline/archive and findings format versions | Archive reader/writer, retained-reference, and output-format tests run during qualification. Stored artifact formats remain independently interpreted after an update. |
| Models, decisions, and ephemeral caches | Decision/catalog format, generated head identity, content revisions, cache schemas | Generation drift, native/head contracts, and invalidation tests run during qualification. Disposable data may be rebuilt on mismatch; recovery journals and retained source may not. |

The release controller performs the early structural checks for either channel
before application/native setup. Full qualification on the exact selected commit
supplies the behavioral and platform evidence; the early gate does not replace it.
Neither stage adds a human acknowledgement requirement.

## Extension identities

`extension_api` selects host interpretation and capabilities. A pack's `version`
is its semantic release identity; workflow versions separately pin resumable run
content. Catalog revisions identify captured effective content and configuration.
None substitutes for another. Content changes can move a catalog revision without
changing a pack version, while a version bump alone does not prove compatibility.

## Prompt overrides

Project and site prompt overrides persist independently of the bundled templates.
Their include paths, required persona sections, unit slots, and template variables
must be considered when changing prompt composition. A missing dependency fails
rendering; the host does not silently omit it. Validate an override against the
candidate's template graph before using it.

Overrides copied from 1.0.1 must remove includes of
`partials/coordinator-mode-investigate-progress.md` and
`partials/coordinator-progress-closure.md`. The host now composes progress
instructions through `shared/units/coordinator-progress-procedure.md` in the
`procedures` slot. Keep `{{ units.procedures }}` in the parent template instead of
including that unit directly, so its tool and surface eligibility still applies.
Overrides of `guidance/coordinator-report-document.md` must consume its structured
issue and retained-document variables instead of `drafted_synthesis`.

Command capability is three variables: `profile_command_mutation`,
`profile_command_external_exec`, and `profile_command_network_egress`. Each
states what the executor admits on that call: the tool profile under the
session posture, narrowed by the coordinator surface. An override that gated
external-program or network text on `profile_command_mutation` must use the
matching variable. `profile_has_terminal_capture` follows external execution,
and `shared/units/coordinator-progress-procedure.md` renders only while
`update_progress` is offered.

Unit front-matter `attaches` accepts the reach marks `command_mutation`,
`command_external_exec`, and `command_network_egress` in addition to registered
tool names, and selection evaluates against the reader's held reach set. The
shipped `native-edit-tool`, `http-operating-procedure`,
`coordinator-host-runner`, `secure-by-default-run`, and
`visual-show-the-design` units express their eligibility in `attaches` rather
than a whole-body conditional; a project or site override of a unit replaces its
front matter along with its body.

Reader-fact template variables are declared in
`config/packs/painted-wolf/platform/host/reader-facts.yaml`. Pack, site, and
project prompt overrides that reference an undeclared name in the reserved
reader-fact prefixes (`profile_`, `mints`, `receipt_kind`, `tool_check_`,
`runner_`, `agent_has_skill_`, `visual_show_`, `caps`) emit a load note naming
the template and variable.

### Writer and reader qualification

For a durable artifact, qualify each supported writer against the reader that will reopen its output. Keep representative bytes emitted by a published writer, the release commit, the triggering operation, and assertions about behavior. Exercise the current writer through publication and a fresh reader. A failed publication must leave recoverable input. When an interpretation changes, document the discriminator and the behavior of existing bytes, including copies and edits. A document-supplied version selects its grammar. The host derives authority from the operation and its current grants.

Session workflow composition stores authored YAML beside its resolved definition. Project publication writes the authored overrides with `workflow_format: 2` and validates predicates in those overrides against the generic gate kit. Inherited predicates come from the referenced parent. Released unmarked project manifests and session rows without authored YAML retain the flattened representation. The [v1.0.2 fixture](../lycaon/internal/workflow/catalog/testdata/v1.0.2/workflow.yaml) came from the released persistence test at commit `b6120abc30359d6ea98b6f32a3d10deed80066be`, using `TestPersistWritesFileAndDeletesSessionRow` and its `/hotfix-custom` trigger. Its build phase retains both the delegation closeout and verify gates.

New runs store their selected workflow definition in the same transaction as run creation. Existing runs without a snapshot resolve their recorded workflow ID and version. Workflow manifests describe execution. Each operation continues through the host's current authorization checks.

Revision 5 migrates `session_progress.content` into normalized `session_progress` (`document_version`, `next_item_seq`) and `session_progress_items` (`item_id`, `ord`, `state`, `label`) via `SessionProgressRows()`, staging non-checklist header text in `_session_progress_legacy_docs` before `DropReleased` retires `session_progress.content` so released Revision-4 stores reconstruct losslessly regardless of goal headers or label length. Retired `v1.0.2` progress host facts (`paintedwolf.line_count`, `paintedwolf.max_lines`) and rejection codes (`PROGRESS_NESTED_LINE`, `PROGRESS_TOO_MANY_LINES`) map to their row-DML successors in `schemas/agent-public-retirements.json`.

## Agent-public vocabulary

Structured tool names, `Code:` meanings, rule effects, theme tokens, and other model- or extension-authored ids are contracts because external text or content can name them.

Path addressing is agent-public vocabulary. Every attached root carries a label — draft projects label their scratch root `Draft`, and single-root projects still carry a mandatory label — and structured path fields and `cwd` address folders with it: a bare relative path resolves in the session folder (the root the session currently addresses unqualified paths against), and `@<label>/relative/path` addresses any other attached folder. The virtual labels `@scratch` and `@output` are host-owned prefixes in the same grammar, and no attached root may carry a virtual root's label. Command source (`command`, `verify`, and `terminal_open`) no longer expands `@` addresses; the shipped `v1.0.2` unquoted `@scratch` / `@scratch/<path>` command-operand form (in any letter case, as an argument or redirect target) is retired and refuses before execution with `COMMAND_SCRATCH_OPERAND_RETIRED`, naming `"$scratch"` or `"$scratch"/<path>` as its successor. `@scratch` remains a virtual root in structured path fields and `cwd`.

- do not reuse a retired id for a different meaning;
- mark it deprecated and name a successor;
- keep the transition explicit in the defining catalog or schema;
- remove the old path only under the published retirement rule.

Free-form display copy is not agent-public vocabulary. The structured id behind it is.

## Device configuration

Provider credentials, device model policy, extension desired state, exact grants, and application state are not contained in `store.db`. Deleting the database must not silently erase or reinterpret them.

Local model activation history and device selection are device configuration; the authenticated payload bytes are reacquirable content. Model-store journal format 1 authenticates each revision with host-trusted Ed25519 keys. A revision identity cannot be rebound to different contents, and collection or repair cannot remove a revision while a runtime holds its lease. Database deletion does not reset model activation or trust.

A local model bundle contains `manifest.json` and explicitly named payload files. The manifest is bounded to 128 KiB and rejects unknown fields and trailing content. Its signature covers the `paintedwolf-model-manifest/1` domain and the canonical `SigningBytes` representation. The bundle supplies a key identifier, never a new trust authority. Import verifies that signature before opening payloads, then checks each declared size and SHA-256 before activation. Payload names are single safe path components; `manifest.json` is reserved. Activated revisions hard-link verified content inside the store, avoiding a second model copy. Importing a valid bundle establishes artifact integrity, not runtime compatibility or model quality. Published payloads are read-only. Routine lease and readiness checks inspect the revision seal, size, and modification time without scanning model contents. A lease audit hashes the actual pinned revision, detects same-size corruption even with unchanged timestamps, and supports cancellation. Repair replaces damaged inodes only after readers release their leases.

The model release-key registry is a co-versioned application resource, separate from downloaded model bundles and mutable device state. Format 1 contains `format: 1` and a `keys` array of `{id, public_key}` entries, where each public key is a base64-encoded Ed25519 key. The decoder bounds the registry to 16 KiB and 16 distinct keys and refuses unknown fields, formats and trailing content. Key rotation ships through the trusted application distribution.

The host identity key (in the `host-identity` namespace of `credential-vault.age`, migrated from legacy `host-identity.pem`) is device configuration too. A store reset keeps it, and backups neither carry nor restore it: a backup restored on another machine becomes a new host with the same people. An unreadable key stops startup rather than silently minting a new identity. The people who author durable facts live in `store.db` and travel with it.

Native update preferences are device configuration too. The unversioned `{checks_enabled, channel, rollout_bucket}` record that 1.0.x clients wrote has one explicit migration to `updates/preferences.json` format 2: `checks_enabled` becomes `automatic_updates_enabled`, which governs discovery, background download, and lifecycle installation, so an existing opt-out remains off; channel and bucket are unchanged. Unknown versions and malformed records are refused without overwriting them. Per-installation operational records live under `updates/installations/<path-sha256>/`, keyed by the canonical application path, and the device-wide `updates/feed-state.json` records the newest signed pointer timestamp accepted per feed. Unknown ephemeral records (`ready.json`, `rejected.json`, `feed-state.json`) are quarantined unchanged and rebuilt; an unreadable preference file disables automatic updating for that run without being rewritten. Update archives are ephemeral, but an unresolved activation journal is recovery-critical operational state and cannot be cleared as a cache. An `update-state.json` journal written by a 1.0.x client is reconciled against the running product version: it completes only when its target or a newer version runs, and it never manufactures staged bytes or missing artifacts.

Credential-file evidence is `device-config` in the additive `credential-file-evidence` vault namespace. Each project entry uses format 1 and retains admitted bindings encrypted across restarts and database resets. File discovery establishes active bindings; removed bytes remain retired project evidence. Unknown formats or fields are refused without mutation. Explicit project deletion removes the entry; backups and diagnostics exclude it with the credential vault.

Security-sensitive grants remain exact. A socket-path grant must not widen to its containing directory during evolution. Credentials stay outside backups and diagnostics regardless of format version.

Socket grants separate saved intent from live authority. The optional
`socket_binding` in device approval grants, and `binding` in the existing durable
checkpoint plan's `ApprovalSocketTarget`, record an enforcement mode and an
opaque instance ID. These are additive receipts in existing configuration and
JSON plan records; no SQL schema changes or rewriting of old rows is involved.
The retained descriptor or private socket alias and its ownership leases are
ephemeral capabilities, never backup or restart recovery data. A missing, unknown
or released retained instance ID preserves the grant record
as unavailable and requires a fresh approval. An unknown enforcement mode refuses
loading without mutating the saved data. Reading saved intent never recaptures a
pathname.

Saved macOS kernel-pathname grants keep that interpretation, including an absent
mode, and remain visible as unavailable intent. They cannot authorize a new
confined launch or native dial. Fresh socket approval requires retained-object
mode and a live instance ID on both Linux and macOS. There is no automatic
recapture or migration of saved path intent into live authority. Mode and
instance enter permission keys, action digests and grant IDs, so service or
engine restart cannot reuse an unexpired stale approval.

`{{paintedwolf-socket:/absolute/path}}` is additive agent-visible launch
vocabulary. Its URI path is percent-encoded when necessary. The reference must
occupy a complete argument or environment value and requires the invocation's
reviewed live socket binding. Expansion occurs after command-language evaluation
and before the final exec vectors are captured. Ordinary path operands, embedded
source, executable selection and environment keys are never rewritten. Native
socket arguments retain their ordinary path shape and their host-mediated dial.
The `unix-url:` selector formats the bound stream endpoint with a `unix://`
prefix. On macOS, `unixgram:` preserves Unix datagram message boundaries;
Linux retains its existing Unix datagram refusal. Each form uses the same
reviewed socket object; the default selector is a stream.
No database or wire fields change, and ephemeral endpoints are not backup data.

Native exact Unix-socket requests on a platform reporting no retained-object realization are refused with the existing structured socket-path refusal and an approved service-endpoint recovery route. This is the Windows socket contract and changes the previous native pathname-dial behavior. Existing saved socket intent and credential/token data remain; there is no pathname fallback, implicit rebinding or new durable wire shape. The unavailable realization and recovery are structured refusal facts rather than inferred error prose.

Native HTTP's local-service secret recipient and captured-token issuer identity
include that same retained binding. Existing credential and token data stays
intact; a different bound recipient cannot inherit a pathname-only release
lease and uses the existing fresh-approval or service sign-in route.

Managed cookie jars are `device-config` protected values. Their unversioned
`cookies` JSON envelope gains the optional per-cookie `native_issuer` receipt,
an opaque retained-binding identity written only by an actual response's
Set-Cookie. Existing entries without it remain readable and retain all values
and attributes; sending them to a retained socket requires invocation-only
secret disclosure until that issuer reissues them. A receipt never restores a
kernel capability, and loading or approving disclosure never rewrites it. The
per-invocation delivery filter and issuer-review fact are ephemeral host facts;
no SQL schema, public wire shape or generated consumer changes are involved.

The private approval authority deltas are not the co-shipped API option shape:
`wireApprovalPlan` projects presentation and decisions without their binding IDs
or kernel handles. Public grant inventory keeps its existing unavailable state
and fresh-approval route. Public schema descriptions of matching must reflect
the host binding contract; any wire shape change still follows OpenAPI bundling
and generation for all consumers.

The worker placement registry (`worker-placements.json`, format 1) is `device-config`. It names worker branch folders on other volumes for this device, whose paths mean nothing elsewhere, so backups exclude it and a database wipe does not reinterpret it. An unknown format is refused without mutation. `worker_jobs.workspace_relpath` keeps its logical `worker-branches/<key>/<job>` address, so no store row holds a volume path and the column's shape is unchanged: a branch with no record lives in the state folder, which is also where restore on another device puts it. A tree in the state folder wins over a record. A store reset removes the branches it can reach and leaves records for absent volumes, which keep their folders until they return. Each placement folder carries a `placement.json` marker on its own volume, which is what makes it available; a bare mount point left by an unmount is not. Placement folders hold `ephemeral` sealed trees and retained unsealed work under the same rules as `worker-branches` in the state folder. A placed branch also keeps its layout record under the logical address, so backups retain it while the volume is absent.

Native update `ready.json` format 2 records the exact prepared bundle path and a nullable offer confirmation. Its strict format-1 decoder retains the legacy prepared path and confirmation. `transaction.json` format 2 also names the prepared path; its strict format-1 conversion first saves the original record under `receipts/<id>-format-1.json`, then atomically publishes the converted journal. Unknown journals remain untouched. New preparation names include the account UID, so accounts sharing an application cannot remove each other's preparation. The installed bundle and its parent directory provide cross-account inode locks; private journals never cross account boundaries. The permanent profile-wide `feed-state.lock` serializes replay-state reads, quarantine, and writes. `records.lock` serializes ready, rejection, and journal mutations. Lock files are never replaced or removed during normal operation.

Secret-release leases use `secret_recipients` and a witness bound to that exact recipient set; a destination-only lease cannot establish recipient authority. Startup refuses incompatible entries, including expired ones, and leaves the entire approvals file unchanged. Its error identifies the file and either the invalid YAML line or the invalid grant ID.

An unknown `approval_posture` likewise stops startup with the file unchanged, and the error names the file and the token; correct it to `light`, `balanced`, or `strict` and restart. It is never read as the default, which would quietly lower an ask-line someone chose.

To recover, make a private copy of the reported file, remove only the affected `category: secret` entries from its `grants` list, and restart. Preserve the other grants, rules, posture, and preferences. The next secret release requires a new approval for its exact recipients. Do not translate destination strings into recipient authority or delete the approvals file or database to recover.

## Ephemeral data

Portable Python's former `portable-python/approvals/continuation.json` is ephemeral.
Its entries described approvals for guests in a running host process. Upgrades
discard that state and ignore any leftover file. The file can be deleted.
Historical `approval_lease_id` values in retained admission receipts remain
readable as identifiers for the original decisions.

Search indexes, web indexes, source-observation indexes, model and pricing feeds, downloaded extension bodies, browser cache, debug logs, scan scratch, sealed worker branch trees, and unclaimed staging data can be cleared and rebuilt. A worker branch tree is rebuildable only once its overlay is sealed at completion; the baseline and overlay manifests that rebuild it are source history, not scratch. Retained project attachments, artifacts, tool-result spills, and source history are not scratch. The local-data API defines the closed bucket inventory; Den projects it rather than carrying a duplicate list.

Session scratch (`session_scratch`) is clearable chat working data, not a cache: nothing rebuilds it, and transcripts may name its files. Every chat and worker has a private folder under the host's scratch root. A folder lives until its chat is deleted or a person clears the bucket; clearing keeps the folder of any chat with a turn or process in flight. Scratch is excluded from backups and removed with a store reset.

Ephemeral does not mean unbounded or invisible. Each cache still needs a lifecycle controller, size/retention policy, clear operation, and an explainable unavailable state. Restore pre-images are held to the same rule: the registry names them, measures them, and reclaims the ones no transaction still needs.

## Backup & restore

A backup captures the durable local installation, including retained project host bytes, source-history objects, draft workspaces, and rewind checkpoints. It excludes what must be reacquired or configured separately: credentials, MCP definitions and OAuth state, extension desired state, daemon and live process tokens, caches, and code-loading control-plane files. Provider metadata, device model policy, approvals, limits, scanner/review settings, project trust settings, and application preferences are durable user choices and are restored.

The archive contains a manifest with format, product and schema versions, a digest of the store shape it carries, exact replacement scope, file kinds, permission bits, sizes, and hashes. Creation and upload stream through disk, so archive size does not become process memory. The host stages and validates the entire archive, including SQLite integrity, before it snapshots any live replacement path, then creates recovery copies and publishes a restart marker. Startup applies the staged snapshot before opening the store; a failed apply leaves the process unavailable, records progress for safe resumption, and retains the recovery copy. The declared replacement scope is exact: it never merges unknown leftovers within a restored directory. Nested regular files, executable bits, and symbolic links in draft workspaces round-trip without following link targets into the archive.

Export and full restore check retained file references from the captured database against the archive inventory: stored source revisions, model and evidence bodies, live artifacts, retained attachments, transcript spills, and worker baselines must be present. Metadata-only revisions and deleted artifacts do not require bodies. If concurrent deletion or a changing file prevents a complete capture, export fails without publishing an archive; retry after active changes finish. This check does not pause the engine or promise a single filesystem-wide instant.

Upgrade recovery points use the same self-contained durable scope as manifest-backed directories under `upgrade-recovery/{UUID}/`. With the installation lease held and subsystem writers absent, the database and its WAL use copy-on-write clones where supported. Otherwise, a normal SQLite checkpoint folds committed WAL frames into the source before a sequential database copy; checkpointing preserves committed history even if capture is interrupted. Capture checks the copied revision and shape and records file hashes; streamed database bytes are hashed during copying and independently checked by the atomic file writer before capture reuses that verified digest. It does not repeat a full scan of obsolete source data: migration validates the final database before commit, and restoration validates structural SQLite integrity and foreign keys before installation, retaining an exhaustive background audit obligation. Concurrent export snapshots retain the SQLite online backup and integrity-check path. Regular payloads use kernel copy-on-write clones on supported filesystems. On Linux, canonical read-only source-content objects use hard links when cloning is unavailable; mutable files and cross-filesystem bodies use a checked streaming copy. Shared source objects retain their original read-only modes and remain available after live-store collection. Each retained file and the complete manifest have integrity digests. Local recovery does not use public ZIP transfer caps and never depends on live-body retention. Free-space checks reserve database work and metadata on clone-capable volumes, or the independently copied payload and metadata when cloning is unavailable. Same-volume immutable Linux source bodies add metadata rather than another payload allocation; restore still reserves independent materialization. A capture stays in the temporary namespace until its payload, manifest, and recovery descriptor are synced, then one directory rename publishes them together; an interrupted capture is reclaimed on the next locked startup, a matching retry reuses a published snapshot instead of copying again, and a pending point targeting another app version is detached before subsystem writers start.

A backup must identify the current schema or a recognized released schema with a complete upgrade route. Its manifest identity and extracted store are validated independently, only the staged copy is upgraded, and current shape and retained references are checked before live state is replaced. An imported `history-retention.json` is suspended in staging and its checksum updated, so another device's deletion policy cannot start removing local history without review; malformed retention data rejects the archive before any live replacement. A manifest is a claim, not the bytes. Product version travels with a backup as provenance and is not a gate: two builds with different product versions and one identical shape are equally restorable.

The archive always names its SQLite payload `store.db`. An internal restore marker maps that payload to the configured local database filename; archive metadata cannot choose the destination. Recovery pre-images preserve the configured database and its journals under canonical archive names. Native transfer journals are local operational data, excluded from exports and reclaimed on startup by process lock and recorded file identity without touching active transfers.

Restore progress uses an optional version-1 `.restore-progress.json` cursor inside its staging directory, bound by SHA-256 to the immutable restore decision. Checkpoints contain a completed-operation count, so their encoded size stays independent of the file inventory. Files are installed, synced, and verified before advancing the cursor; checkpoints occur after 64 files or 16 MiB, with large files checkpointed immediately. A process interruption can replay the partial batch and the file being checkpointed. Existing markers with explicit applied paths remain valid, older binaries safely replay work when they ignore the cursor, and reported failures retain the full applied set in the original marker. An unsupported, malformed, mismatched, or out-of-range cursor is ignored and replays the validated decision from the beginning. A checkpoint whose installed content no longer matches also replays; actual filesystem access or I/O failures preserve their operational cause. The optional cursor never overrides or repairs an invalid restore decision.

A failed apply is not a dead end. The marker records the failure, so the boot enters recovery mode and an explicit restore, recovery snapshot, or start fresh replaces the stuck transaction instead of being refused as a pending restart. The pre-image that transaction displaced is kept.

Pending rewind journals belong to the installation. Their durable references resolve
inside the restored checkpoint tree, independent of the original configuration
directory. Restore validates journal identity and required bytes before publication;
external project roots keep their explicit project identity.

Transcript export is a separate portable representation of one session and is not a backup of host state.

## Internal code

Internal packages that do not leak into a sticky surface can be reshaped directly: rename and update callers without an alias forwarder, delete dead implementations, and let tests and docs follow the intended design. The moment a shape crosses into the main database, OpenAPI, a project overlay, an extension schema, or agent-public vocabulary, use the matching class above.

## Invariants

- Every persistent artifact has an explicit compatibility class.
- Database baselines and wire synchronization move with their consumers.
- One artifact has one class even when several operations reference it.
- Rebuildable cache identity may outlive its evictable bytes; durable history keeps the bytes it names.
- Version fields keep distinct meanings.
- Breaking evolution is explicit, attributable, and recoverable.

### Progress result summary

The agent-public `deliverable_closed` result field is retired. New results use
`closed_item_ids` for the changed rows and a computed snapshot `summary` for
current state. Completed and explicitly not-pursued work remain distinct.
Retained transcript results keep their original bytes; this does not change
persisted checklist documents or their revisions.
