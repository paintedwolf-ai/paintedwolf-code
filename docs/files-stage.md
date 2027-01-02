# Files stage

The Files stage presents the [live source layer](files-live.md): a tree of everything the project can show, editors over shared host documents, and comparisons over recorded history. The host answers what is in the tree, what changed and what a comparison holds; Den renders. This page holds the rules that keep every surface telling the same story.

**Machine sources:** [`lycaon-den/src/files`](../lycaon-den/src/files) (one directory per concern) · `/v1/projects/{id}/source/**` and `/v1/projects/{id}/editor-documents/**` in [`docs/openapi/paths/projects`](openapi/paths/projects)

**See also:** [Source navigation](source-navigation.md) · [Search](search.md) · [Den](den.md) · [Secrets](secrets.md)

---

## Tree

The tree is a paged view of one immutable host structure generation. The host computes the ordered rows and their extent; Den turns them into pixels and reads bounded frames. A presentation, its frame, its extent and its scroll position publish together, so later discovery can never move rows under the reader, a renamed path stays readable, and scrolling never shows loading rows. Dot-entries, VCS metadata, overlays and ignored directories stay visible. The tree and open documents change only after the host confirms a lifecycle operation; deletion never falls back to unlinking ([lifecycle](files-live.md#file-and-folder-lifecycle)).

The tree has three sections: the project's roots, **Outside project**, and **Workers**.

### Outside the project

The selected chat's outside locations follow the project roots, with its scratch folder first. A worker's scratch is under that worker instead. Scratch is listed once it holds a file, whether or not the change was recorded, and appears in an open tree when the command that filled it ends. A location lists only the folders the person expands, carries the identity of the folder it observed, and shows **Unavailable** if that folder is missing or replaced. **Open file outside the project…** adds a file to the selected chat. The person's editor access and the agent's approvals are independent. Outside versions are read-only in Review.

### Workers

Each worker's private workspace is a row under **Workers**, labeled with the worker, with the files it changed marked from the workspace's divergence from the project. The worker's scratch folder is the first folder in its row, under the same rule as the chat's own. A worker without a private copy of the project has a row only for its scratch, and a cleared or unavailable copy does not close the scratch beside it.

- **Worker files are read-only everywhere.** The host refuses every change addressed to a worker workspace, not only Den. Reading a worker's files leaves no trace in its evidence and does not renew its retention.
- **A cleared workspace says so.** Retention may clear a finished workspace; its row reads "Cleared to save space" with **Restore**. Restore is always the person's action, never a side effect of expanding the row, and rebuilds only the missing tree. When it cannot rebuild everything, the row reports how many files it could not restore and how many use the project's current copy, so the stage never claims bytes are what the worker saw.
- **A worker file never turns into the project file.** It opens as a read-only document labeled with its worker and its change status. A replaced, cleared or disconnected workspace keeps the last bytes on screen with a way to reopen, restore or retry, never a silent switch to the project checkout.
- **The agent is told what the person is looking at.** When a worker file is in view, the message's view context says it is a read-only copy in that worker's workspace, not the project file.

## Editors and documents

Each editable path has one canonical document per branch, owned by the host ([the open document is the file](files-live.md#the-open-document-is-the-file)). A window binds its editor to a local replica; the host commits each update and its receipt before acknowledging, and synchronizes every replica. A `source_changed` event invalidates a buffer but never decides that it diverged: the host reconciles, and a banner appears only when it cannot import or publish the file.

A buffer is editable only when the full file loaded with its hash and exact encoding, the file is writable, and the window joined its document. Anything else (a historical version, a worker file, an oversized or read-only file, a deleted path) is labeled as such, and a failed join keeps the readable bytes on screen rather than becoming an unexplained view-only mode. A disk change since the saved base marks the document diverged and keeps the draft. Keyboard undo belongs to the window and preserves other contributors' text.

Encoding is preserved exactly: only self-identifying encodings open automatically, and a file saves only with the encoding it opened with ([editor encoding](source-navigation.md#editor-encoding)).

## Review lens

One comparison scope, chosen from the eye picker, drives everything: tree marks, the Review list, the comparison painted in open editors, and diff tabs. The scopes are new since you looked, this turn, this chat, since last commit, and saved pins.

- **One answer.** A single resolver produces the scope record; every surface reads it, the record is replaced whole, and a superseded request is dropped on arrival. A file the tree marks therefore always opens to the comparison that marked it, and the record names the comparison, chat and turn it answered.
- **The host owns both ends.** A file's comparison runs from the range's oldest pre-image to its tracked head; both sides name immutable versions. The turn number is resolved by the host in the same read, so a list and the diffs it opens describe one turn even when the next starts mid-read.
- **Chat scopes select authorship.** Comparisons carry attributed character ranges; other chats' changes stay visible as labeled context. Git comparisons carry no chat authorship, and only the commit scope needs a repository.
- **A look moves a file.** The default scope lists what landed since the person last looked at each file. Den posts the exact version it painted when the last pane showing a file lets go, and the host advances that file's mark in one transaction; historical, worker and background views never count as looking. **Mark unseen** withdraws a look.
- **Off is not a scope.** Turning marking off drops tree marks, painted comparisons and diff tabs together, and asks the host for nothing.

Restoring lines or a comparison's baseline is a user-origin write against the comparison's real saved endpoints; a concurrent change refuses it and the comparison is read again.

## Walk

Walk steps through the selected chat's timeline in turn chapters. A step is one visible source effect, ordered by the history clock, and three kinds of group collapse into one step each: a Git ref movement with the files it rewrote, a [command observation window](files-live.md#command-observation-windows), and a run of outside changes no chat owns. Each effect step opens its file's ordinary tab at the version the step left; a group step opens a page listing its files.

- **Every step is read-only.** A retained version is not the working document; **Current** is the only editable view.
- **The walk is the chat's story.** It includes outside changes made during the chat but never another chat's work, while Review and commit scope keep the narrower authorship reading.
- **Growth never moves the reader.** A running chat's walk grows in place. Position is carried by step key, never by index, and only a reader already at the newest step follows new ones.
- **Walk and the eye are separate questions.** Choosing a comparison ends Walk; a dirty Git path is current state and never becomes a Walk step.

## Version history and restore

A file's version list is its whole history: retained versions and its Git commits in one list, joined by the host. A commit whose blob equals a retained version is one row. Rows are ordered by the observation clock, never author dates, and commits from before tracking began sit below a seam that names where the record starts.

Restoring makes the selected state current at the file's present path. The host writes the retained version's exact bytes, or for a Git-caused version the blob from Git's object store verified against the recorded hash, through the ledger's write door as an ordinary attributed restore with Undo. A disk race or unavailable bytes refuses without touching the file.

## Read-only source ranges

Historical versions, Git comparisons, deleted files and transcript diffs open as host comparison views read in bounded frames, with original line numbers. A comparison's two ends decide how it reads: added reads as the file itself, deleted as removed lines, and only a changed file offers context folding and split view. A changed line is marked as a line, and its words are marked only against words that stayed, so a fully rewritten line is not a wall of word marks. Every reader surface follows these rules from the same host summary.

A worktree selected for a repository is sent in `worktree_ids`. Its matching subtrees replace that repository’s roots in Files. With no selection, Files uses the chat’s checkout binding.

## Editor rules

### The knowing gutter

Line numbers, folding, findings, restore and the change bar share one fixed-width gutter cell, so nothing the gutter shows moves the code. The change bar and the comparison wash come from the same chunks, so provenance cannot outlive its comparison. Marks render only when the buffer is clean and matches the ledger tip, because a line number from an older revision points at the wrong code. The client never computes attribution or finding ranges.

### Inline edit and selection verbs

Inline edit, the selection verbs and **This file** rename run as declared editor actions: the command names the action, and the host renders its pack prompt rather than accepting client-authored prose. Model output never reaches a buffer from the client; changes land through the normal tool write path, attributed and reviewable, with a hunk review after they apply.

## Secret spans

The editor underlines bytes the host already treats as credentials and lets a person mark one it missed. This is presentation, not a security prerequisite: nothing is redacted in the editor and loading never waits for a screen. Every span is a host fact stamped onto an exact document revision by the matcher that guards outbound seams; Den detects nothing. Tracked, retired and detected values differ by underline shape as well as colour. Marking a value sends a revision and offsets, never the bytes, and edits nothing in the file; a document that moved under the sheet is refused. No surface ever reports a file as clean. Lifecycle and security posture: [Secrets](secrets.md).
