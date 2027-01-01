# Painted Wolf Code — technical documentation

These pages explain the design of Painted Wolf Code and its local engine: the problem each subsystem solves, its model, and the invariants that keep it coherent.

They are a map, not a book: start with [Architecture](architecture.md), then the row below that matches your change.

## Design principles

- **The host is authoritative for consequential state.** Den renders and requests; it never reconstructs policy from prose.
- **One invoked operation has one subsystem owner.** That owner settles its outcome, evidence and recovery.
- **Machine state outranks transcript text.** Natural language teaches the model but never becomes a host control signal.
- **Facts outlive projections.** Durable history and evidence stay authoritative; prompts, views, indexes and caches may be compacted or rebuilt.
- **Capability is bounded at the effect.** Attached folders, confinement, mediated egress and host-authored approvals decide what can happen.
- **Parallel work is isolated and reconciled.** Workers write in private workspaces; the host lands reviewed results and records what was integrated.
- **Claims bind to evidence.** Receipts, findings and citations separate a supported result from plausible prose.
- **Composition is data.** Workflows, tools, prompts, rules, providers and extensions are catalogued and validated, not scattered runtime branches.
- **Durable surfaces evolve explicitly.** Stored, wire, project and agent-public contracts change by the rules in [Compatibility](compatibility.md).

## Start here

| When you change | Read |
|---|---|
| The turn, session or workflow runtime | [Architecture](architecture.md), [Platform ownership](architecture.md#platform-ownership), [Session](session.md), [Workflows](workflows.md), [Coordination](coordination.md), [Worker result contract](worker-result-contract.md), [Grounding](grounding.md), [Decision engine](decision-engine.md) |
| Projects, files and search | [Projects](projects.md), [Project overlay](project-overlay.md), [Chat databases](chat-databases.md), [Files stage](files-stage.md), [Files live layer](files-live.md), [File briefing](summarize.md), [Source navigation](source-navigation.md), [Search](search.md), [Git](git.md) |
| What the model sees and does | [Prompt assembly](prompt-assembly.md), [Tools](tools.md), [Host records](host-records.md), [Agent contract](agent-contract.md), [Agent tool feedback](agent-tool-feedback.md), [Open Agent Rules](open-agent-rules.md), [Prompt attachments](prompt-attachments.md), [Asking the user](coordinator-ask-user.md), [Agent policy standard](agents-md-standard.md) |
| Models and spend | [Providers](providers.md), [Cost](cost.md), [MCP](mcp.md) |
| Den, the desktop client | [Host contract](host-contract.md), [Den](den.md), [Den chat items](den-chat-items.md), [Den notices](den-notices.md), [Context menus](den-context-menus.md), [Keyboard shortcuts](keyboard-shortcuts.md), [Accessibility](accessibility.md), [Visual surface](visual-surface.md) |
| Security and trust | [Security](security.md), [Authorization](authorization.md), [Secrets](secrets.md), [Privacy](privacy.md), [Detection packs](detection-packs.md), [Scan findings](scan-findings.md), [Scan supply chain](scan-supply-chain.md), [Supported languages](supported-languages.md) |
| Extensions | [Extend](extend.md), [Agent prompt template](agent-prompt-template.md), [Theme tokens](theme-tokens.md), [Licensing](licensing.md), [Trademarks](trademarks.md) |
| Stored or shared formats | [Compatibility](compatibility.md), [SQL persistence](sql-persistence.md), [Naming](naming.md) |
| Building, testing and releasing | [Dev tasks](dev-tasks.md), [Test strategy](test-strategy.md), [Coordinator benchmark](coordinator-benchmark.md), [Package layering](package-layering.md), [Dependencies](dependencies.md), [Dependency inventory](operations/dependency-inventory.md) |

## Machine contracts

Pages link to these sources for exact sets and shapes instead of repeating them.

| Surface | Source |
|---|---|
| HTTP wire | [`openapi/`](openapi), bundled into `openapi.yaml`; the Go API structs in `lycaon/pkg/api/` and the Den types are generated from it and change together |
| Closed wire vocabularies and event topics | [`openapi/vocab/`](openapi/vocab/README.md) |
| Event payload and theme schemas (generated) | [`schemas/`](schemas) |
| Runtime-compiled schemas: rules, anchors, detection, host resources, workflows | `/schemas/` at the repository root |
| Shipped workflows, tools, prompts, rules, providers and packs | `lycaon/config/` |
| Database shape | `lycaon/internal/db/schema.sql` |
| Host-authored transcript markers | Generated from the host marker catalog |

## Documentation standard

A page states the problem, the model, the invariants with why each holds, the tradeoffs, and a link to the machine source. It holds no inventory that a schema, catalog, Taskfile, generated file or code already holds: no tool, field, route, enum, code, flag, file or test lists, and no line-by-line walkthroughs. When unsure whether a sentence earns its place, cut it.

Pages describe the shipped product. They carry no history voice (what changed and when, issue or pull request numbers, release notes) and no status voice (what is in progress or planned). Use sentence case, and "Painted Wolf Code", never "lycaon", in product copy.

A concept page targets at most 1,500 words, with a hard limit of 2,500. An operations page targets at most 2,500, with a hard limit of 3,500. Generated pages are exempt. Diagrams show authority, lifetime, state and causality in domain nouns, and replace prose rather than repeat it. New top-level pages are for new concept families, not plans or inventories.
