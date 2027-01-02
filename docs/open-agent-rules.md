# Open Agent Rules

Open Agent Rules (OAR) is the typed observation-and-effect layer used for agent guidance and policy. Rules evaluate host facts at named lifecycle anchors and request a bounded host effect:

```text
typed host observation + declarative condition -> host effect channel
```

A rule does not execute code, parse transcript prose, grant capability or mutate workflow state.

**See also:** [Agent tool feedback](agent-tool-feedback.md) · [Agent contract](agent-contract.md) · [Grounding](grounding.md) · [Authorization](authorization.md) · [Extend](extend.md)

**Machine truth:** spec <https://openagentrules.org/spec/1.0/> · [`schemas/oar/`](../schemas/oar) (vendored schemas, vocabulary and conformance corpus) · [engine declaration](../lycaon/config/packs/painted-wolf/platform/host/anchors/oar-profile.yaml) (profiles, anchors, every `paintedwolf.*` fact with its type, detectors, limits) · [anchor catalog](../lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml) and `host/bindings/` · `lycaon/internal/oarcore/` and `lycaon/internal/oar/` · pack `policy/` units · [`schemas/guidance_registry.json`](../schemas/guidance_registry.json) (generated) · [`docs/generated/host-facts.md`](generated/host-facts.md) (generated)

Painted Wolf Code implements OAR 1.0 in full: the core tier and the `filesystem`, `content-safety` and `mcp` profiles, and it passes every fixture in the vendored corpus. `oarcore` is the standard's engine (document model, condition checker and evaluator, copy grammar, selectors, fact environment); `oar` binds it to the host's fact providers, anchors, counters, detectors and delivery. The SDK covers writing rules; this page explains the design.

## Why rules are separate from host code

Policies such as when to nudge an agent to ground a claim, block an unsafe completion claim or warn on a suspicious observation need to evolve as declarative content. Writing each case in control flow would mix facts, wording, timing and enforcement. OAR separates them: host code observes and freezes facts, an anchor defines when evaluation is meaningful, a rule composes typed predicates, an effect maps to one host channel, and a binding or template explains the result. The host stays authoritative because it supplies the facts and implements every effect.

```mermaid
flowchart LR
    H[Host lifecycle anchor] --> F[Frozen fact snapshot]
    F --> R[Evaluate admitted rules]
    R -->|no match| N[Continue]
    R -->|allow| P[Explicit pass, no other effect]
    R -->|warn| W[Non-blocking host observation]
    R -->|nudge| U[Structured next-turn guidance]
    R -->|block| B[Structured rejection]
```

Evaluation is deterministic over an admitted rule set and a frozen fact snapshot. Rules request typed observations lazily; a provider failure follows the rule's `on_error` policy. Model classification is not part of evaluation.

## Rule documents

Identity is the document's `namespace` and `id`, independent of file and package names, and the `id` is the stable `Code:`. The documents loaded together form one rule set: duplicate identities across packs are load errors, even when `own` or `disabled` would hide one. Configuration cannot disable or downgrade a rule whose `mandatory` is true. Codes are agent-public; a meaning is never reused, and deprecation names its successor.

The world is closed. Unknown fields, facts, values, effects or parameters fail validation, and a rule names every non-core fact it reads in `requires_facts`, so a fact this host does not provide fails the load by name. Host metadata the standard leaves to implementations (provenance channel, rejection category, copy scenarios, audience, review identity, deprecation) rides in `x-paintedwolf-` fields, which other engines ignore and which never affect a decision.

Copy members (`what`, `cause`, `why`, `fix`, `instead`, `message`) bind facts through the standard's copy grammar. A `kind: hint` document carries static copy for a code the host raises itself and is never evaluated; a deprecated code stays a hint after its rule stops deciding, so its meaning stays known.

Some units in pack `policy/` directories are not OAR documents: flat copy units with no `spec_version`, whose `emit` names where the host draws them (appended to a tool result, shown by Den, or placed in an inject block). They bind host data the raising code supplies, which static OAR copy cannot carry. They are copy, not conditions. A rejection a tool returns is always an OAR rule on `tool.rejected`, and a new conditional hint is always authored as an OAR rule.

## Kinds and anchors

`kind` is one of `schema`, `policy`, `invariant` or `detector`, and it fixes evaluation order and nothing else. An engine never derives a threshold, weight or decision from it; kind and effect are independent axes. Detectors project an observation for later rules or provenance, never a verdict.

