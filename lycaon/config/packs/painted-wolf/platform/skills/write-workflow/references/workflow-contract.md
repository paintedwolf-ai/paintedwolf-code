# Project workflow contract

Maintained source of truth: the SDK Workflows page, <https://paintedwolf.ai/sdk/workflows/>. Do not treat bundled workflow prompt bodies as a public template.

## Path

```
{workspace}/${overlay_dir}/workflows/<workflow_id>/workflow.yaml
```

A bare `${overlay_dir}/workflows/<name>.yaml` does not load. Extension-pack workflow units live at `workflows/<id>/workflow.yaml` inside a pack (unit id `workflows/<id>`) and may use bundled domain leaves; project overlays may not.

## Request contract

Every effective workflow declares how it obtains its request:

```yaml
request:
  cadence: once # optional; once is the default
  question: What should this workflow focus on?
  default: Review the project broadly. # optional
```

Explicit invocation text wins. With no text, the host uses `default` when present; otherwise it immediately opens `question` as durable user input. Use `cadence: each_turn` for an ambient conversational workflow that accepts a new request on every turn. Session attachment is activation only and does not itself open the question. Invoked children inherit the parent request.

## Generic gate kit (project overlays)

Use the `overlay` field in `schemas/workflow_vocabulary.json` to find supported project gates. Each leaf inside an expression or named gate wrapper must be available on that surface.

`complete_when` accepts `gates_satisfied` (which requires a non-empty `gates: […]` — the one form the validator refuses when the list is empty), `gate_satisfied:<leaf>`, a bare leaf from the kit, or a boolean expression over those identifiers. A terminal phase must use `complete_when: orchestration_complete`. Terminal entry is an atomic host completion sink: do not bind coordinator work, feedback, obligations, or invocation to it.

## Approval and child workflows

Every `human_approval:` phase is Blueprint-backed; the manifest must declare `blueprint:` and approval binds the reviewed bytes. Approval readiness requires materialized Blueprint content, not the generated scaffold. Keep document frontmatter at `status: draft`; `approved`, `implementing`, and `done` are host-set lifecycle states.

A phase that authors or revises the Blueprint declares `blueprint_write: true`. Every Blueprint-consuming workflow needs at least one declared writer phase{% if command_runs_programs %}, and each writer's resolved coordinator surface must include mutating `command` for Blueprint writes{% endif %}. A verdict-producing decision workflow writes its durable selection report before submitting the verdict or exposing approval.

Every `invoke_workflow:` block must declare `blueprint: inherit | own | none`. `inherit` requires an approved parent Blueprint, `own` creates one for the child, and `none` requires a documentless child. Children cannot invoke another workflow and must have a terminal child path. Use `child_complete_when:` plus optional `child_gates:` when the child needs a different completion proof, and `child_next:` on a looping phase when the child needs a finite exit while the root run keeps its ordinary contract.

An approval that enters an invocation phase wakes the current active leaf after the child start commits. Do not add a second parent wake or model-authored handoff; terminal root approval emits no coordinator wake.

Topology workers run under the session worker lifecycle and produce findings and evidence. The coordinator writes protected workflow-control artifacts such as Blueprints; pipeline stages do not promote worker overlays into those paths. Use `delegation_closeout_complete` to require planned workers to settle and meet their typed criteria.

## Forbidden on project overlays

An explicitly authored bundled-only predicate such as `plan_stub_valid` produces `domain_leaf_on_overlay`. The same check covers child phases, named gate wrappers, transitions and approval readiness. Each `agents[]` entry declares `tools: all | profile`. Unknown manifest fields fail load.

## Leaveability (host facts)

The coordinator leaves a phase, gives a verdict and plans workers with rows in the session records, so the surface needs `command` for each of these. A file that names a retired workflow tool in `coordinator_surface` still loads; the host reads the name as `command` with the permission for that row.

| Host fact | Required tools on the resolved surface |
|---|---|
| Advance policy is coordinator | `coordinator_surface: [command]` |
| Phase binds a user decision | `coordinator_surface: [ask_user, wait]`, plus `[command]` when advance is coordinator-controlled |
| `review_loop:` phase block | `coordinator_surface: [command]` |
| Surface lists a progress-gated tool | `coordinator_surface: [update_progress]` |

A `review_loop` whose `verdict_schema` has a `claims` member declares `claim_statuses`, mapping each status word to `held`, `failed`, or `open`; add `brief_label` to list the review as a check in the report. A report workflow may declare `controls.report.brief`: the rating question, the facts each rated finding answers, and the levels those answers decide, the last level without conditions.

Declare each phase's `coordinator_surface` and `surface_template` explicitly.
The surface catalog supplies its required base mode. Set `mode_refs` only as an
intentional phase override; project overlay phases must still provide the
explicit binding fields required by overlay validation.

## Validator commands

```bash
pw workflow validate
pw workflow validate --json PATH…
```

Diagnostics expose `field` / `code` / `message` / `replacement`. Branch on `code`. Green means the recipe loads and phases are leaveable — not that the model will behave well in production.
