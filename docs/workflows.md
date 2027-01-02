# Workflows

A workflow is a validated manifest that turns an open-ended session into explicit phases, obligations, human choices, and a durable outcome without creating a second execution engine.

**See also:** [Session](session.md) · [Coordination](coordination.md) · [Grounding](grounding.md) · [Extend](extend.md) · [Agent prompt template](agent-prompt-template.md)

**Machine truth:** shipped manifests under `lycaon/config/packs/painted-wolf/*/workflows/<id>/workflow.yaml` · manifest shape and load-time validation in `lycaon/internal/workflow/definition/manifest_yaml_types.go` · plan progress milestones in `lycaon/config/packs/painted-wolf/plan/host/plan-milestones.yaml` · the gate and `complete_when` vocabulary in `schemas/workflow_vocabulary.json`, exported from the declarations in `lycaon/internal/vocabulary/` · overlay checks in `lycaon/internal/workflowvalidate/` · report layout in the goldens under `lycaon/internal/report/testdata/`. Authoring formats and examples are on the website SDK page for workflows.

---

## Why workflows are data

Planning, implementation, review, and human approval all need the same capabilities: model turns, tools, workers, evidence, and durable state. Encoding each recipe as a runtime branch would create several subtly different engines. Instead, a manifest declares its request, phases, transitions, tool surfaces, gates, human approval points, subroutines, parallel work, and report behavior. The host supplies the vocabulary and evaluates the state; the manifest composes it. Adding a recipe changes catalog data; adding a genuinely new proof kind changes the host. Runtime code never branches on a workflow id, so the shipped catalog (`implement@`, `plan@`, `options@`, bug bash, reconnaissance, security survey) demonstrates the vocabulary rather than defining special paths.

## Manifest model

A phase answers four questions: what work happens here (agent, tool surface, prompt bindings, optional topology), what proves it is done (`complete_when` and its gates), who may leave (the host automatically, the coordinator through a row in `phase_exits`, or a revision-bound human action), and where it goes (next phase, loop, named choice, child invocation, or terminal state). Each concern is an explicit key; `phaseYAML` is the complete list. Host behaviour follows these declarations, never a phase's id: an optional `role:` (`draft` or `build`) drives the Blueprint card (`unknown` when omitted), and approval readiness follows `human_approval:`.

A choice prompt may declare `reject_options` among its `options`. Whether an answer declines the phase is decided only by that declaration ([`feedback_options.go`](../lycaon/internal/workflow/definition/feedback_options.go)), never by the answer's words; a declined phase does not advance, and `controls.on_decision_reject` pauses or cancels the run when declared.

Unknown fields, unknown gate identifiers, and obsolete vocabulary fail load, so an author never believes a control exists when the host ignores it. Forbidden names are refused with a replacement hint (`vocabulary/forbidden.go`). Agents never select an undeclared phase; the host applies every transition. Choice labels are presentation; the transition id and machine state are authority.

A tool surface is either `tools: all`, meaning the live registry subject to phase, posture, confinement, approval, and extension gates (not unrestricted execution), or a named profile, a smaller closed surface.

Every workflow declares a request contract, and activation is separate from request collection, so attaching an ambient workflow does not pretend the user sent an empty turn. The declared question opens only when no request text or default exists. The default session attaches `implement@`, which takes each ordinary message as the current request.

The decision engine chooses which loadable tools join each turn's first model call; manifests do not configure it, it changes no phase instruction or gate, and when it cannot answer every permitted tool is offered. See [Decision engine](decision-engine.md#which-runs-decide).

## Run control

Each `WorkflowRun` has a revision used for compare-and-swap. A human action names the revision it displayed, so a transition cannot land on a phase that changed while the person was deciding. One evaluation (`phases.Service.EvaluateTransition`) decides every transition and lists each check it must pass, with its reason when it is not met. Every path that moves a run enforces that answer under the run's lock. The holds that park the coordinator, the guards on its tools, and the gates its prompt lists use the same checks. A check whose source could not be read is unknown: it never lets a run through, and the prompt says so instead of calling the gate failed. Whether a Blueprint can be approved is evaluated from its current content each time it is asked, and the run view names what the Blueprint still lacks. Workflow controls such as plans, coverage, gates, approvals, and reviewer rosters are host-owned; no agent tool writes them.

