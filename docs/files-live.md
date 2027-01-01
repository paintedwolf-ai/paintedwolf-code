# Live source and history

The host owns every file a project shows: its bytes, its history, and what is changing it now. This page covers how changes are observed and recorded, and why an open document is the one truth for person and agent. The [Files stage](files-stage.md) presents it.

**Machine sources:** [`internal/projectsource`](../lycaon/internal/projectsource) (ledger, lifecycle, walk), [`internal/editordoc`](../lycaon/internal/editordoc) (shared documents), [`internal/repochange`](../lycaon/internal/repochange) (watching), [`internal/sourcecatalog`](../lycaon/internal/sourcecatalog) and [`internal/sourcescope`](../lycaon/internal/sourcescope) (inventory and admission), [`internal/agentpresence`](../lycaon/internal/agentpresence) · `/v1/projects/{id}/source/**` in [`docs/openapi/paths/projects`](openapi/paths/projects) · `source_changed` in [host-contract.md](host-contract.md#topics)

---

## Source history

Source history explains work, independently of Git: who changed this file, in which chat, turn and tool call, and what it held before. Git sees neither uncommitted states nor chats, and a project need not be a repository. History is a sparse, durable fact model, not a second repository index.

```mermaid
flowchart LR
    action["Source operation<br/>one causal action"] --> effectA["Effect 1<br/>before → after"]
    action --> effectB["Effect 2<br/>before → after"]
    file["Logical source file"] --> versions["Immutable versions<br/>content + location + branch"]
    versions --> head["Workspace head<br/>current projection"]
    effectA --> versions
    effectB --> versions
    effectA --> walk["Walk<br/>ordered effects"]
    effectB --> walk
```

What it guarantees:

- **Identity belongs to the ledger.** A rename is a new version of the same logical file; delete and recreate at one path are two files. Git commits, rename guesses and path similarity never decide identity.
- **Endpoints are recorded, never reconstructed.** Every host-mediated mutation records exact before and after versions at the mutation boundary, so Walk and the version list never rebuild history from the live path or the disk.
- **Every retained state is selectable**, including a file's state when tracking began. A version no effect produced names no actor, which is a different claim from an empty action.
- **One clock.** Versions, effects and observed Git movements share the project's source-history clock, so the version list and Walk share one order and one paging cursor.
- **Authorship is fixed at acceptance.** Text operations carry actor, session, turn and tool call when the document accepts them, and a save links every contribution to one physical effect. Saving never reassigns authorship.
- **Tracking is sparse.** Durable identity starts only when a file is opened, tracked, changed through the host, or observed changing during a [command observation window](#command-observation-windows), so growth follows work someone could later ask about.
- **Metadata outlives bytes.** A version too large, binary or not captured keeps its actor and operation, endpoints report availability, and current bytes are never shown as historical ones.
- **Reconciliation is idempotent.** A crash between disk and history can lower attribution quality but cannot hide a change to a tracked file.

History records work; it is not a backup. Recovering whole entries belongs to [lifecycle history](#file-and-folder-lifecycle).

**Git is understood, never depended on.** Each stored body carries its Git blob ids, so a version can say whether it matches `HEAD`. Observed ref movements become recorded transitions on the same clock, classified from the reflog; a movement the reflog cannot explain is `unknown`. Pins copy each root's last observed Git position. Only the **Since last commit** comparison reads the repository live, and it records nothing.

### What a version belongs to

A project has one trunk, a branch per registered worktree, and a branch per write worker. Versions and editor documents name their branch by identity, never by the physical workspace id, so moving an attached root never forks a draft. A worker branch inherits the trunk's identity for paths it has not touched, and a promotion lands the worker's bytes on the trunk still naming the worker.

### Command observation windows

A host-mediated write records itself; an external program's writes can only be observed. Every program that launches an external process opens a **window**. While one of its processes is live, plus a short settle period, observed drift is attributed to that command, including untracked files its start inventory did not hold, such as a regenerated lockfile. A detached job that outlives the program is not observed, and when windows from more than one session are active the drift is attributed to nobody. The window also compares the folders outside the project the command may write, before and after, and records each folder's coverage as complete, partial or not observed; results carry it as `source_window`.

A window is provenance, not authorship: its effects stay `external`. They still stage with the session's commit, because an edit without the lockfile its build regenerated is a broken commit ([Git](git.md#commit-scope-is-authorship-not-dirtiness)).

### Storage

Payloads live in a device-wide, content-addressed store, published before the database references them. Content stays while history, a pin or an open window names it, and is never discarded to meet a byte target.

## File and folder lifecycle

Create, rename, move, duplicate and move to Trash form a bounded lifecycle history with Undo and Redo, separate from text undo. Locations are directory identities, so moving a folder changes one relationship without touching its descendants.

- Moves are native renames; Undo moves the same entry back and refuses an occupied destination. The record of a move takes the open documents along in one transaction, whoever moved the file: a person, Undo or Redo, an agent, a worker's result or another program. A destination whose document holds unsaved text is occupied even without a file, so the host refuses its own moves there. When another program moves a file onto it, that text stays, and the moved file's document stays at the old path as absent; the event names it. A cross-filesystem move holds the original until a verified copy is published.
- Deletion uses the system Trash (Foundation on macOS, the freedesktop.org layout on Linux), never permanent removal as a fallback.
- An agent's removal inside an attached root moves the entry aside into `.paintedwolf/recovery/` as one undoable action, under a bounded quota. Only the recorded action can clear its copy.
- Requests are journaled by operation id. Disconnecting does not cancel one, and startup never replays a deletion that had not started.

## Files outside the project

Every project has an **outside namespace**, a root with no folder that addresses host files beyond the attached folders. It is never a project root, so watching, search and the tree do not see it, and it records only on the trunk because a worker's outside write lands on the real file. Native writes there go through the same ledger commit as project files. Scratch folders and approved shared temp are recorded; program temp, caches and host state are not. Each recorded file carries a reference from the chat that touched it, which places the chat in a location the stage lists ([Outside the project](files-stage.md#outside-the-project)). Attaching a folder adopts the outside files beneath it with their history.

## Watching and the change feed

**One feed.** Every host mutation door and the filesystem watcher feed one `source_changed` stream. Transactional writes publish after commit, and the watcher still sees a change whose publication failed. The host does a batch's inventory, ledger and walk work once before fanning out, so a buffer that reacts opens against settled identities. The batch's workspace selects the tree; a session or worker on a change only attributes it. Delivery is at least once and coalesced, so the event is an invalidation, never a count or document state. A window the watcher could not name publishes a pathless `resync` and a full inventory pass.

**Observation never waits on a walk.** The watcher binds to each root when the project opens, and each root reports coverage as `live`, `partial`, `faulted` or `unwatched`. On macOS a recursive FSEvents stream covers a root at once. On Linux inotify registers each directory, so a tree past the system's watch limit reports partial coverage and its unwatched directories are revalidated periodically. A root that no project has any more loses its watch, and gets it back only when a project attaches it again.

**An event is a hint.** macOS can lose file events without saying so. Credential screening and instruction files therefore keep the identity, size and change time of each file and folder they were read from, and compare them with the disk when they are used ([Credential files](secrets.md#credential-files)).

**What is on screen has its own notice.** The open file and the open folders among the rows a Files pane shows are also followed one by one through the kernel (kqueue on macOS, inotify on Linux), which reports each change to them even when file events are lost ([`internal/pathnotice`](../lycaon/internal/pathnotice)). Up to 512 are followed at once; beyond that, a path depends on file events alone.

**Git and files land together.** Ref surfaces are watched, and the watcher waits while Git holds the index lock, so a checkout's files and its ref movement arrive in one batch. All open checkouts of a repository share one watch of its branches, tags and remote branches. What no watch covers is compared whenever Git status is read. Refs in Git's `reftable` format are not followed.

Worker workspaces refresh only on typed triggers: disclosure, a worker change event, a finished round or a new incarnation. Reading a worker's files never renews its retention or rebuilds it.

## Source catalog

The catalog is the structural inventory behind Files, quick open, code search and agent discovery. It is a rebuildable cache, never history. Structural analysis (outlines, symbols, summaries) is likewise cached by content identity, so equal bytes are analyzed once and changed bytes need no invalidation.

- **People see everything.** Browsing includes VCS metadata, ignored directories and overlays. Search, scans and agents apply their exclusions at their own boundary, and visibility grants no write authority.
- **Order is attention, never admission.** The [directory-priority catalog](../lycaon/config/runtime/source/directory-priority.yaml) makes build output, dependencies, caches, VCS metadata and nested checkouts lazy boundaries: listed, opened on request, never read as empty. Ignore files only order directories here.
- **No repository-size ceiling.** Readers pin a generation, so a new listing cannot move retained rows, and a walk overtaken by writes is published as moving, never as a point-in-time claim.
- **A complete list is trusted only while it is proven current.** Otherwise agent discovery checks the disk: it compares the last complete generation with a live listing, or lists the folder directly when there is none.
- **Coverage is an event.** Each root publishes `source_index` when a discovery pass starts, publishes its first readable or final generation, or fails, never per batch. A root summary re-reads that root's index once per event and once after a stream gap instead of polling while it warms.

## Source scope

Nothing the host reads on its own initiative may cost more than the tree it admits. One classifier, `internal/sourcescope`, governs every host-initiated walk. Capture, the generation scans and history bind to, decides admission at the directory before opening it: first the excludes floor, never overridden; then the project's `.paintedwolf/source-scope.yaml`, only when its scan configuration is trusted ([project overlay](project-overlay.md)); then ignore files, read by the host itself with no tool run and no repository needed. There is no default size ceiling. A directory a chosen cap refuses becomes a named **boundary**, never a guess, and scans built on it report bounded coverage. Agent survey tools and the write path read no ignore file.

**Snapshots name, never copy.** A snapshot is a manifest of each admitted file's content id: Git's blob id for a file clean against the index, otherwise its digest or stat facts. One changed path rewrites only its part of the manifest. Watcher paths are invalidations, never scan inputs. Incomplete watcher coverage, or a file that changed during the read, leaves the generation `observed`, so an observation is never presented as more than it is.

## Presence

Presence shows what each chat read this turn and what it is about to change, from structured facts only: a tool's catalog identity, the text a read returned, the lines a write resolved, approval checkpoints and worker drafts. It is ephemeral, bounded per chat and cleared when the turn ends; only worker drafts awaiting promotion survive a restart. A pending change is matched to the write that lands it by tool call or worker job, never by path.

## The open document is the file

A file the person has open is its editor document, for the agent as for the person. Every agent read serves the draft, unsaved edits included, and every agent write lands in the document and saves through the journaled door the person's save uses. The alternative is two truths: the agent reads disk, edits bytes the person already changed, and lands under a buffer that must then merge.

- **Acceptance and publication are separate.** A publication that fails after the document accepted an edit leaves the edit in the document and retained as a version, and the receipt says the file was not written.
- **Writes apply to what the chat read.** An edit rebases from the last read delivered to that chat; an overlap with newer text asks the agent to read again.
- **Command output is the finished file.** Output from a command or Python program lands byte for byte, as in a closed file, and the document adopts its text, encoding, and line endings. Bytes that are not text, and UTF-16 without a byte order mark, are refused while the document is open.
- **Unsaved text is read as its file.** Commands and Python programs receive the bytes a save would write; search matches the text whatever its encoding or line endings.
- **Undo restores encoding and line endings.** An undone change gives back its encoding and line endings unless a later change that stays replaced them. Undo is refused when that history is missing; a save then uses the file's commonest ending.
- **Agent action saves the person's draft first.** A command that changes a path, or launches a program, first publishes the person's drafts with their authorship. A draft that cannot be saved is reported, never a reason to refuse the launch.
- **Chat diffs come from the write record**, so the transcript shows exactly what the document accepted.
- **A worker on its private branch never sees documents.**

Tool contract: [tools.md § The open document is the file](tools.md#the-open-document-is-the-file).

### Live buffers

There is one document per branch path. An outside change becomes edits against the document's saved checkpoint and merges with unsaved typing, without asking the person to manage a second draft. A file deleted underneath keeps its document as **absent**, and a save recreates it; a rename underneath is followed. While no file is at the path, an agent reads and appends to an absent document's unsaved text; without such text the path has no file for the agent. Every window joins the same document through its own replica, so a second window never forks a draft and peers never move each other's selection or undo.

### Document residency and recovery

Pending edits are durable in a local outbox before the host acknowledges them, and closing waits for that write, not for the network. Pending records are never evicted; only synchronized checkpoints are cache, so a window can suspend idle documents within its memory budget. When the host refuses an update, the window returns to accepted text and keeps the refused text one undo away with the reason. When the document itself ends first, as when another file moves to its path, the pending edit goes to the document now on that path if it fits there; otherwise it stays in the outbox until a tab opens that file, and is one undo away in that tab. The host opens a file outside the project only by its own identity, so an edit there also waits for a tab on the file that took the path, and then follows the same rule.