An anchor names a host lifecycle observation: tool pre-invoke and post-invoke, a rejected tool, coordinator turn closeout, a withheld mid-turn note, worker finalization (on the complete parent envelope, before the worker result is projected), content input and output. Anchors are the one timing source for both guards and informational prompt injection. Host code emits one anchor with typed facts, and bindings select templates for informational effects, so a check and its explanation cannot drift onto different moments. The standard fixes eight core anchors; the profile map binds each to a catalog anchor, and rules written against core anchors are the portable subset.

Copy members (`what`, `cause`, `why`, `fix`, `instead`, `message`) are top-level fields that bind facts through the Appendix B grammar: `{{ fact }}` and `{% if [not] fact %}…{% else %}…{% endif %}`. Copy that sends its reader to the user and can reach a worker reads `paintedwolf.worker_leg`, because a worker reaches the user only through its coordinator. Host metadata such as the provenance channel and category lives in `x-paintedwolf-` fields and never decides whether a rule fires. The host reads a few of those fields to treat the code's later handling alike, as the table below says.

A selector has one clause, `tools`. Everything else a rule scopes on is a fact its condition tests, such as `paintedwolf.session_role == "worker"` or `paintedwolf.operation == "find"` for the native operation beneath `command`. A rule may subscribe only to anchors whose fact environment satisfies its condition, and the validator catches impossible references before a pack takes effect.

Bundled stock rules may declare `selector.x-paintedwolf-tools` in place of `tools`. The registry resolves each term against the embedded callable tool contracts before OAR validation. Terms form a union. Within a term, `class`, `family`, `native` and a dotted `argument` path must all match. Add `required: true` to require every part of that path. Each term must select at least one tool. Installed rules use the portable `tools` clause.

## Facts and conditions

The fact environment is closed and declared before any rule compiles, in three tiers: core facts present at every anchor (tool identity, arguments, engine counts), the standard profiles' facts, and host facts. Host facts are published as `paintedwolf.<name>`; the prefix keeps a portable rule from binding this engine's vocabulary. Detectors publish only the content-safety profile's facts; a finding naming any other fact is refused. A fact provider is registered under the fact's published name, and an undeclared name is refused.