Root replacement, child start, and lineage cancellation are atomic, and state commits before any projection updates. The active leaf run determines the phase graph, gates, and tool policy, and a terminal outcome restores the posture captured before the run started. Each run stores its resolved definition at admission, so later edits apply only to future runs.

A topology-bound phase is host-held while its stages settle. Planned workers are keyed by run, phase, and work identity, so startup recovery reattaches to the same durable workers without asking the coordinator to repair host state. The cycle gate accounts for every planned leg, including legs never started, so idleness or one successful peer cannot clear an earlier partial result. An exhausted attempt allowance fails the run with a structured code; shutdown is not failure, and leaves the run for startup recovery.

## Obligations and gated closeout

Phase-entry obligations are machine state. Prompt bindings render what is true and how the model can satisfy it, but they do not define the obligation; the same fact drives the run projection, blocked-transition feedback, and the closeout gate. Entry guidance reaches the coordinator on its next model call, so a phase entered and left inside one turn is never skipped.

Closeout is a phase outcome, not a no-tool message. A gated phase closes only when its declared gates pass; otherwise the host keeps the repair surface and names the missing machine proof. It never infers completion from phrases such as "done" or "tests passed". Exhausted repair ends the turn with an error and keeps the evidence. A pending coordinator question parks the run rather than stalling it.

### `review_loop`

A review loop declares who reviews, what evidence they owe, and which verdicts re-enter or leave. A verdict is a row in `verdicts`. It is checked against the phase's declared schema and cites review evidence; review prose never satisfies the gate. Each reviewer is bound to a sealed subject before its prompt is composed, and its completion is validated against that subject, so reviewer output cannot change its own inputs. For the same reason a reviewer receives no files from the coordinator's scratch; other workers of a run can. A coverage review binds judgment to the host's current coverage revision; counts never decide materiality, and stale or ungrounded assessments cannot advance the phase.

Repair is separate from adjudication: rejected submissions spend a bounded repair allowance, not review rounds, and an exhausted allowance pauses the run as `review_blocked` with a retained snapshot. That snapshot's report says the review is incomplete and assigns no rating. A committed verdict retains its exact inputs, so the report reads what was accepted rather than a later roster.

### Content review

`content_review` names the changes a person reviews before they land. No `tools` means every tool, and no `paths` means every path. Paths are root-relative files, folders or globs, absolute paths, or a file name such as `*.pem` that applies in any folder; project review rules read the same patterns with the same matcher ([`path_pattern.go`](../lycaon/internal/settings/path_pattern.go)).

- Under the workflow's `controls`, the review holds in every phase. A phase's own `controls.content_review` replaces it while the run is in that phase, and `content_review: {none: true}` lifts it there.
- A workflow keeps the review of the workflow it extends, and a called workflow keeps its caller's, unless it states its own or `none`.
- Workers' changes follow the workflow of the chat they work for.
- A workflow the host attaches to new chats (`attach.policy: session_create`) has no workflow-wide review, because nobody chose it, and a workflow that extends it does not inherit one. Review rules still apply in those chats.

The host reads the review from the run's stored definition for each change. If it cannot be read, or the run is in a phase its workflow does not have, the change is refused with `WORKFLOW_REVIEW_UNREAD` and the turn is held: nobody is asked, and the next message reads again. The review card names the workflow that asks. Skipping review for a file does not lift a workflow's review.

## Custom workflows

A project workflow lives at `.paintedwolf/workflows/<id>/workflow.yaml`, and the same shape moves into an extension pack without translation. It is user-repo content: it composes the public phase, gate, agent, prompt, and tool-surface vocabulary, but cannot register a new host fact or bypass effect approval. The `overlay` field in `schemas/workflow_vocabulary.json` marks the generic gate kit; a bundled-only leaf in a project workflow fails with `domain_leaf_on_overlay`, wherever it appears. Diagnostics carry stable codes; callers branch on the code, never the copy.

