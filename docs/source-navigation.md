# Project-path navigation

Source navigation turns a typed project location into an in-app open, a reveal, or an external-editor launch without losing its root, worker, revision or encoding.

**Machine sources:** [`open-source.ts`](../lycaon-den/src/platform/navigation/open-source.ts) (`openSourceLocation` and client-side resolution) · [`open_external.rs`](../lycaon-den/src-tauri/src/open_external.rs) (editor and browser launch, jail, scheme allowlist) · [`detect_editors/catalog.rs`](../lycaon-den/src-tauri/src/detect_editors/catalog.rs) (the editor catalog) · [`internal/sourceloc`](../lycaon/internal/sourceloc), [`internal/sourceref`](../lycaon/internal/sourceref), [`internal/navigationref`](../lycaon/internal/navigationref) · `/v1/projects/{id}/source/**` in [`docs/openapi/paths/projects`](openapi/paths/projects)

**See also:** [Files stage](files-stage.md) · [Search](search.md) · [Grounding](grounding.md) · [Context menus](den-context-menus.md)

## Why paths are typed

`src/main.go:42` is ambiguous until you know its project and root, whether it names the project tree or a worker's workspace, which revision the line refers to, what kind of target it is, and whether the caller may reveal it outside the app. The navigation contract carries those facts explicitly. Display text is derived from a location and never reparsed as authority. Project files, worker workspaces, host artifact storage and URLs are different address spaces, and navigation never converts between them by string prefix.

```mermaid
flowchart TD
    L[Typed location] --> V[Validate identity and scope]
    V --> K{Target kind}
    K -->|source| S[Resolve project/root/worker path]
    K -->|artifact| A[Resolve artifact record]
    K -->|URL| U[Scheme and confirmation policy]
    S --> P{Open preference}
    P -->|in app| I[Files stage]
    P -->|external| E[Configured editor adapter]
    U --> B[Browser adapter]
```

A source location holds a stable project and root identity, a normalized relative path, an optional worker workspace, an optional revision, and an optional line, column or range. Absolute paths exist inside the host for filesystem access but are never the durable or agent-facing identity, so locations survive project moves and keep one machine's layout out of transcripts. Line and column are hints against a revision: if the bytes changed, the file opens with the target marked stale.

## Two resolvers

**Reads resolve in the host**, which owns the roots: load the project and root by id, select the project tree or an admitted worker workspace, normalize without following an escaping segment, resolve symlinks under the root policy, and return a typed openable or non-openable result. The host never searches every root for a textual path and picks the first match; ambiguity is represented, not guessed.

A path's kind comes from the host, never from how its name looks. A project path of unknown kind is checked against the host's listing before an open or reveal, and a path the listing lacks reports as missing rather than opening as a file. A worker path of unknown kind is refused, because a worker workspace offers no listing to ask. A tool's declared `path_entry` in the presentation catalog supplies the kind for its own path argument.

**External opens resolve in Den and are jailed in Den**, because no host call is involved. Den computes an absolute path from its map of attached roots and passes both the path and that root list to the native command, which refuses a path that does not canonicalize under one of them. That check catches a Den arithmetic bug; it is not a boundary against a compromised renderer, which supplies the roots. What bounds an external open is that launch arguments come from a fixed catalog, not from the target.

## Worker workspaces

A worker's links address its own workspace, so opening one reads that worker's bytes, never a coincidentally named project file.

- A link resolves against the worker that wrote it, by workspace identity and incarnation, without rebuilding the workspace or renewing its retention. Worker reads are always read-only and never fall back to the project checkout.
- Every activation checks the workspace live. A cleared workspace resolves as unavailable and offers **Restore**; a workspace that cannot be recovered offers the project's file when the project has that path.
- A reviewer's links resolve to the checkpoint it reviewed. Coordinator prose resolves to the project.
- Worker diffs reach the parent transcript only after promotion, and their links open the landed files in the project. Old worker evidence is never silently retargeted to the project tree.

## One orchestrator

Every entry point uses `openSourceLocation`: search results, transcript citations, tree rows, findings, review hunks, context menus and in-view find. It validates the typed target, applies the open preference, falls back to the in-app viewer when an external adapter is unavailable, carries reveal and focus intent, reports stale or non-openable targets, and never changes bytes. It routes; the host remains the source authority.

