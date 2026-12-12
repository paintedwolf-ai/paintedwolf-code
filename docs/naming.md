# Naming

Product names versus engine names, and one functional id per concept.

**See also:** [Architecture](architecture.md) · [Docs map](README.md) · [Trademarks](trademarks.md)

---

## Product naming (canonical)

- **Painted Wolf Code** is the product: the desktop app and its local engine. Never shorten it to "Painted Wolf", which is ambiguous, and never call it "Lycaon" or "Lycaon Den" in UI, user-facing docs or bundle metadata.
- **Painted Wolf Code SDK** is the authoring surface: schemas, `pw workflow validate` and `.paintedwolf/` content.
- **Bialy** is the local decision engine, built on Laya.
- **Small**, **Medium** and **Large** are our names for the local generation models, and the only names user-facing text uses. Design docs may name the base models where it matters: Small is Gemma 4 E4B, Medium is Gemma 4 12B, Large is Meta Muse Glimmer 30B.
- **Crossbar** is the unified search and command overlay.
- **Lycaon** is the engine codename, confined to the Go module path, `lycaon serve` and the `lycaon/` and `lycaon-den/` source directories. Den is the frontend directory, not a product name.

The repository is `paintedwolf-ai/paintedwolf-code`. OS identity values (bundle id, binary names, config directory names) each have one source: `lycaon-den/shared/brand.ts` for the app and [`configdir`](../lycaon/internal/configdir/configdir.go) for the engine, which Den and `scripts/config-dir.sh` mirror.

Release installs keep their device root at `~/.config/paintedwolf/` and development builds at `~/.config/paintedwolf-dev/`; the two never cross-read. The root sits at the same place on every platform and ignores `XDG_CONFIG_HOME` on Linux. It holds configuration, the store, project data and credentials together, which the XDG base directories would split; the vault binds each identity to the root's path, and the protected launch hands the engine only session facts, so a root chosen by an inherited variable would quietly open a different, empty device. `~/.config` is also XDG's default.

### Settings vocabulary

Settings panels have one label each: **AI providers** (never bare "Providers" or "Models"), **MCP providers** (never bare "MCP"), **Security scanners** (never "Scanners" or "Security") and **Extensions**. A **pack** is the unit a person installs, enables or removes; a **unit** is one contribution inside a pack, which a project may turn off. Labels shared by device Settings and Project configuration are single constants in [`settings-nav-model.ts`](../lycaon-den/src/settings/settings-nav-model.ts), so the two surfaces cannot drift.

## Policy

- **One name.** A concept has one functional id everywhere, such as `instruct_worker`, with no prefixed second id in rules.
- **Rename in place.** Change the registry, handler and YAML together; never add a second name for the same concept.
- **Fail closed.** Contract tests reject forbidden ids in `config/` and rule YAML. Workflow condition ids have a machine denylist, [`internal/conditions/forbidden.go`](../lycaon/internal/conditions/forbidden.go), where each refused id names its successor.
- **No metaphors.** Ethology words such as `den`, `rally`, `scout` or `critic` are not tool or API names.

## Namespace

Postures (`spec`, `build`, `orchestrate`, `vet`), workflows, phases, topology stages and evidence types are separate layers that reuse words: `plan` is a workflow id, a phase id and a topology stage name, and they are three different things. Always say which layer you mean. A posture names a stage and its invoke rules, not a tool profile ([`session-postures.yaml`](../lycaon/config/packs/painted-wolf/platform/host/session-postures.yaml)); phase ids are declared per workflow, and stage names per topology.

## Blueprints, plans and artifacts

A **blueprint** is a governing Markdown file under `.paintedwolf/blueprints/`, listed in the Blueprints library ([Workflows](workflows.md#blueprints)). **Plan** is the `plan` workflow. An **artifact** is durable evidence or media, never governing Markdown.

## “Draft”

“Draft” names three unrelated things, so bare “draft” is ambiguous:

- A **draft project** has only the host-created scratch root; `is_draft` is computed from that shape ([Projects](projects.md#draft-project)).
- A **composer draft** is unsubmitted, client-local chat state on Home; abandoning it leaves nothing behind ([Projects](projects.md#local-draft)).
- A **blueprint draft** carries `status: draft` in its frontmatter: written by the agent and awaiting a person's approval ([Workflows](workflows.md#blueprints)).

A project's draft status says nothing about a blueprint's approval, and neither is the composer's local state.