The coordinator writes a workflow for its chat as a row in `workflow_compositions`, which touches no file, and proposes one with `workflow_proposals`; only the user starts it. A row in `workflow_saves` puts a composed workflow into the project. Files under `.paintedwolf/` decide how agents work there, so each save asks once, with the path and the whole file to read, and a project rule against writing that path refuses it. An approval covers exactly the bytes it showed.

## Blueprints

A Blueprint is a governing Markdown file under `.paintedwolf/blueprints/`: project content, inspectable, editable, and commit-worthy, addressed by the stable UUID in its frontmatter rather than by path. A run may bind one Blueprint. Approval binds the reviewed bytes, not the path: editing approved content supersedes the approval and deleting it revokes the grant. A Blueprint-consuming workflow must declare a phase that writes it, so a person never approves an untouched scaffold; the document stays a draft until host-set lifecycle state says otherwise, never because the model claims it.

A workflow may set `blueprint_label` in its manifest. The project blueprint list shows this label when the blueprint has one compatible workflow and that workflow declares a label. All other blueprints use “Blueprint”.

Plan progress, the ordered checklist that spec posture guidance reports while a plan is drafted, is declared per workflow id in the plan pack's host file [`plan/host/plan-milestones.yaml`](../lycaon/config/packs/painted-wolf/plan/host/plan-milestones.yaml), not in the manifest, so sealed versions of a workflow report the same checklist as current ones. Each milestone has an `id` that the host completes from the plan text and dispatch counts, a `label`, and `next` copy. `skipped_by` names the phase whose skip marker checks the milestone off. Bundled refusals name milestones by id so their phase numbers and labels follow the same checklist. Copy may render host values such as `{{ required_stub_labels }}`. Load refuses a declaration whose ids differ from the host's completion predicates in either direction, copy that names an unknown host value, and a `skipped_by` that is not a phase of every shipped version of the workflow, bundled or sealed. A project or session overlay that lacks a declared `skipped_by` phase still loads; the declaration does not apply to it, and it reports no plan progress, like a workflow id without a declaration.

## Invoked workflows

`invoke_workflow` is a bounded subroutine call. The child takes the parent's approved Blueprint bytes (rechecked at invocation), its own Blueprint, or none. Phase entry commits the parent pause and child start before any coordinator work, and a wake resolves the active leaf, so it starts the child rather than resuming the paused parent. An invoked workflow may not invoke another, and its execution path must terminate; both are checked before activation. A failed child releases its paused parent.

## Explain notes

A phase the host holds has nobody to speak while it runs, so `explain:` gives it a note, written as a `workflow_explain` row naming the records the phase waits on (a scan pass or topology stages). The note is presentation: it stays out of model history and search, and it changes no gate. Declaring it on a phase the host cannot hold fails load.

## Reports

Reports are projections of durable run, evidence, finding, decision, and artifact state; the document is generated from that input and is not the canonical record of the outcome. One deterministic renderer serves every report workflow; a manifest names its conclusions but cannot add, remove, or reorder sections.

The rating is the review's call bounded by the facts: the closeout gate refuses a rating milder than what the findings' declared answers already decide. Completeness is the host's call from run facts. Every scanner group is accounted for by a claim or a reasoned set-aside before the report closes. A document the closeout could not complete is stored with its defects, stays downloadable, and fails the run as `REPORT_NOT_ACCEPTED` instead of passing the delivery gate.

## Composition and proof layers

Bundled and extension workflows carry reusable behavior, project workflows carry repository process, and session composition is bounded to one-off sequencing. Resolution produces one effective manifest, and validation checks that graph.

One proof cannot stand in for another. A workflow gate says whether a phase may leave; a tool receipt says what effect ran; source verification says whether a passed check is current; grounding says whether a claim resolves to observed evidence; authorization says what allowed or denied an effect.

## Session concurrency

A session admits one coordinator turn at a time. Workers are durable child sessions with private state, and human actions use workflow revisions. Concurrency lives in worker jobs and background operations, never in competing writers to one transcript or run.
