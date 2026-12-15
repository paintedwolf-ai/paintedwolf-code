# Den

Den is the desktop client. It owns interaction, navigation, layout and rendering; the engine is the authority for projects, sessions, workflows, tools, approvals, evidence and outcomes. This page states the rules that keep the client from becoming a second source of truth.

**See also:** [Architecture](architecture.md#system-shape) · [Host contract](host-contract.md) · [Projects](projects.md) · [Den chat items](den-chat-items.md) · [Den notices](den-notices.md) · [Accessibility](accessibility.md) · frontend policy in [`lycaon-den/AGENTS.md`](../lycaon-den/AGENTS.md)

## Client authority

Den may implement complex local behavior (focus, panes, shortcuts, drafts, virtualization, window placement), but every business fact comes from the host.

| Host authority | Client presentation |
|----------------|---------------------|
| Project and session identity and lifecycle | Focused project and visible stage |
| Workflow phase, gates, choices and approvals | How those controls are arranged and focused |
| Tool outcomes, process state, workers and evidence | Activity projection, disclosure, motion and navigation |
| Source bytes and document durability | Editor view state, selection, tabs and layout |
| Settings effects and the contribution frame | Form drafts and local feedback |
| Secret reveal and chat unlock: eligibility, lifetime, audit | The native presence prompt and remasked presentation |

If a rendering decision needs two host projections, Den waits until they describe one coherent scope. It never fills a gap from transcript wording or an older cache: a plausible guess is indistinguishable from a fact until it is wrong.

## Stores and projection

Each domain has one client store: navigation, layout, projects, project sessions, attention, the foreground session, and the connection. A project rename updates the project projection once and every surface reads it; two catalogs of one thing would disagree with nothing to say which is right.

- Host revisions and generations fence asynchronous hydration, so a late response cannot paint a newer scope.
- Event handlers patch only complete payloads. Anything partial marks the resource stale and refetches.
- SSE may coalesce message snapshots, but replay checkpoints advance only through the fully applied prefix of the original delivery order. A failed handler reconnects without skipping or reapplying events.
- Rows are replaced by stable identity; timestamps never define transcript order.
- A chat that is gone is cleared through one path ([`entity-retire.ts`](../lycaon-den/src/lifecycle/entity-retire.ts)), which forgets everything keyed by it. A missing chat is recognized by the `session_not_found` code, never a bare 404.
- Persisted app state (preferences, recents, a bounded last-view snapshot) is a startup hint. Invalid local state resets to an empty projection; the host stays authoritative.

### Presentation and refresh

Requested navigation, the candidate being prepared, and the displayed content are distinct ([`ui/presentation.ts`](../lycaon-den/src/ui/presentation.ts)). A surface registers what it needs to be usable; the group publishes together after a paint boundary, and the previous display stays until then. Same-scope refresh keeps the displayed result, selection and drafts and swaps the replacement in once. A query never shows another project's retained result. Failure renders with retry, never as an empty inventory. Hidden resident surfaces keep view state but release polling, subscriptions, focus and command handlers. A newer intent always wins, and elapsed time never certifies that missing content is ready.

### Switching sessions

Switching chats or projects must never show a stale transcript, open a duplicate subscription, or let an older click win a race ([`chat/session/`](../lycaon-den/src/chat/session/)).

- **Generation token.** Every switch takes the next generation and aborts the previous switch's reads; hydration receives an apply predicate, so in-flight work cannot write the store after a newer switch began.
- **Hydration lock.** While a chat hydrates, its live events are buffered, not dropped, and replayed when the lock clears. A reconnect never takes or releases a lock it does not own.
- **Two branches.** A same-project switch keeps the outgoing chat on screen until the incoming one is bound. A cross-project switch clears to an empty chat before hydrating and binds nothing from cache, so the old transcript cannot survive into the new project. The switch kind is captured before the stage switch begins, because afterward every move looks same-project.
- **Open before hydrate, unlock before enrich.** A new chat subscribes to project events, unlocks the composer, and admits the first prompt before its bootstrap enrichment runs. Enrichment merges into the live stream rather than restarting it, which would race the first prompt.
- **One subscription per scope.** Reconnect refreshes the foreground the client already holds; it never decides navigation.

[Projects](projects.md#project-space-in-den) owns the rule that no mixed project scope is rendered; [`den-client-state-invariants.ts`](../lycaon-den/src/shell/den-client-state-invariants.ts) audits the branches.

## Workspace model

The selected conversation is the ground of the workspace. Context surfaces (Files, Search, Security, Cost, Artifacts, Blueprints, Extensions) open beside it or in place of it without changing which session receives composer input. Single and split layouts are two projections of one stage model: a split is the conversation plus one context surface.

Collapse is declared by preference and resolved from the measured box: each width-changing region publishes the thresholds its live box satisfies, and a preference may say *what* happens at a threshold, never *where* it is. When both columns do not fit, **Too narrow for both columns** decides which survives; the other keeps its state behind a control that claims the width back. Explicit hiding wins over automatic collapse.

As a window narrows, the stage gives way to one floor, then the sidebar folds, then the conversation narrows, and last the split falls to one column. Widening reverses the order. Because a stage keeps its tree as long as it shares the window, nothing folds only to return.

Each window is one host client for its lifetime. State it holds, such as an editing lease, is released when its event stream has been gone past a grace period, so a crash gives it back and a reload keeps it.

### Opening a workspace

A project workspace opens in one publication: sidebar, stage and conversation prepare behind a full-workspace cover and appear together once their required content, or its explicit failure, is renderable. Project status chips are mounted once per project, so a chat switch never remounts them.

A project the engine has not named yet (new project, open folder, clone) raises the cover at the person's commit, before the request that mints it, so Home never repaints between the old workspace and the new one. A launch from Home is the exception: it shows no cover, because the launch conversation is already on screen ([Projects](projects.md)).

### Submitting an idea from Home

Submitting from Home opens the idea as its conversation in the same update that clears Home, and that update waits on nothing: no storage, engine or server reply. The conversation paints in the workspace layout from its first frame, with the companion pane empty but present until the project exists. Until the host binds a chat and admits the first turn it is a launch surface keyed by a client launch id, and every wait, failure and recovery action for the submission appears there.

A profile-local outbox keeps each idea and its attachments across disconnects and relaunches, and one commit both records a launch and consumes its composition, so it is sent once however many windows submit it. Host side: [Home start API](host-contract.md#home-starts).

## Transcript viewport

The transcript is the host's immutable row order, projected into display rows once per update. Unchanged rows come back as the same objects, so a streaming reply re-renders only what changed. Den virtualizes the DOM independently; workflow spans are presentation metadata inside one transcript-wide virtual window, never separate scroll spaces. Item families and their sources: [Den chat items](den-chat-items.md).

- **One writer per scrollport.** Native input scrolls natively; every application motion (reveal, jump, restore, tail pin, thumb drag) goes through one motion controller.
- **Reading position and following change only on intent.** Upward reader input or text selection stops following; returning to the tail, End, Jump to latest or sending resumes it. Layout, content shifts and reveals never change it. The saved position is a row key and offset, never a raw `scrollTop`, so it survives height changes.
- **Corrections are relative.** A row above the reading position carries the offset by its size change, written as a relative shift. WebKit scrolls on its own thread, and an absolute write would discard distance the reader already travelled.
- **The tail is content, not extent.** Range past the painted tail exists only while something holds it, and below the transcript is never a resting place.
- **No native smooth scroll.** A native smooth scroll hands motion to WebKit's thread, where a concurrent write leaves painting and hit testing on different offsets. Application glides run on the main thread and yield to input.

After a restart while a turn is running, the **New** line starts where that reading began. The mechanics live in [`platform/scrolling/`](../lycaon-den/src/platform/scrolling/) and [`chat/transcript/`](../lycaon-den/src/chat/transcript/), whose tests hold them.

## Composer and queue

The composer addresses the session and stays its control surface while work runs. Its activity lane shows host state (running turn, foreground preparation, workers, a parked question, an approval wait, a queued turn, stop progress, failure), never activity inferred from text. While a turn is preparing locally, the activity lane projects the foreground preparation phase and its active blocking child work unit, surfacing stall and no-progress states directly without mislabeling local preparation as waiting on a provider. Background utility leases (such as title generation or background compaction) stay separate from the foreground turn and never mask or impersonate it.

Text sent while work is active joins the next-turn queue. **Send** on the queue moves its head into the current turn at the host's next safe boundary without restarting the task; while that reservation is outstanding the message holds its transcript seat and Send becomes **Cancel send**. The card names what the wait is for, such as a parked approval, because both facts are host state and not an inference from elapsed time. Stop, Send, Cancel send, Retry and Rewind are separate actions; [Session](session.md#session-recovery-rewind) owns their semantics.

## Workers

Each worker call is an ordinary activity row at its position, showing its own call and the outcome the host projected onto it, never live roster state. A worker opens from the **Workers** tab, which lists the session family from host records, nested workers included, and marks the ones that need the person. Worker detail opens in the session drawer, which belongs to the shell, so it opens from either column without bringing the conversation back.

<a id="worker-drawer"></a>
**Worker drawer.** The drawer shows one worker the way the chat shows the coordinator, in one scroll of sections in a fixed order: Summary, Task, History, Activity, Coordination and Evidence. Section titles carry a count and status glyph and pin as a stack while the reader scrolls; selecting one lands its first line just below the stack. Den finds the worker by job ID, then worker record ID, then child session, never by name ([`worker-identity.ts`](../lycaon-den/src/chat/worker/worker-identity.ts)).

- **Task** is the worker's standing brief from its record, with its dispatch parameters; the host preamble is model guidance and is not shown.
- **History** lists the coordinator's instructions, the worker's messages and one entry per round from the host's `rounds` list, each round carrying its own actions: its evidence, its reviewed checkpoint, its workspace, and its changed paths with **Add to chat** and, once landed, **Open merged file**.
- **Activity** draws the worker's whole child session with the chat's projection and row components and no composer ([chat items](den-chat-items.md#worker-calls)). A worker's completed and pending approvals appear there, never in the parent's groups; pending cards dock above the composer.
- **Coordination** shows findings, board state and path reservations; **Evidence** shows the grounding of the round last opened from History, else the latest round.

Parent rows and the Workers tab open the drawer at a history message, a round or Evidence, and the drawer lands that entry below the pinned titles.

## In-view find

In-view find searches the focused surface; [Search](search.md) is the separate host-backed global search, and find may only open it. One find bar and one controller serve every findable surface ([`lycaon-den/src/find/`](../lycaon-den/src/find/)).

- A surface declares its corpus by registering an adapter. Find never searches hidden application state, and a surface that registers nothing is not findable.
- Matches inside collapsed or virtualized content are counted and reached through reveal hosts, which open the containing disclosures for the active match with a temporary lease. The person's own disclosure state is unchanged.
- Escape walks one dismissal order, so closing find never also closes the thing beneath it.

## Approval surfaces

Every approval uses one shell. Den renders options, grouping, coverage and the recommended face exactly as the host supplies them, and sends back only the selected option id or a denial. It never computes a grant. [Authorization](authorization.md) owns the model.

## Notifications

A condition is shown on the narrowest surface that can resolve it: app readiness on the window, project configuration in project context, session work in the composer or transcript. Transient success sits near its action; persistent conditions stay until the host reports resolution. Tiers and routing: [Den notices](den-notices.md).

## Settings

Settings separates device policy from project configuration. Project trust may admit only content the host can bound; it cannot install device authority. [`settings-registry.ts`](../lycaon-den/src/settings/settings-registry.ts) lists every addressable setting with its label and keywords, so Crossbar and the page cannot disagree. Text size multiplies the operating system's text scale rather than replacing it ([Accessibility](accessibility.md#macos-text-size-signal)). Updates: [Updates](operations/updates.md).

## Styling

Styling truth has one place ([`src/tailwind.css`](../lycaon-den/src/tailwind.css)), and [`styling-invariants.test.ts`](../lycaon-den/src/styling/styling-invariants.test.ts) with [`test/style-contracts/`](../lycaon-den/src/test/style-contracts/) enforces the rules below.

- **CSS-only Tailwind v4.** No `tailwind.config.*` or `postcss.config.*`. The Tailwind plugin runs before Solid's so class extraction sees authored JSX.
- **Standard properties only.** The pipeline adds the prefixes WebKit needs.
- **Resets live in `@layer base`.** An unlayered rule beats every layered one, so an unlayered reset would silently defeat the `@utility` recipes meant to style that element.
- **No pseudo-element rule on every element.** One universal `::before` makes WebKit resolve extra styles for every element on every recalculation.
- **Retention boundary.** CSS keeps only what utilities cannot express: keyframes, pseudo-element art, vendor overrides, complex shell chrome and Markdown prose. Everything else is utilities or shared primitives.
- **Tokens through the theme.** Colors bridge from the generated theme tokens by reference; spacing and type are `rem` rungs so they follow the text scale. Edit the theme unit and rerun the generator, never the generated sheet ([Theme tokens](theme-tokens.md)).
- **Shapes carry meaning.** Corner radius follows nesting depth, and only a control is drawn as a pill.
- **Live geometry stays local.** A value that changes every frame of a drag is registered as non-inheriting and read only on the element that declares it.

## Platform adapters

macOS and Linux run the same host contracts and client stores. An OS adapter owns each native effect and reports capability facts; feature code never infers support from a platform name, and a no-op is not support. Where an effect is unavailable, the adapter reports a typed reason and the product says so. The Linux support contract, with its owners and qualification evidence, is [`packaging/linux/support-matrix.json`](../packaging/linux/support-matrix.json); release targets are [`packaging/release-platforms.json`](../packaging/release-platforms.json).

## Accessibility

Every shared primitive implements its own focus, keyboard, screen-reader, motion and scaling behavior, so feature surfaces compose them instead of restating accessible behavior. [Accessibility](accessibility.md) owns the contract; [Keyboard shortcuts](keyboard-shortcuts.md) owns binding resolution.

## Quit

Quit reads the host's active-work count and offers **Quit** or **Keep working**, then waits for the engine's own bounded shutdown rather than a separate timer, so an ordinary quit closes cleanly. An engine that exits while the app runs is the shell's to restart; windows keep their workspace and rebind ([Host contract](host-contract.md#supervision)).

## Composer spinner diagnostics

When perf capture is on as the composer spinner mounts, `chat/stream/spinner-composite-watch.ts` compares the spinner's CSS animation with the rotation the web view composites for it; capture turned on mid-turn starts watching at the next mount. A recurrence is captured only when full debug logging is on before the spinner appears. Each sample sends the spinner's box, the angle seen last and the interval since that read to the shell's `spinner_rotation` command, where the `composite-layers` crate judges whether a composited layer centred on that box advanced, stayed frozen or is missing. Centres are compared because the box measured around a turning element grows and shrinks with the turn, and a layer's centre is taken from its anchor because WebKit pads its bounds unevenly. When the interval drifts from the cadence by more than the crate's tolerance, an unchanged angle may only mean the reads landed a whole number of turns apart, so the verdict is `unjudged` and serves as a fresh reference.

After three consecutive frozen or missing samples while the CSS animation runs, the watch records one `spinner-composite-lost`; the first advance after it records one `spinner-composite-recovered`, so the log shows what changed in between. Both records carry:

- `lost_samples`: the lost run's length in samples.
- `rotation`, with `degrees` for a presented angle, or for `missing` the `animated_layers` count and the closest animated layer as `nearest_layer` (its frame), `nearest_distance` and `nearest_degrees`.
- `mount`, `element_samples`, `running_animations` and `animation_time`: the spinner element's mount number, the samples since it mounted, its running animations and the first one's `currentTime`, so a replaced element or a restarted animation shows.
- `round_trip_max_ms` and `round_trip_last_ms`: the `spinner_rotation` round trip over the lost run, a rough measure of how responsive the shell was.
- `host` and, on macOS, `window_visible`, `miniaturized`, `key_window`, `app_active`, `screen_locked`, `thermal_state`, `low_power_mode` and `memory_pressure`, read once per record through the shell's `host_conditions` command (the `host-conditions` crate). Other platforms answer `unsupported`.
- `rect`, `visibility`, `focused`, `chrome` (the composer's mounted chrome), `activity` (the activity label) and `recent` (the breadcrumb trail).

Engines without readable composited layers answer `unsupported` and the watch stops. `webkit-harness spinner-composite <harness URL>`, run against `LYCAON_LLM_MANUAL=1 ./task den:harness` from `lycaon-den/src-tauri`, asserts through the same judge that the rotation advances on every judged sample of a command that runs inline and then parks; `--load page-busy`, `--load cpu` and `--load memory` repeat it with the page's main thread blocked 5 s at a time, every CPU busy, or critical memory pressure, and record the host conditions. That scenario is the manual qualification of the reader against real WebKit: run it on a Mac with an unlocked console, since a hidden page composites no animation and fails the run at once. Automated coverage is the crates' judge and conditions suites and the watch's verdict-sequence suite; none needs a window server.

## Invariants

- One client store per domain; no dual project or session catalogs.
- Host fields and revisions drive behavior; transcript prose does not.
- Typed targets drive navigation, context menus, citations and Add to chat; a path-looking string is interactive only when the host supplied a resolvable reference.
- A detail panel is keyed on its subject's identity, so a background refresh never tears down a field being edited.
- Approval options and authority are host-authored.
- Local persisted state speeds up boot but never outranks the host.
