# Extend

Extension packs are versioned collections of declarative contributions. They let the runtime gain workflows, commands, policy, guidance, themes and related content without giving a pack arbitrary host authority. The SDK documents pack layout and every contribution kind for authors.

**See also:** [`lycaon/config/README.md`](../lycaon/config/README.md) · [Compatibility](compatibility.md) · [Workflows](workflows.md) · [Open Agent Rules](open-agent-rules.md) · [Project overlay](project-overlay.md)

**Machine truth:** `lycaon/config/packs/painted-wolf/` · `lycaon/internal/extpacks` (inventory, resolve, locks) · `lycaon/internal/extensionstate` (desired state, transactions) · `lycaon/internal/contribution` (compiler) · `lycaon/internal/contribframe` (runtime frame) · `lycaon/internal/hostresources` · `docs/schemas/` · contribution-frame schema in OpenAPI · generated [theme token reference](theme-tokens.md)

The central choice is separation: a pack says what it contributes, Resolve decides which bytes are effective, the contribution compiler decides whether those bytes are valid, and the host decides what an admitted contribution may do. A pack composes with the system; it never becomes part of the trusted host.

## Resolve algebra

```text
effective = provide(enabled packs) - disabled + selected collision winners
```

Resolve is order-independent: the same desired state, lock and pack bytes produce the same catalog. `disabled` removes one unit without forking a pack. When two packs provide one unit, `own` names the winner; an unresolved collision loads nothing, so conflicting behavior fails closed instead of being settled by load order. A cross-pack reference never pins its provider: removing the provider is always possible, and the dependent pack becomes invalid and says why. The platform pack must resolve, because it supplies the host's minimum frame.

Resolve captures the winning bytes, and consumers read them from the immutable catalog, so the catalog revision identifies what actually ran.

Contribution declarations, detection rules and credential-slot definitions carry their provider's identity in their id, so they never collide across providers and identical filenames never become a false contest.

### OAR policy identities

A policy unit's identity is its document's namespace and id, never a filename or package name. Two contributing documents with one identity are a load error, even when `own` or `disabled` would hide one, and a mandatory rule cannot be disabled or replaced. All admitted policy documents form one rule set ([Open Agent Rules](open-agent-rules.md)).

### Dependencies and locks

Desired state records direct intent; the lock records the complete solved graph, one version per package, with sources and integrity, so boot never depends on a live registry. A dependency is enabled while an enabled root requires it. Stock packs ship with the host; an incompatible stock dependency blocks only its dependents.

## Contribution language

Contributions are strict YAML with closed vocabularies: commands, menus, keybindings, editor actions, configuration, MCP requirements, search sources, typed operations and themes. Unknown fields or values are compile errors, which keeps the author contract inspectable and lets the host enforce every action before dispatch. Each kind adds reachability or presentation over a host-defined capability, never new authority:

- A command is the reusable behavior; menus, keybindings and Crossbar are projections of it. Its action comes from a closed union (workflow start, editor action, MCP tool, composer prefill, navigation, secure link, typed operation, and stock-only native dispatch), so a pack cannot invent an action kind or handler. A command no surface can reach is rejected.
- `when` decides relevance and `enablement` decides executability, over one small typed predicate tree of host facts. Conditions cannot manufacture facts, grant permission or read transcript prose, and the host rechecks them before side effects. A menu item's `state` reflects a predicate but never changes what the command does.
- An editor action picks a host-defined preset that fixes its write scope, and writing actions require the tracked document revision.
- A search source performs no work until a person activates it, and its results are untrusted data decoded strictly.
- A typed operation is a presentation-free capability with exact schemas. Operations compose acyclically, are never enumerable for execution, and are the only way to compose across packs, through a direct manifest dependency.
- An MCP requirement gates dependent contributions; it never installs or enables a provider.

## Themes

Themes assign colors and optional glyph geometry to a closed host vocabulary; the host derives ramps from a small required base. The compiler enforces contrast pairs, opaque foundational surfaces, valid geometry and safe SVG attributes, and Den receives validated nodes, never markup. A theme can replace the mark inside a control but not its size, behavior, identity or security meaning. A project may suggest a theme; the device chooses the active one.

