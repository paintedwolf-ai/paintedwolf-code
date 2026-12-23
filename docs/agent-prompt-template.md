# Agent prompt templates

Agent prompts are composed from versioned catalog templates over typed host facts. Templates teach behavior and present current state; they do not create tools, permission, workflow state or enforcement.

**See also:** [Prompt assembly](prompt-assembly.md) · [Open Agent Rules](open-agent-rules.md) · [Agent tool feedback](agent-tool-feedback.md) · [Coordination](coordination.md) · [Workflows](workflows.md)

**Machine truth:** per-pack `agents/`, `guidance/`, `shared/` and `host/bindings/` units under [`lycaon/config/packs/painted-wolf/`](../lycaon/config/packs/painted-wolf) · [anchor catalog](../lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml) · [`anchor-binding.schema.json`](../schemas/anchor-binding.schema.json) · [`_persona-contract.yaml`](../lycaon/config/packs/painted-wolf/platform/agents/prompts/_persona-contract.yaml) · [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml) · [`docs/generated/host-facts.md`](generated/host-facts.md) (generated) · `lycaon/internal/prompts/`

## Why prompts are composed

One monolithic system prompt would mix stable role identity with workflow instructions, current host facts and temporary feedback. Composition keeps each concern isolated and replaceable:

```text
role contract + playbooks + workflow surface + current host facts + timely guidance
```

The resolved prompt source captures every template byte: catalog units plus the admitted site and project override snapshot. A turn frame supplies facts. Rendering joins the two at a known revision, which is part of prompt-cache identity and is reported by the authoring tools.

Which guidance renders is a function of typed host facts and the tools a call offers, never a learned decision. A unit with `attaches` renders exactly while one of its tools is offered; every other unit renders on its declared hosts and modes. The decision engine chooses tools and skills, not guidance ([Decision engine](decision-engine.md)).

## Anchors and bindings

Anchors name lifecycle moments (tool pre-invoke and post-invoke, phase exit, turn closeout, worker finalization, and the `inject.*` prompt surfaces). The catalog defines timing: host code emits an anchor with its typed envelope, and bindings decide which template applies. A rule guard and an informational prompt therefore share one observation without restating when it happens.

Emit-time fields describe the event (tool identity, rejection code, phase, receipt, result status) and are frozen when the anchor fires; a binding whose selector fact is missing does not match. Render-time fields are presentation context, such as current limits or labels, and cannot change what the event means. Event identity never comes from template text: if a template needs a fact, the envelope carries it.

## Roles

A worker is three layers. The archetype holds the stable role, method, tool discipline and output posture shared by many workers. A playbook holds a reusable domain procedure. The agent row binds them to one dispatchable worker with its profile, skills and a small delta. Agent rows live with the pack that contributes the agent, so installing or removing a pack keeps identity and prompt bytes together.

The coordinator has its own standard because it orchestrates rather than performing a bounded task: preserve the person's intent and authority, choose direct or delegated execution, write complete worker charters, track the batch and evidence ledger, ask the person only through the host decision channel, synthesize findings, and close against workflow gates. Workflow, roster, limits, resources and roots come from the turn frame; templates never rediscover them.

Later layers may narrow or contextualize earlier ones but never replace their authority: content-authority boundary, role contract, playbooks and agent delta, workflow and phase surface, tool and agent rosters, current obligations and grounding state, timely anchor guidance, then the conversation projection.

## Templates and the host

Host code supplies typed facts; templates decide how they are explained, so prose stays editable without becoming enforcement. Templates may explain state, teach a sequence or decision rule, name available tools and remedies, format bounded collections and point to obligations. They may not add a tool or worker to the roster, claim a gate passed, grant filesystem or network authority, decide a transition, infer state from transcript text or weaken a rejection. Host enforcement proceeds even if a template is missing or badly worded; template validation makes poor wording visible but is not the security boundary.

