# Search

Search is one system with two depths: Crossbar for fast navigation and actions, and the full search stage for investigation, filtering, export and replace previews. The shared model matters more than the two surfaces: a query keeps its meaning when it is expanded, every result opens through the same navigation orchestrator, and commands come from the same contribution frame as menus and shortcuts.

**Machine sources:** [`lycaon/internal/search`](../lycaon/internal/search) (parser, legs, issue codes, budgets, replace states) · [`lycaon/internal/symbolsearch`](../lycaon/internal/symbolsearch) (the symbol leg) · [`lycaon/internal/contribution`](../lycaon/internal/contribution) · [`lycaon-den/src/search`](../lycaon-den/src/search) · OpenAPI search paths and schemas

**See also:** [Source navigation](source-navigation.md) · [Chat databases](chat-databases.md) · [Grounding](grounding.md) · [In-view find](den.md#in-view-find) · [Keyboard shortcuts](keyboard-shortcuts.md)

```mermaid
flowchart LR
    Q[Query or intent] --> B[Crossbar]
    B -->|quick result| O[Open or run]
    B -->|expand with query| S[Full search stage]
    S --> R[Refine, inspect, export]
    S --> P[Preview replace or rename]
    O --> N[Shared navigation or command dispatch]
    R --> N
```

Crossbar is built for a few keystrokes and mixed results, and omits large result sets, mutation and complex filtering. The full stage is built for investigation, durable query shape, evidence, export and safe bulk action. [In-view find](den.md#in-view-find) covers only what one surface already shows. They stay separate because their safety and latency budgets differ. Every entry point produces the same query state; a contextual entry may visibly seed scope but never bypasses the parser or grants extra authority.

## Crossbar

Crossbar mixes contributed commands, navigation destinations, projects, sessions, workflow artifacts, and source and evidence hits when the query is specific enough, without ever blocking commands or navigation on a slow source. The result families (Messages, Files, Symbols, Code, Evidence) are one vocabulary in [`search-result-types.ts`](../lycaon-den/src/search/search-result-types.ts), read by Crossbar tabs, the sections of Everything and the stage's selectors, so the surfaces cannot disagree about what a family holds.

- **The host reads the query.** A file query is any part of a file's full path. The host strips quotes and terminal escapes, reads a location from a pasted compiler, test or stack-trace line, resolves code-host links against the matching checkout, and retries a path from another clone without its leading directories. Den renders host order.
- **Everything never pools hits.** Hits are sectioned by family, each with its own small cap, so a burst of filename matches cannot push every code line out of view.
- **An empty box never silently means "no match".** A rejected query shows the host's parse message, a search that could not finish says so, and incomplete indexing says coverage is incomplete and refreshes on its own. Results show before indexing finishes, with one coverage note. One entered query sends one request. The full pane asks again once per `source_index` event that reports a root's new readable generation or failure ([live source](files-live.md)), never on a timer, and once on returning to a hidden pane; the search box still retries on schedule.
- **Commands are present by default**, because the declaration is the behavioral source and Crossbar is one projection of it; `palette: false` opts out. Title, condition, enabled state and input come from the current contribution frame, and selecting a command uses the same invocation path as a menu or shortcut.
- **Extension sources are an explicit lane.** Opening the box or typing an unprefixed query calls no extension provider. A selected source contributes one provider-attributed lane under host limits, its scores never mix with local ranking, and its rows stay ephemeral.
- **Ranking is deterministic**: exact and prefix before fuzzy, title before keywords, current context before unrelated scope, recent use as a bounded tie-breaker, stable identity last. Availability is separate from relevance; ranking never makes a disabled command executable.

Expanding to the full stage carries the text, mode, match flags and origin.

## Navigating to a hit

Search never opens anything directly. It emits a typed target: source hits go through [`openSourceLocation`](source-navigation.md#one-orchestrator), URLs through the external-link warning, and worker paths keep their worker scope. Indexed files and symbols carry their root through activation.

## Scope

The default is global within what the host may expose to the caller. Filters narrow by project, root, session, workflow, kind, path, language, severity, time or status. Scope is explicit data: the host does not infer project intent from prose, and Den does not silently add a project filter because a project is focused. The origin project is part of a request's identity, so switching projects under an open search invalidates it exactly as editing the query does.

## Query language

Plain text is always valid. Anything pasted (a sentence, a line of code, a URL, a stray quote) is searched for, as an editor's find box would take it. Structure is only what is spelled as structure, and only structure can fail: a recognized field with an empty or unknown value, an impossible conjunction, or nothing positive to find. Recognized fields validate closed vocabularies, so `kind:bogus` is a positioned error naming the allowed values, never a silent empty result, while an unknown `word:value` stays searchable text. Errors reach the wire with reason, offset and field, so the query bar can point at the token. Fields select already authorized data and never widen what the caller can see. The code and store legs share one semantics. The parser and OpenAPI schemas own the exact vocabulary.

## Code leg

The code leg reads the catalog's persisted file index under a pinned generation, in bounded path-ordered pages whose continuations carry the generation, so pages never cross generations.

- **One index, two projections.** Code search and the file picker want different files from the same tree, a predicate on the read rather than a second walk. Explicit `path:` filters and include globs admit hidden files; negative filters never widen discovery.
- **Dependency and build trees are skipped by the scanner exclusion catalog**, the floor scans use. A query that names such a tree re-admits exactly that pattern for content only, so a bare word does not become thousands of filename hits.
- **A cold root answers before its walk ends.** A generation still walking the tree is readable and says so, and its hits are real. Coverage reasons (warming, refreshing, bounded, failed, time budget) stay visible beside results, counts are lower bounds, and only recoverable reasons schedule a retry. Unsearchable files are counted, never silently absent.
- **Agent exclusions are independent of human search.** Project exclusions in `.paintedwolf/source-scope.yaml` govern agent capture, not a person's search. The host chooses the audience, and no request flag promotes an agent query to human access. Agent search skips protected paths even after the person opens them.
- **Acceleration never changes coverage.** Content candidates come from per-file filters that bound work; eviction changes speed, never results, and live bytes are always verified.

Each request has a wall clock, short for the first interactive answer and longer for the background refinement; when it ends with files unscanned, the hits found so far return as partial. A search hit says content matched; a security finding is a different, scanner-produced fact.

## Symbol leg

Declarations are a federated result kind, `kind:symbol`, with a leg of their own. A query gets the leg when it is one positive term with no whitespace and regex is off, because declaration names have no spaces. Only declarations answer (functions, methods, types, classes, constants); a mention never does.

Every project root has one declaration index, which a search uses once it covers what was asked. Each hit is checked against the live file. A stored row answers only while its file is proven unchanged: by the file's times and identity where the file system is measured to show every later write, and otherwise by comparing its content again. On macOS, changes that another program holds in a memory map stay out of the index until that program flushes them; opening or reading the file still shows its live content.

A file that cannot be used takes away its own declarations only. A file whose language has no declarations is outside the index, whatever its size. A source file that is too large or cannot be read is named beside the answer. A file that the parser could read only in part keeps the declarations that were recognized and is marked as partial, in every language: one counts when its own name and parameters are whole. A file is read in one way, whatever its size or language: the outline, the index and a live search take the same declarations and the same judgement, scripts in pages included. Valid text that a grammar does not know yet, as in modern CSS, is corrected before it is parsed. The file is named beside a symbol search and in its own outline, with the first line that could not be read, since a name in its damaged part would otherwise look absent. Such a file is analyzed again when it changes, not on every question. A failure that may pass, such as a file that could not be opened, is tried again by the next scan, and the other files are not read for it.

Until the index covers a root, and for a query that asks for hidden or dependency files, content search nominates files and outline analysis confirms declarations, the same discovery Go to definition uses. Questions about calls and references belong to [chat databases](chat-databases.md#project-tables). Names rank by how they match, ignoring case: exact, then prefix, then word starts, then abbreviations, then substrings. The live leg's clock is split between discovery and outlining, and unfinished work is kept as small disposable progress bound to the catalog generation and content epoch, so a retry advances without trusting old bytes. Warming can recover on its own; a terminal resource bound says so.

## Search utilities in programs

`rg`, `find`, `fzf` and `readtags` in a [command program](tools.md) run in-process over the root-bound source catalog and need no host binary on `PATH`. `rg --files -0 | fzf --read0 -f 'fragment'` keeps filenames that hold a newline; add `--print0` when the matches go on to `xargs -0`. `readtags --project-tags -p -ne - Name` queries the project's generated declarations; `-t` reads a tags file, or stdin with `-t -`.

`fzf` options that act on the host (listening, clipboard, popup, preview, callbacks, history writes) go through host-owned ports and refuse without a grant. `--listen` on TCP works on macOS, Linux and Windows under the ordinary listen authorization. On a Unix socket it needs Linux's held directory descriptors, and refuses elsewhere with `FZF_LISTEN_REFUSED/unix_socket_unsupported_platform`.

## Federation and the store projection

The host federates built-in sources because it is authoritative for roots, sessions, evidence, findings and authorization. Sources return typed candidates with stable identities and local scores; federation merges, ranks, caps and projects them as one generation, and a generation id keeps late pages of an older query out of a newer one. Partial failure is reported beside the results. Den may add client-only destinations but never rewrites host scores.

Search stores only a rebuildable projection over authoritative data. Projection writes follow the authoritative transaction where possible, startup reconciliation repairs missed work, and rebuilding search cannot change an underlying record.

## Recall

`recall` is the agent-facing lookup over the same projection. It returns bounded, citable records instead of copying history into context. Addresses distinguish present, removed (a tombstone that keeps identity but no content) and never known, so an old citation stays explainable. Recall respects session, project and worker scope, and a handle is not a capability: opening the content still passes the read boundary. Returned source locations keep their original root and worker identity, and only locations in the delivered hit enter the next request's context ([prose-derived references](source-navigation.md#prose-derived-references)). When an agent should use it is in [Tools § Recall](tools.md#recall).

## Evidence, chat and export

Results attach to a prompt as references with stable identity and an excerpt; the host reacquires content when needed, so stale or removed evidence shows as such. "Open in chat" carries the references and the query, never a claim about what they prove. An export represents one completed result generation, records its query, filters, flags and source status, and does not keep fetching after confirmation.

## Replace across files

Project-wide replacement is two-phase and revision-guarded:

1. search computes candidate matches;
2. preview records file revisions and proposed edits;
3. the person reviews files and hunks;
4. apply rechecks every revision;
5. any drift fails that file rather than overwriting unseen changes.

The preview is evidence of what was reviewed, never permission to apply against different bytes. A preview is `preparing` while a root is still discovering, `ready` when the selected files were scanned without a known gap, or `limited` when a cap or failure left one: then reviewable files stay individually applicable and apply-all is disabled. Changing the query, replacement, project or flags disables apply until the matching preview arrives, and a late response cannot enable an older request. Replacement is confined to the query's scope within the origin project, and file-only queries are refused. Revert follows the batch's retained history and restores a file only if it still matches the batch's result.

### Replace and rename doors

Rename has no symbol resolver behind it: its target is the editor's word at the cursor, and its **This file / Everywhere** choice picks between two different machines. **Everywhere** is whole-word project replace, opened in the search stage for the same preview and guarded apply; it can match an unrelated identifier with the same spelling and knows nothing of scope, so the preview is the only safety net. **This file** never reaches search: it is a declared editor action whose change lands through the normal tool write path ([inline edit](files-stage.md#inline-edit-and-selection-verbs)). It can respect scope a text replace cannot, and it can also change bytes no whole-word match would touch.

## Safety

- Search only narrows data already visible to the caller.
- Result handles grant no read or write authority.
- Worker and project paths keep their scope through open and reveal.
- Bulk mutation requires preview and revision proof.
- Partial failure and stale generations stay visible.
