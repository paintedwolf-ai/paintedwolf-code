# Projects

A project is the durable identity and filesystem boundary for a body of work. It may begin as a draft, before a person has chosen a folder, and later gain attached folders without replacing its sessions.

**See also:** [Architecture](architecture.md#core-vocabulary) · [Project overlay](project-overlay.md) · [Session](session.md) · [Tools](tools.md) · [Chat databases](chat-databases.md) · [Security](security.md) · [Den session switch](den.md#switching-sessions)

---

## Why project identity is separate from a folder

A conversation may begin before anyone chooses a location, and one body of work may span several folders. If a path were the identity, drafts would be disposable, multi-root work ambiguous, and replacing a folder indistinguishable from replacing the project. A project is therefore a stable id with a name, a root set, sessions and settings; file capability derives from the current root set.

Any folder can be a project, including the home folder. Protected paths inside it stay protected, because confinement is enforced where an operation executes, not when a folder is attached.

## Lifecycle

```mermaid
stateDiagram-v2
    [*] --> LocalDraft: new conversation surface
    LocalDraft --> Draft: first submitted turn materializes project + session
    Draft --> Attached: promotion commits
    Attached --> Attached: attach, detach a non-last root, rename, or reorder roots
    Attached --> NoFolder: human detaches the last root
    NoFolder --> Attached: human attaches a root
    Draft --> Deleted: delete project
    Attached --> Deleted: delete project
    NoFolder --> Deleted: delete project
```

### Local draft

A new conversation is client-local composer state. A draft becomes durable only on first submit, which creates the project and session together, so exploring the app never leaves empty projects behind.

### Draft project

The first submit gives the project one host-made root, the draft scratch root, labelled `Draft`. A draft is never rootless, so file tools work from the first turn. `is_draft` is computed from that root shape, never stored. A draft's root set is frozen, which keeps promotion's precondition true and makes promotion the only way out.

### Promotion

Promotion moves the scratch content into an empty folder the person chose. It records its phase before each step (validate, stage and hash, swap and verify, commit), so resuming after a crash finishes the interrupted step without stranding or duplicating content. Before commit, cancelling restores the folder to empty. Commit keeps the root id, so sessions and source history keep their identity.

A step that cannot go on stays with its project: the host records which phase it stopped in and why, starts normally, and leaves every other project alone. The project shows the reason. The save belongs to the project: closing or reloading the window does not end it. A save that finds the project in use waits: the project says what it waits for, a chat, a worker, its changes or a running command, and the end of that starts the save. A chat is in use while it still has a message to run, also right after a start; a message the person holds back does not count. An open file does not hold up a save: its unsaved text belongs to the project and is written to the new folder. A waiting save can be cancelled. If the host's own records could not be written, that is no failed step and is not stored as one; the project says so while the app runs, and the next start goes on. **Retry** runs the same step again once its cause is gone. **Cancel** gives up the save and is offered until commit, because from then on the chosen folder is the project's root and only the old draft folder is left to remove. Cancel records the request before moving any folder, so later turns, editor requests, and restarts continue the cancel and never finish the save. Cancel puts the chosen folder back immediately; if the prepared copy holds files the host did not write, the host keeps and names the copy so the person can check and remove it, and cancel finishes once the copy is gone or unchanged.

Before a phase is recorded, what it stands for is on the disk: the whole copy, then the names in the folder it was moved to. A power loss after the draft is gone therefore finds the copy.

After commit, the host removes the draft, and only what it knows to be saved. The folder it installed must still be there with something in it; a folder that is gone, emptied or replaced by another leaves the draft untouched, and **Retry** goes on when it is back. If the old draft folder cannot be removed, the project names that folder with the way out: delete it by hand, then retry. The host moves the draft aside, checks that it still holds what was copied, and deletes it. If anything in it changed, or a crash left only part of it, the host deletes nothing more and the save ends, because the project already works in its folder. The project then asks the person to check the old draft folder and can show it. Nothing about it is stored: the project reads the folder itself, so the message goes away with the files. Deleting the project deletes that folder too.

### Attached and no-folder projects

Attaching, renaming and reordering folders move no content: the host advances the root generation and rebuilds the project view. Detaching removes a root from future scope without reinterpreting evidence recorded while it existed. Detaching the last root leaves a no-folder project that keeps its history, sessions and overlay and loses only the file surface; a folder returns through ordinary attach, not promotion.

### Lifecycle mutations are exclusive against running work

A transition must preserve the boundary that work has already read. Another transition, an active turn, a worker or its open changes can hold the project in place. A folder removal checks for open documents and commands running in that folder or any folder inside it. Deleting the whole project checks all its documents and commands, including commands that run outside attached folders. The person can stop that work and discard the changes. If anything remains active, the folder or project stays and the person sees what remains and can try again.

A forced removal first tries to undo any merge interrupted by a crash. If a file has since changed and recovery would overwrite it, the files stay as they are. The removal question or notice names the files the merge left changed.

A new turn waits until the transition ends and then runs on the changed project. Stopping the chat ends that wait, and deleting the project refuses the turn.

## Root model

Each root has a stable id, location, label and position; the first is primary, and a session may choose another for unqualified paths. Paths resolve through root identity because the same relative path can exist in several roots. Every root mutation advances a generation, so cached policy, trust and source inventories cannot outlive a changed boundary. Traversal is descriptor-relative and jailed, so a symlink cannot escape the tree.

Each root's label also yields a stored variable name. Den and displayed paths use the label (`@label`); command programs and every process they start see the folder as the environment variable `name`, as direct Python does, and structured tool path fields take either. Changing one folder never renames another's variable. A folder's [chat databases](chat-databases.md#names-across-folder-changes) follow its id through a rename or promotion.

Attaching and detaching are human-only, because project scope is authority, not agent preference. The draft scratch root is the one root the host creates itself.

A worker keeps the folders its chat used when it sent the job, including a Git worktree selected for the chat. These locations survive a restart. Landing a result checks the folders it writes to, including any destination for Git references. If a destination has disappeared or changed, the result stays pending. An untouched folder does not block the merge.

A worker with open changes, including an unsettled result it builds on, needs the same folders for another round. Once those changes have been settled, the worker can start afresh in the chat’s current folders.

### Protected paths in attached folders

Protected paths stay outside automatic observation and standing permissions. Inventory, trust scans, briefings, watchers, and automatic instructions, overlays and skills skip them, and a protected session folder never supplies an automatic working directory. A directly attached protected folder keeps its identity in Files, the chat and the folder list, and Files observes it when opened. The agent names a protected folder's files by label (`@label/<path>` in tool path fields, `$name/<path>` in command programs), and the host evaluates that operation's approval.

### Paths in command programs

Each command program and Python run keeps its own working directory, starting in the session's folder; nothing carries to the next program. Command source and Python code do not expand `@`, so `npm install @acme/ui` and `open("@types/index.d.ts")` keep their literal meaning; folders are `$name` variables (and `os.environ["name"]` in direct Python) and scratch is `$scratch`. No path binding grants authority: the operation that uses a path checks it exactly as its absolute spelling. [Path addressing](tools.md#path-addressing) owns the details.

### Root changes during a session

Folders change while sessions are open. The engine's root history (`projectroot.History`) classifies each change by root id: added, removed, moved or renamed. The standing prompt lists folders by variable and label, never host paths, so a move under the same id and label leaves the prompt and its cache key alone; other changes send each open session one notice at its next turn. A stale variable, path or `@label` refuses before any effect and names the current folders instead of falling into approval review as an arbitrary path. The history does not survive a restart; afterwards an old path is judged like any outside path.

## Outside the attached folders

Access outside the attached folders goes through approval grants and never changes the root list. An outside file attaches to a chat as a live reference; an outside folder attaches as a reference with a tree grant for that chat.

## Project space in Den

Den shows one focused project and derives one stage scope from the active project, foreground session and phase (`StageScope` in `lycaon-den/src/shell/stage-scope.ts`). Intent and hydrated data arrive at different moments during a switch, so painting them together would put one project's header over another's transcript; Den never paints a hybrid of two projects. Phases and hydration belong to [Den session switch](den.md#switching-sessions). Worker UI binds only to a coherent parent session, and worker workspaces are addressed by workspace key.

Project secrets are host-held state keyed by project id, with values in the credential vault, never overlay content: a repository must not carry its own credentials ([Secrets](secrets.md)). Overlay overrides cannot widen device authority.

## Naming, data and deletion

A background name from the first prompt never beats a human rename, and renames change labels, never references or grants.

`.paintedwolf/` is committable project content ([Project overlay](project-overlay.md)). Attachments, spills, indexes, caches and worker workspaces live under the host config directory by project id ([host spill paths](host-contract.md#agent-visible-host-spill-paths)). Idle projects are recompressed, never pruned.

Deleting a project and removing one of its folders leave the attached folders on disk. Both produce a receipt. Repeating a request returns the recorded outcome. A new request for the same removal while it runs follows that operation unless it chooses different extensions, in which case the host refuses it. Optional extension cleanup runs only after project deletion and keeps extensions whose other uses are unknown.

After a restart the host records what it finds without repeating the removal. It keeps track of unfinished cleanup and messages to affected chats. The host tells those chats before reopening the project. If delivery fails, the chat gets the message before its next turn or at the next start.

## Detection and repository briefs

Detection and the pre-attach preview are advisory: they never widen the boundary or run repository code. Source inventory is generation-bound and budgeted, and an empty or partial inventory never proves a file absent. The physical workspace (project id plus sorted root set) keys browsing, events and watchers but nothing durable, so a root-set change never forks a file ([Source navigation](source-navigation.md)).

## Invariants

- Project identity is not a path; clients hydrate it from the host and keep no second catalog.
- Floors and protected paths are enforced at execution, not attachment.
- Attaching is human authority; the draft scratch root is the only host-created root.
- A draft is durable only on first submit, and promotion is its only exit.
- Lifecycle transitions are exclusive against in-flight work.
- Granted outside paths never become roots.
- Engine state and project secrets live outside `.paintedwolf/`.

## Machine truth

Wire: `docs/openapi/paths/projects`. Identity and roots: `lycaon/internal/project`, `lycaon/internal/projectroot`. Promotion: `lycaon/internal/project/promotion_engine.go`. Exclusivity: `lycaon/internal/project/mutation_gate.go`. Scope and traversal: `lycaon/internal/sandbox`, `lycaon/internal/fseffect`. Protected paths: `lycaon/internal/confine`, `lycaon/internal/sourcescope`. Deletion and folder removal: `lycaon/internal/projectremoval`. Idle tiering: `lycaon/config/runtime/storage/density.yaml`.