A theme may declare generative palettes for editor windows and agent chats. No palette can make arbitrarily many colors distinct, so window labels never rely on color alone, and agents use their own muted recipe so their marks never look like another person's window. Defaults and bounds are in the [token reference](theme-tokens.md).

## Runtime frame and dispatch

Resolve and compilation produce one immutable contribution frame. Every entry point sends the same typed invocation, and the host verifies the frame revision, checks conditions and input, derives authority from its own policy, and dispatches through the ordinary path. A state-changing invocation carries an operation id, so a retry replays its first outcome. Front ends never interpret pack actions, because several client-side interpreters would drift on validation and security.

## Host resources

Some pack content configures an existing subsystem rather than declaring a composable unit: provider catalogs, session defaults, posture rules, anchors. It is controlled at pack scope, because disabling one file would break the subsystem's invariants, and each subsystem reads it from one fixed stock path, so an installed pack cannot replace it. The exceptions are additive data: detection rules, and device-only credential-slot units ([Secrets](secrets.md#credential-slot-extensions)). Host tools are discovered only through closed, non-command probes. Everything else is an ordinary resolved unit.

## Project scope and authority

Device packs establish the available catalog. An enabled project overlay may narrow or select from project-eligible units but cannot contribute device authority such as tools, host bindings, notices or MCP bindings. Project content applies only when the surface and the project are enabled, refused units stay visible as diagnostics, and install suggestions stay inert until accepted against their exact revision ([Project overlay](project-overlay.md#project-trust)).

Approval rules can refine an existing decision but never bypass confinement or mint a capability. An MCP binding turns one external tool's typed result into generic facts, adding observations, never permission.

## Detection packs (`host/detection-packs/`)

Detection packs are Sigma rule data over command and mediated-egress events. A match may add an approval ask; a miss changes nothing ([Detection packs](detection-packs.md#rehearsal)). A project may only enable an already admitted pack. A scanner is different: a process with its own lifecycle, which packs may require but never install or start. Process authority versus inert data is why the two are separate ([Scan supply chain](scan-supply-chain.md#security-scanners)).

## Install, update, and reload

Desired state records choices, never effective bodies. Device state lives in the configuration directory and project state under `.paintedwolf/`, each with its own revision and lock.

Every mutation is optimistic and atomic: it names the expected revision, compiles the whole affected catalog, and publishes desired state, lock and effective revision together, returning the complete projection so a client never races a second read. Updating one pack holds unrelated roots at their locked revisions and fails, naming the constraint, when a held root makes it impossible. Removing a pack never deletes a linked author folder.

## Skills

A skill adds instructions to model context, never tools, permissions or execution. It is offered only while the host resources and tools it names are reachable for the reader. The catalog stays out of the prompt: the agent asks `skills_read` for a need in plain words and gets one skill back, and the decision engine may preload a confident match at turn start ([Decision engine](decision-engine.md)). Without the engine, skills are listed by name. A preloaded body rides every call of its turn, so bundled skills are held to size limits.

## Prompt units

Instruction text ships as prompt units, each placed in a slot of the host templates. A unit attached to tools renders exactly while one of them is offered, so it arrives and leaves with its tool; any other unit renders on every call of its hosts and modes. No decision adds or removes a unit. Only the platform pack contributes always-on prose, so a pack cannot make itself permanent. A malformed stock unit fails the catalog; a malformed pack unit is reported and skipped. Units resolve like any other unit, and their catalog revision is recorded on every decision receipt.

## Invariants

- Resolution is deterministic and independent of discovery order.
- Effective behavior comes from captured catalog bytes; conflicts and unknown vocabulary fail visibly.
- Project content cannot widen device authority.
- Contributions select host-defined capabilities; they never define new authority.
- Every mutation publishes desired state, lock and effective projection as one transaction.
- A pack may be removed even when another references it; the dependent pack bears the diagnostic.
- Exact inventories belong to schemas, catalogs, OpenAPI and generated references.