- **Open, reveal and focus are separate intents.** Open makes a target active; reveal locates it in the tree without necessarily changing the editor; focus moves the keyboard. Forcing all three makes context-menu and background navigation jarring.
- **A reader's aim outranks a presentation.** A click aims for the reader; Walk, a restored session or a conflict aims on behalf of something else. A presentation may open beside a pending reader open but never in front of it.
- **A reference names its root.** A chat reference stores the root the host resolved it under; a path outside the session folder displays as `@label/rel`. A label no root carries is outside the project, never a folder of that name.
- **Deleted paths open their history.** A known deletion opens the retained contents read-only as removed lines with the deletion time; an unknown path stays missing. Lookup reads the indexed path in history, never scans for candidates, and current content always wins.
- **A worker path asks its own workspace.** A worker path of unknown kind is listed from its workspace by `workspace_key`, never the project tree; a link that names only its worker job takes the workspace the host names for that job (`GET /v1/sessions/{id}/workers/{worker_id}/workspace`), and a job with no workspace or a worker path without a workspace key reports the workspace unavailable, as its read would.

## External editor

Ordinary Open always stays in the app; external destinations are explicit **Open in** actions. Editors are catalog entries with per-platform detection facts and pre-tokenized argument templates; [`detect_editors/catalog.rs`](../lycaon-den/src-tauri/src/detect_editors/catalog.rs) is the source of truth for applications and arguments, and this page owns only the rules.

- **Detection is declared.** Known install paths, registered application identity or explicit configuration; process names are never scanned to guess compatibility.
- **Line support is the template.** An entry that takes a line embeds `{line}`; a location without one substitutes `1`.
- **Templates split before substitution, never after.** Catalog arguments are already tokens. A custom command is tokenized on whitespace first and placeholders are replaced inside each token, so a file named `foo --reuse-window bar` stays one argument. No shell is involved.
- **Failure is reported.** An external open falls back or reports a structured reason; it never drops the intent silently.

Browser targets use the same routing outside project-path authority. Only `http`, `https`, `mailto` and `tel` are admitted, checked before any adapter runs; `file:`, `javascript:` and bare paths are refused. Opening a local file in a browser is a separate native command that validates a root-confined existing file first.

## Editor encoding

Only self-identifying encodings open automatically: UTF-8, UTF-8 with BOM, and UTF-16 with BOM. BOM-less UTF-16 is never guessed; the person chooses. A document records its encoding, BOM and line-ending policy with its revision, and a save preserves them unless the person converts. Byte offsets, rune offsets and editor positions are converted at one boundary and never interchanged. In-app editing and the native file operations share this contract, so an agent edit never normalizes a file the editor would preserve.

## Durable references

Transcript, evidence, finding and review records store typed source identity with a bounded excerpt, never a machine-absolute path as their only address. A reference resolves as current, stale revision, deleted, worker workspace unavailable, root unavailable, or citable but not openable, so old evidence stays explainable without pretending every file still exists. A reference grants neither read permission nor grounding.

## A path is a link only by structure

Text becomes a link only when its producer supplies a typed location or the host supplies the parse context. Prose that resembles a path stays text, so logs, generated code and remote content never become ambient filesystem navigation.

## Prose-derived references

An assistant message may abbreviate paths the model was shown. The host links them from structure, not by searching the repository.

- **Context is what the model saw.** The host records the root-addressed locations tool results actually returned (reads, edits, search and Git pages, directory results, admitted skill resources, composer references), captured at provider dispatch from the final fitted request. Trimmed context drops its locations; compaction and recall keep only locations their text still represents. This records what was supplied, not what the model understood.
- **Matching is bounded and final.** A unique suffix match binds to its original location; several matches offer a bounded chooser; anything larger stays plain text. A truncated context cannot establish a unique match, and no later scan reinterprets a bound mention.
- **Direct destinations validate themselves.** A `read` receipt carries a reusable `source://` destination with root, path and optional line range; in these destinations `@label/path` selects an attached root. They need no context or catalog coverage.
- **Resolution is per message.** The session navigation route resolves only references stored on that message, guarded by its content hash, so a stale response cannot overwrite newer prose.

## Quick open

Exact locations and chat links never wait for an index. Quick open and file search read the shared [catalog](files-live.md#source-catalog) and report per-root coverage beside their matches, and a warming root never hides matches from healthy ones. A query matches any part of a file's full path, root folder included, and the host alone ranks: basename prefix, then basename substring, then the tightest full-path window, with shorter paths first at equal rank. A pasted path or trace line also carries the location it named ([Crossbar](search.md#crossbar)).

## Security

- Host reads are root-confined and symlink-checked.
- An external open is checked against the roots Den resolved with: a check on Den's own arithmetic.
- External commands receive validated argument lists, tokenized before substitution, never shell text.
- URLs use admitted schemes and confirmation policy.
- Worker paths keep worker identity, and worker files are never written from navigation.
- References grant no read permission, and prose is never parsed into authority.
