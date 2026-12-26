# Den notices

How a condition becomes an in-app notice: four tiers by how much the user can still do, one tier per condition, and where a notice renders once its tier is decided.

**See also:** [Den](den.md#notifications) · [First run](providers.md#first-run) · [Host contract](host-contract.md) · [Accessibility](accessibility.md)

**Machine truth:** host notice copy, actions, and delivery surfaces in [`platform/host/user-notices/`](../lycaon/config/packs/painted-wolf/platform/host/user-notices) · client-decided notices in [`platform/host/client-notices/`](../lycaon/config/packs/painted-wolf/platform/host/client-notices), generated into [`client-notices.generated.ts`](../lycaon-den/src/notices/client-notices.generated.ts) by `./task codegen:client-notices` · routing in [`notices/`](../lycaon-den/src/notices) · stop selection in [`critical-stop-model.ts`](../lycaon-den/src/notices/critical-stop-model.ts) · the tier partition in `lycaon-den/src/notices/notification-tier-invariants.test.ts`

## Tiers

Four tiers, escalating by **how much the user can still do**. Pick the tier from that question alone, not from how bad the condition feels.

| Tier | Use when | Dismissable |
|------|----------|-------------|
| Line | Something failed but the app works; often transient | Yes |
| Card | A capability is unavailable or a suggestion is worth acting on; the app still works | Yes |
| Stage | One view's render threw: that subtree is dead, everything around it works | No; it replaces that view until reloaded |
| Window | There is no using the app to fix it; an engine that cannot be reached or kept running is the bright line | No; it replaces the whole window |

**One condition, one tier**, because two tiers would show one problem twice, disagreeing about how bad it is. The partition follows from the question: an unreachable engine before a workspace is admitted, or a stopped engine at any time, is a window stop, because only a person's retry can start it again. An engine that is restarting is a line, withdrawn when the replacement runs. A render failure is a stage stop. A host condition that leaves the app usable is a card on Home, and never a stop.

**The host supplies the tier; Den never derives it.** Each catalog resolution declares `tier` and `scope`, and both arrive on the wire. One code can resolve to two conditions with different tiers: an operating system that is too old stops the app, while a version that could not be read is only a missing capability. Den keys on `tier`, never on status or code. The one exception is the offline stop, which Den decides because the host that would declare a tier is the thing that is down; its copy is still catalog-authored in the client-notice catalog.

## The window stop

A window stop replaces the whole app from one gate above the shell, not per stage: a per-stage stop would leave navigation, chat header, and onboarding rendering behind a screen claiming the app is stopped. Which stop fills the window is a pure function of engine state, managed engine status, and the readiness report; an unreachable engine outranks a blocked probe, since readiness is served by the engine. An HTTP response, even an error, proves the service is reachable; only a transport failure reports it unreachable.

A stop shows a machine code, catalog copy, an optional remedy, and the way out. When the engine fails to start for a reason Den can name (a held store lock, a startup the person stopped, a credential-vault failure), a specific catalog entry and recovery replace the generic offline stop, so the person is never told to reopen an app that would hit the same cause. Each such failure is a client notice that declares a `start_failure` block, so the stop's code, copy, recovery and any vault reset come from the catalog, never from matching a message.

**The way out is a closed set.** Each recovery has one label and one in-flight label from a total switch, so a new recovery cannot ship without both. A stop carries at most one secondary action, chosen by recovery: a store the build cannot open offers starting fresh; a reconnect or recheck offers saving a report bundle; an interrupted transaction offers nothing, because it has one correct next step.

Recovery preserves what the person cannot recreate. Starting fresh keeps the refused store for recovery, and device configuration, credentials, and approvals survive it. A vault failure never offers a destructive reset while the custodian is merely unavailable, and removing saved credentials always requires confirmation.

**A failed recovery reports on the stop, not in a line.** The stop looks the same before and after a failed retry, so the outcome is appended to the stop itself. While an attempt runs the stop is pinned, because a reconnect briefly reads as reachable and an unpinned stop would unmount and remount the whole app. The condition belongs to one tier; the outcome of an action belongs to the surface that took it.

The stop carries quotable facts even offline: a client-side facts line and the connect error as a selectable diagnostic. Copy names what did not work, not the internal component, and buttons say what they do.

When a transport failure produces a **Files unavailable** notice, the desktop records it in `files-transport.log` under the channel configuration directory. Match its `requestId` against the engine access log to identify the call. The record includes the API route template, request phase, response status when available, and independent health probe result. A request that never reached the engine can have only the desktop record.

## A stage whose render throws

A throw inside a Solid computation fails silently: the view keeps its last frame while state moves on. Every stage body, each resident surface, and each chat therefore mounts under its own error boundary that renders a stage stop with **Reload view** and logs the error. One boundary per surface matters because resident surfaces stay mounted while idle, and a shared boundary would let an inactive failure replace the active view.

## Readiness after boot

Readiness is not only a boot fact. The host announces a changed probe on the device-scoped `preflight` topic with no verdict, and Den re-reads one shared report rather than patching a tier from the event, so a probe reads the same whatever woke it. An absent report means nothing to say; a failed re-read keeps the last report, so a Settings recheck never reopens a boot gate.

## Scope

The tier answers whether the user can still use the app. Scope, also host-declared and never inferred from transport, answers where the notice belongs:

| Scope | Renders |
|-------|---------|
| `app` | First in the shared stack on Home and in each chat's dock |
| `project` | After app notices in the same stack, grouped under the project name |
| `session` | Only that chat's dock |

One store entry backs every rendering of a notice, so one dismissal clears every copy. Chat-scoped cards mount only in the chat's dock, never in the scrolling transcript, where a card asking a question would leave the view as the reader moves. A failure in a dialog stays in that dialog. A stage or pane that fails a read reports a project-scoped notice under a stable code, so repeats merge into one row, and renders nothing beside it rather than an empty-state claim.

## Notice buttons

**A notice's buttons come only from its catalog entry.** The host adds no actions of its own, and Den turns each declared action into a button from a closed vocabulary; it never parses remedy prose. An informational notice therefore never offers to re-run a prompt. Prompt recovery actions are templated over the host-stamped turn progress: a turn that produced nothing offers **Retry**, and one that made progress offers **Keep going** and **Rewind and retry**, because tools may already have run. Prompt actions act on the chat the notice's session scope names; a notice whose chat is not mounted in this window shows no prompt button.

**A refusal says what the host knows, in the notice's own words.** Each `http` notice declares the facts of its condition in `context_schema`, and `./task codegen:client-notices` turns it into a type in `internal/api/refusal` whose fields are those facts. A handler refuses with that type, so it cannot leave a fact out, add prose the person never sees, or describe a cause the notice does not. A cause with a different next step is a code of its own. Facts that only a client reads are listed under `client`; every other fact appears in the copy. Den shows the message and suggested action the host sent, in a dialog or pane as much as in a card.

An unclassified exception never renders its raw message; it falls back to a catalog entry.

## Admission control is not a notice

Every 429 response means no effect ran and carries `Retry-After`. Den waits it out and replays the request up to a bounded total, and a refusal that outlasts the budget is dropped from the notice rail. Showing it would present the host protecting itself as a failure for the user to handle.

## Invariants

- The tier is chosen by how much the user can still do, and each condition has exactly one.
- Tier and scope are host-declared; Den decides only the offline stop.
- Copy and buttons come from the catalog; Den never invents copy at a call site or parses prose.
- A window stop replaces the whole app from one gate; a stage stop replaces one view.
- Admission control never reaches the notice rail.