To add a host observation, declare its public signature in the engine environment and bind it to the typed source at each applicable anchor. Use the declared value or function in the rule condition. Include a production-path case that varies the source independently of presentation data and checks what the rule actually observes. The shared reference and qualification requirements also apply to observations exposed through a Reader. [Host fact contract](architecture.md#host-fact-contract)

| Field | Meaning |
|---|---|
| `x-paintedwolf-emit` | Provenance channel (`guard:…`, `rule:…`, `banner`) |
| `x-paintedwolf-category` | Rejection category, part of the code's agent-public meaning. Required; loading refuses a category the policy vocabulary does not declare |
| `x-paintedwolf-scenarios` | Copy renders that authoring checks |
| `x-paintedwolf-reasons` | The words for each value of a [closed set of reasons](openapi/vocab/README.md#reasons-of-a-policy-code) |
| `x-paintedwolf-evidence` / `x-paintedwolf-context-schema` | Evidence notes and the template keys a copy-only unit requires |
| `x-paintedwolf-audience` | Tool profiles that may receive the rule |
| `x-paintedwolf-status` / `x-paintedwolf-successor` | Deprecation and the code or boundary that replaces it |
| `x-paintedwolf-prerequisite-tool` | The tool whose completed call clears the refusal, so the refused call can be retried. Loading refuses a tool with no live contract |
| `x-paintedwolf-prerequisite-record` | The relation of the records database in which a change clears the refusal. Loading refuses a relation the agent cannot change |
| `x-paintedwolf-decided-by` | Whether the refusal is decided only by what the repeat guard sees (`host`) — changes by the chat's own calls, the mode, a person's approval or message, results of jobs and workers, and files in attached folders — or can depend on anything else (`outside`). Use `host` only when nothing else decides; when in doubt, use `outside`. Omitted defaults to unknown (treated as `outside`) |
| `x-paintedwolf-families` | Closed host families the code joins, such as `invalid_arguments` or `citation_repair`. Host code that treats several codes alike reads the family, never a list of codes. Loading refuses an unknown family |

The policy vocabulary (`policy-vocabulary.yaml` in the platform pack's host folder) declares every category, `severity` value and emit channel (the part of `x-paintedwolf-emit` before the first colon), each with the `ui_visibility` a tool result carrying the code takes in Den. A result is `benign` when any of the three declares `benign`, and `normal` otherwise. Loading refuses an undeclared value. The host reads the shipped vocabulary only; a config overlay does not change it, so every code keeps the visibility its generated constant carries. A category may also declare an `isolation_disposition` (`retry`, `human_decision` or `control_plane`); a code in the `isolation` family takes its category's disposition, and loading refuses an `isolation` code whose category declares none.

Facts are observations, not verdicts. Good facts: the tool name and admitted arguments, whether the executor applied confinement, the active phase and open gates, evidence receipt counts, worker state from the ledger, a structured MCP error code. Bad facts: "the user probably wants deployment" inferred from chat, "the change is safe" because no keyword matched, "the destination was observed" when it was only declared. Facts use neutral polarity (`verification_receipt_count == 0`, not `agent_failed_to_verify`), so the rule owns the interpretation and a new policy needs no new host boolean. A contract test keeps verdict-shaped facts out of the catalogue.

Compose observations rather than echoing a validation code. A schema rule may test which argument check failed; policy and invariant rules compose the underlying observations instead.

Conditions use the standard's closed expression language: typed comparisons, membership, boolean logic, string builtins and declared observation functions. Absent observations take their declared zero; unknown names and type mismatches are load errors. There are no regular expressions, and chat or transcript prose is never a fact. Text matching happens only on sanctioned event sources such as detection-pack command fields, outside this layer. Observation functions have declared names, argument types and costs, and cannot read the filesystem, network, database or transcript beyond facts captured for the anchor.

MCP payloads vary by provider, so device bindings project registered call and result fields into a small generic fact set (identity, success, declared error code, subject, resource). Bindings read fields, never prose, and the facts grant nothing. Content-safety anchors publish one entry per segment, in segment order (`paintedwolf.content_roles`, `paintedwolf.content_origins`, `paintedwolf.content_authorities`, `paintedwolf.content_trust_tiers`, `paintedwolf.content_sources`), with `paintedwolf.content_segment_count`; a rule may act on where content came from but cannot scan it to decide whether it "looks like instructions".

`paintedwolf.tool_arg_string`, `paintedwolf.tool_arg_int` and `paintedwolf.tool_arg_bool` read one tool argument by name with that type and return the type's zero value when the argument is absent or holds another type.

## Effects

`effect` is `block`, `warn`, `nudge` or `allow`. A block returns a structured rejection from the guarded transition; a warn records a non-blocking observation; a nudge queues structured guidance for the next coordinator turn; an allow records an explicit pass that cannot override another rule's outcome.

The first enforced block short-circuits the occurrence. Otherwise a nudge outranks a warn, and within the winning effect the first firing rule decides. Each occurrence delivers one decision with one stable code; the applied-rules trace keeps every rule's outcome. Composition falls out of the order: a specific refusal sorted ahead of a general one wins without any rule naming another.

There is no `ask` effect. Human approval is not an OAR effect; a rule that wants a human decision blocks with a remedy the person can act on, or nudges. `inform` belongs to anchor bindings, not rules. Rules never rewrite content: a content anchor either delivers what it observed or blocks it.

## Stateful effects

Rules are pure. Counters, deduplication, leases, retry ceilings and "already shown" state belong to the engine or the responsible subsystem.

Each occurrence reads a snapshot of counters keyed by rule and session. Firing enforced rules request increments or resets through `on_fire`, and another rule of the same namespace may read them. Monitored, non-matching and errored rules apply no side effects. The engine also keeps two runs per session and anchor: trailing occurrences blocked with one code, and trailing exact repeats of the current call. No host provider or fixture may supply those runs; host retry observations are separate host facts.

## Pack composition

OAR documents are extension units. Duplicate identities and mandatory disabling are rejected before resolved selection can hide a document, every admitted document is validated against the declared fact environment, and the immutable rule set is bound to the contribution frame revision.

Project policy is repository-controlled content. Once its exact bytes are approved, enabled policy only tightens within the project's effect ceiling. It cannot define facts, anchors, effects or device authority, and an edit invalidates the approval before the new rules apply.

If a policy needs an observation that does not exist, add one host fact at the enforcement boundary. Never approximate it with a keyword, filename, command name or model claim. The conformance corpus and pack fixtures run through the production loader and evaluator (`pw rules test`).

## Invariants

- Rules observe host facts and request bounded effects.
- Conditions are pure; providers and declared side effects have explicit error handling.
- Prose is rendered from catalogs and never parsed back into policy.
- State belongs to the engine or a domain subsystem, not the rule.
- MCP bindings project typed fields and grant nothing.
- Project rules cannot widen device authority.
- Stable codes and ids carry meaning; display copy does not.
