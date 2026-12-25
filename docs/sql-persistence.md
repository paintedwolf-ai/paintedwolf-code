# SQL persistence

The main SQLite store is the durable fact base for sessions, workflows, evidence, projects, authorization history and their projections. This page explains lifetime relationships, transaction rules and recovery posture; `schema.sql` is the source of truth for the exact shape, and its comments describe individual tables.

This page uses **lifetime parent** for the row or aggregate that determines a child's retention and deletion. **Subsystem owner** keeps its narrower architectural meaning: the Go subsystem authorized to state the outcome of a complete operation. See [Subsystem owners](architecture.md#subsystem-owners).

**See also:** [Compatibility](compatibility.md) · [Architecture](architecture.md#facts-projections-and-caches) · [Projects](projects.md) · [Prompt assembly](prompt-assembly.md) · [Authorization](authorization.md)

**Machine truth:** `lycaon/internal/db/schema.sql` · `lycaon/internal/db/`

## Store topology

The host uses one durable SQLite fact database, one rebuildable web index and content-addressed object stores. Project identity partitions records inside the fact database rather than splitting it into files: prompt admission, session trees, workflow state, source effects, authorization, artifacts and project deletion cross those boundaries in transactions. Per-project shards would replace foreign keys and atomic commits with routing tables and recovery sagas, and would make cross-project home, search, backup and cost views fan out over an unbounded number of files.

Large bytes are content-addressed objects beside SQLite, not table rows. A rebuildable index is never the only copy of a durable fact.

### Store claim

The claim (`internal/hostlock`) records the identity of the engine's lock file and store file. A job that judges files by database rows is only correct while the store path still names the same files; a renamed or replaced data directory breaks that pairing. The serve loop stops the engine when the claim is lost, and destructive maintenance (blob reclaim, orphan sweep, source object maintenance, store-coupled reconcile) verifies the claim first and refuses without it.

A missing row proves nothing about a file: the store may be new, or an older copy than the files beside it. Files kept outside the store are therefore removed only when the store records that their subject ended, or holds a `removed_records` row for it. Triggers write that row whenever a session, worker job, worker or scan is deleted, cascades included. A file whose subject the store has never held stays.

## Driver and connection policy

The repository uses one SQLite driver and one store handle, so pragmas do not vary by package. No package opens its own connection to the store: a second opener would bypass transaction composition, schema checks and maintenance coordination.

There is one writer and a bounded pool of read-only readers. The writer uses immediate transactions, so a read-then-write operation queues before it reads and cannot fail on a stale-snapshot upgrade. Readers are read-only at the connection level, so a misplaced mutation fails instead of escaping serialization.

The writer runs `synchronous=FULL`: each commit is synced before it is acknowledged, because document replicas drop their pending copy once a save is acknowledged ([SQLite's synchronous guarantees](https://sqlite.org/pragma.html#pragma_synchronous)). Checkpoints bound the WAL; they are not the durability boundary. Live checkpoints are passive and never wait for a reader, so a long read affects WAL size, not writer availability. Truncation happens only at orderly shutdown, after readers drain. The clean-shutdown marker and that final truncate hold a time reserve of their own, and the desktop shell waits out the engine's declared shutdown budget before a hard kill ([Den](den.md#quit)).

### Integrity and quarantine

Startup checks schema and recorded health without scanning history; SQLite recovers committed transactions from its WAL, so a force quit alone does not establish corruption. After an unclean shutdown, integrity and foreign-key checks run in the background once serving starts. An interrupted audit stays pending; it never counts as a pass.

Confirmed damage writes a quarantine record bound to the physical database file, so it survives restart and a replaced store does not inherit it, and the app restarts into the recovery surface. The tradeoff is deliberate: the app serves before a whole-file audit completes, relying on SQLite's crash guarantees rather than treating a full scan as crash recovery.

A missing database is damage too when the work it described is still there. If `store.db` is missing or empty while a store-coupled directory holds files, or a journal remains without its store, startup refuses to create a new database and opens the same recovery surface. A new installation, or one that holds only device configuration, starts normally.

## Schema

The engine embeds [the schema version lock](../lycaon/internal/db/schema_version_lock.json) as its revision. Bundle smoke tests, corpus boots and upgrade rehearsals compare that revision with a running store.

`schema.sql` is the complete fresh target: tables, indexes, triggers, views, foreign keys and full-text hooks. Authored tables are `STRICT`, JSON columns validate at the storage boundary, money is integer nano-dollars, and every foreign-key child used by cascade has a leading index so deleting a parent never becomes repeated table scans.

The schema is organized around lifetime parentage:

- projects are the lifetime parent of roots and project-scoped records;
- sessions are the lifetime parent of messages, workflow runs, evidence and child sessions;
- workflow runs are the lifetime parent of phase and obligation state;
- authorization contexts are the lifetime parent of their event chains;
- projections keep a stable source identity back to their authoritative fact;
- people outlive every row that names them: person references never cascade, and the host owner cannot be deleted.

A relationship with its own meaningful lifetime is explicit; a child that is meaningless without its parent gets a foreign key and a deletion policy.

Schema changes follow the one [schema change rule](compatibility.md#schema-changes); the refusal of unknown shapes is in [Compatibility](compatibility.md#main-store-durable-db). In short: a listed revision advances once with one adjacent step, an unlisted one changes in place with a re-seeded candidate fixture, no dual reads, and unknown or newer shapes are refused without mutation.

### Marker versus shape

The store marker is fixed, so it separates a Painted Wolf store from an unrelated file and nothing more. Shape (the tables, columns, indexes, triggers and views read back from the store and compared with `schema.sql`) decides whether a store can be served, and it is checked wherever a store is accepted: at boot, when staging a restore, and before a recovery snapshot is offered. A gate that checked only the marker would publish a store the next boot refuses.

```mermaid
flowchart LR
    O[Open store] --> V{Baseline: version and shape}
    V -->|matches| C{Previous shutdown clean?}
    V -->|differs| R[Recovery mode]
    C -->|yes| Q[Ready]
    C -->|no| I[Background integrity check]
    I -->|valid| Q
    I -->|invalid| R
```

Recovery never attempts heuristic repair. A store that is incompatible, or that this process cannot open at all, reaches one recovery surface with restore, recovery snapshot and start fresh, not a retry that would fail identically.

## Transaction boundary

The highest-level operation that needs atomicity defines the transaction. Lower repositories accept the transaction interface and never begin or commit on their own.

| Operation | Atomic facts |
|---|---|
| Prompt admission | Submission, queue position, turn and run identity |
| Workflow transition | Current phase, obligations, checkpoint state, event |
| Authorization decision | Decision, hash-chain event, released or denied action |
| Session deletion | Session tree, child workflow state, evidence, projections |

Long external work (provider calls, commands, scanning, filesystem copies) never runs inside a transaction: persist intent, release the writer, do the work, then commit the observed result under a revision check.

### Command and query paths

Domain stores expose separate command and query ports. A command encloses its precondition read, compare-and-set, fact writes, projection marker and outbox append in one writer transaction, and returns the committed result assembled inside it. A command is never declared successful by reading the read pool after commit: a WAL reader may legally hold an older snapshot, and a delayed projection cannot turn a committed command into a failed one. Outcomes are explicit: committed with result and revision, rejected or conflicted before commit, commit outcome unknown, or committed with a projection pending. Only operations with an idempotent identity reconcile an unknown outcome; retrying an unkeyed mutation is not recovery.

Session entries order immutable transcript slots. Rewind removes an explicit suffix and the turns linked to its messages by submissions or settled model outputs.

Revisioned rows use compare-and-set: a zero-row update is a conflict, not success. Queries live with their domain repository, order lists deterministically and cap SQL candidates before any in-process filtering. Values are always parameters; dynamic SQL choices come from typed code, never user text.

## Facts and projections

A table is a fact only if losing it loses user history.

| Shape | Recovery rule |
|---|---|
| Turns, attempts, settled model outputs, tool receipts, worker results, workflow runs, evidence, authorization events | Durable facts; retention or deletion is explicit |
| Human and host message payloads, session entries | Durable transcript facts; rewind deletes an explicit suffix |
| Model-backed message fields and worker activity rows | Read projections, repairable from settled outputs and worker results |
| Search rows, compaction views, derived counts | Rebuildable projections; canonical facts remain |
| Content blobs | Referenced bytes are durable; only unclaimed objects are reclaimable |

Projections update in the source transaction when cheap and deterministic; otherwise the source writes a durable repair marker. Streaming is deliberately different: in-flight text patches the message in place without an outbox event, and settlement records the final output once in immutable `model_outputs` before projecting it. Startup repairs only settled outputs missing a projection; it never replays a whole transcript.

This is a fact-plus-head design, not event sourcing: small mutable heads answer current-state questions, immutable attempts, outputs and receipts preserve what audit and recovery need, and nothing replays whole history at boot. A retry creates a new fenced attempt under the same semantic turn or worker job.

Workers follow the same rule. A small job head schedules, every claim is a fenced attempt, and each job has one immutable terminal result. A worker call appears in its parent chat as an ordinary activity row, projected after the result commits; a projector failure leaves a pending delivery, not a failed worker. What happened to a result's changes (landed, set aside) is recorded separately from the result itself.

Prompt compaction stores a view over canonical messages and never rewrites them; an edit or rewind of covered history invalidates the view. Authorization events are append-only and hash-chained, and the decision event commits with the action state, so an allowed action cannot exist without its recorded authority ([Authorization](authorization.md#authorization-ledger)).

## Lifetime, deletion and maintenance

Deletion follows declared lifetimes, not a hand-kept list in each handler. Foreign keys cascade ordinary children; the session-tree deletion handles records whose lifetime differs: search identities become tombstones, authorization contexts are sealed, project revision history survives deleting a chat, and artifacts survive until explicit artifact or project deletion. Project deletion first resolves sessions, worker branches and filesystem state through their subsystem owners; SQL cannot pretend those external resources are gone.

Maintenance never runs on the boot path. A supervised runner deletes in bounded batches, removes only operation receipts and unreachable projections after the journal retention period, and never ages out user history. Failed and interrupted file operations keep their recovery records regardless of age.

### Read boundaries

Reads bound their work by the result they return, never by the size of history:

- completeness and aggregates are maintained by the transitions that change them, not searched for;
- lists are keyset pages over a global order, and a cursor excludes rows inserted after the first page;
- filtering happens before hydration, and an existence check is a scalar;
- long transcript and execution reads seek on indexed boundaries, and startup recovery drains indexed pending pages instead of walking history.

Explicitly opening a full history (Walk, export) still costs what was asked for.

## Source snapshots

A source snapshot is an immutable manifest over admitted files, stored as content-addressed chunks so an observation replaces only the chunks that changed. Snapshot growth follows changed chunks, not files times snapshots. Identity covers path, content digest, size and mode; modification time only speeds up freshness checks. A snapshot also records the directories its walk did not enter and why, so coverage gaps stay visible.

Snapshots are keyed by canonical root, so two projects over one tree share them; detaching a root or deleting a project releases the snapshots of roots no project still attaches. Garbage collection rechecks references inside the writer transaction, capture pins protect what a capture is still using, and maintenance defers rather than wait on a capture.

## History retention

Every durable-history class defaults to keeping history forever. Age and byte-budget modes are opt-in per class in storage settings; task text, credentials and user artifacts are outside automatic pruning. Pruning runs in bounded batches, skips anything busy, referenced or protected, and keeps tombstones. There is no combined quota that silently makes artifacts, attachments or source history disposable.

## Backup and recovery

Backups use SQLite's online backup API and are verified before publication; WAL sidecars are never copied. Before an application or schema change, startup captures a self-contained recovery point; a capture failure leaves the live store untouched.

A backup is the durable installation minus what must be reacquired or configured separately: credentials, MCP definitions and OAuth state, extension desired state, live process tokens, caches and code-loading control files. Durable user choices such as approvals, limits, preferences, imported detection packs and the person's own rule lists are restored. A backup from an earlier format says nothing about device files it could not hold, so restoring it leaves those as they are. The manifest records the format, product and schema identity, exact replacement scope and file hashes; a manifest is a claim, and the extracted bytes are validated independently.

Restore never replaces blindly. The host stages and validates the whole archive, including SQLite integrity and retained references, upgrades only the staged copy from a recognized released schema, creates a recovery copy, and applies the snapshot at the next startup. An interrupted or failed apply continues at a later startup from the staged decision and what is on disk; recorded progress saves work only where the disk confirms it. The restore is complete once the removal of its marker is durable, and staging left behind is cleaned up at a later startup. A failed apply is recoverable: recovery offers restore, a recovery snapshot or a fresh start, and keeps the pre-image the transaction displaced. Which builds can restore a backup: [Compatibility](compatibility.md#backup--restore).

The application captures recovery snapshots for upgrades; it does not schedule backups. Device backup belongs to the operating system or the person's backup service.

## Generated access

Generated query code (`./task db:sqlc`) serves static SQL that maps cleanly to domain types. It never replaces the operation-level transaction boundary or becomes a second schema source; dynamic search, multi-step transitions and maintenance stay handwritten.

## Invariants

- `schema.sql` is the complete fresh target; schema changes follow [compatibility](compatibility.md#main-store-durable-db).
- One operation controls each transaction, and external work never runs under the writer.
- Command results come from the writer transaction; query freshness never decides command success.
- One writer serializes all mutations; no package opens its own connection.
- Store shape, not the marker, decides whether a store is served; unknown shapes are refused without mutation.
- Durable facts and rebuildable projections stay distinguishable; deletes follow declared lifetimes.
- Files are deleted on the strength of database rows only while the store claim verifies.
- A project's files and drafts are deleted only by its recorded removal. A project the database does not list proves nothing, because the database may be new or older than the files.
- Maintenance and in-process filtering are bounded before reading user-scale data.