Callers assemble the variable map, and the renderer does not filter it, so a new fact is never silently dropped by an allowlist. Callers bound every collection before rendering; when rows are omitted, the data carries a count and the template says the view is partial. Byte budgets are an authoring and release guard measured on the final render, not a runtime gate, and a failing cap names the artifact so repetition can be removed at the right layer.

Rendered agent prompts carry a small set of required headings (role, method, tools and limits, evidence, result) so roles stay inspectable through composition. They describe responsibilities, not layout, and are validated on the final composed output, because source fragments cannot prove the rendered prompt is coherent.

## Reachability and progressive disclosure

The loaded schema set and the reachable capability set are different facts. Schemas not on the call are listed by name with a short description under "Loadable tools", and `request_tools` loads them; loading grants no permission. Initial guidance covers loaded and requestable tools so the agent can choose an action and understand its sandbox. Detailed operating procedures follow the exact tools offered on each request: `inject.tool_procedures` is rebuilt per call, pinned through fitting and never stored, so a loaded tool gets its procedure before use and a narrowed tool loses it. A render failure stops the request rather than offering tools without their procedure.

Rendered copy is read as claims by grammar, never by wording. A backticked tool name or call claims reach, whatever the sentence around it says, so copy naming a tool the reader may not reach is guarded by the fact that makes it reachable. A call to a requestable tool follows an exact `request_tools` call in the same paragraph or list item. Arguments are claims only inside a call, and host values that are not tools render outside backticks. The host binds exact call strings; the pack owns the words. A render-time check applies this grammar to every shipped template, kick, inject and skill in each host state.

Tool schemas own arguments and limits; prompts show required signatures, not a second argument catalog. Teaching stays explicit where schemas are not enough: the survey ladder, when to start with `summarize`, how to read anchors and digests, and recovery after a sandbox refusal.

Skills are task procedures under host policy and user scope, never extra authority. The stable prompt teaches the `skills_read` procedure without listing skills; the tool resolves a plain-language need to one skill and opens it. Pack skill bodies and references render over the caller's surface variables, so they mention optional tools only when the caller has them; project skills stay literal.

## Signals and context

One fact has one primary explanation per turn. Stable guidance belongs to the role template, current phase state to the workflow block, an event's correction to its anchor guidance. Deduplication uses anchor, rule and turn identity, never prose comparison; if two templates repeat a rule, it moves to its owner.

Prompt content is proportional to the role and the stakes: principles once, current facts rather than history, exact remedies rather than exhortation, optional procedures read only when needed, and evidence requirements only when the active phase declares them. Leaf work gets no survey sermon; high-risk build or repair work gets explicit evidence and verification obligations. Host facts decide which surface is active; templates explain it.

## Overrides

Site and trusted-project `prompt_files` may override declared template references, by ref and under project trust policy. Includes stay inside the admitted template environment. Overrides change what the model is taught, never Go-defined facts, OpenAPI, tool schemas, workflow state or authorization. An override that fails to parse or render is rejected with attribution; the host never falls through to a partly mixed prompt. `pw prompts render` previews any template or skill through the same resolver and engine a session uses.

## Testing prompts

Test structured contracts, not prose. System-derived tests render every shipped template for each host state the coordinator and workers resolve, fail when a host input has no case, apply the claim grammar, and check that each condition of a compound guard can change a decision on its own. Review-loop instructions are tested by generating admitted and rejected verdicts from the workflow catalog. No test asserts a preferred sentence. Mocked tests establish routing and prompt contracts; they do not show that a model reliably chooses the right tool, which only authorized live evaluation over the corpora in `lycaon/test/fixtures/eval/` can. If a procedure needs a guarantee, model it as a typed contract first.

## Invariants

- Catalog templates supply instruction text; host code supplies typed facts.
- Guidance is a function of typed facts and offered tools, never of a learned decision.
- One turn frame feeds every current-state render.
- Anchors schedule both guards and guidance.
- Each composition layer has a distinct responsibility.
- Overrides change instruction content but never host authority.
- Rendered collections are bounded, inspectable and honest about omissions.
