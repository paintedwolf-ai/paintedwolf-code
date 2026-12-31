# Detection packs

Detection packs are declarative Sigma rules that recognize known high-risk patterns in what the agent executes and may raise one additional approval ask. They are an openly incomplete overlay on the permission floor, not a second permission system. Two bundled packs also supply catalog data the floor itself reads; see [Packs that are floor inputs](#packs-that-are-floor-inputs).

**See also:** [Security](security.md) · [Authorization](authorization.md) · [Project overlay](project-overlay.md#detection-packs--project-enable-only) · [Extend](extend.md#detection-packs-hostdetection-packs)

**Machine truth:** runtime and event fields in [`internal/detectionpack`](../lycaon/internal/detectionpack) · rule and pack formats in [`schemas/detection-rule.schema.json`](../schemas/detection-rule.schema.json) and [`schemas/detection-pack.schema.json`](../schemas/detection-pack.schema.json) · bundled packs and authoring guidance in the [pack README](../lycaon/config/packs/painted-wolf/security/host/detection-packs/README.md) and the `write-detection-pack` skill · generated bridge packs from `lycaon/cmd/codegen-detection-packs`

The limit is the design:

```text
no match -> floor decides as with no packs loaded
match    -> floor still decides; overlay may add an ask
```

## Floor vs overlay

```mermaid
flowchart TD
    A[Proposed action] --> F[Containment and approval floor]
    A --> E[Host synthetic event]
    E --> S[Sigma evaluation]
    S -->|no escalating match| N[No overlay effect]
    S -->|escalating tool match| Q[Additional approval ask]
    S -->|escalating egress match| H[Hold mediated connection]
    F --> D{Floor permits?}
    Q --> D
    H --> D
    D -->|yes| R[Run within applied boundary]
    D -->|no| X[Reject]
```

The floor (confinement, path grants, egress rules, approval posture) is systemic: it covers actions nobody anticipated. A pack names consequential patterns somebody did anticipate. That asymmetry fixes what a match may do:

- **A match may add an ask, never grant or deny beneath the floor.** It cannot allow an action, clear another gate's ask, or refuse an action itself; the person decides on the card.
- **A miss never proves safety.** Sigma matching is evadable by construction, so an empty result means only that no rule fired. The floor decides exactly as it would with no packs loaded.

This is why evadability alone is not a reason to narrow a rule, and why a pack can be useful while partial.

## Packs that are floor inputs

`key-material` and `credential-stores` are the named exceptions. They are the single answer to "what is key material" and "what is a credential store", and the filesystem boundary reads their `WrittenFile` (and legacy `TargetFile`) literals directly (`detectionpack.BundledKeyMaterialPaths`, `detectionpack.BundledCredentialStorePaths`). Key-material rules tagged `lycaon.credential_store.os` declare the OS credential stores governed by a credential-store grant, and `lycaon.credential_store.os_readable` marks readable store directories (`detectionpack.BundledOSCredentialStores`). Any pack may match on `TargetFile`, or on `WrittenFile` for the paths the action changes; only these two define those catalogs. The catalog lives in pack YAML because a protected-path list is data a person should be able to read and extend.

Their paths are a write floor, not a matcher: a path they name is refused for writing unless an approval names that exact path, and no folder grant covers it ([`hard_deny_writes.go`](../lycaon/internal/confine/hard_deny_writes.go), [`credential_subject.go`](../lycaon/internal/confine/credential_subject.go)).

| Property | Why |
|---|---|
| Load failure stops boot | A pack that failed to parse must not quietly make `~/.ssh` writable. `LoadFloors` in [`floors.go`](../lycaon/internal/app/security/floors.go) returns an error and the sidecar does not start. |
| Severity does not apply | A floor input is not a match, so every supported `credential-stores` rule contributes its paths at any level, `informational` included |
| Tighten only | `credential-stores` unions the shipped paths with overlay rules that extend that pack; it never replaces them, and a matcher that failed to build leaves the shipped set standing. `key-material` reads the bundled pack alone. A project can neither add nor remove a path |

Their ask rules behave like any other pack's. There is no third floor pack.

## Event boundary

Rules match two host-created event types: `tool_exec` (an admitted command or structured tool action) and `egress_observed` (a destination the mediated connection boundary sees before dial). Fields are closed: host facts such as containment and effect reach, and model-authored values such as command line, argv, structured arguments, and declared destination.

**Matches are execution-plane only, never chat text.** Matching a model-authored command is valid because it is what will run; transcript prose is not an event source, because what the model says is not what the host executes. A declared destination stays labeled as declared, and a card must not present it as observed.

The host emits one event per process in a composed command, from the words that process is started with, so a second parser cannot disagree with what runs. Built-in and installed programs take the same path, a stage carries the pipeline it stands in, and a script handed to a shell adds an event for each command in it. Rehearsal decodes a fixture's command into the same stages.

**What an action writes is one host fact, not a list of tools.** `WrittenFile` holds every file the action writes, replaces, removes, or changes the mode of. It comes from the record the approval for a path reads (`ProposedAction.ActionFiles`): the operands a command is bound to before it runs, the changes prepared at the write, or the tool contract's `mutates_path`. A rule that protects a file selects on that field and names no tool, so the next program that writes is covered without a change to the rule. Reading, copying from the file, and changing only its Git index entry leave it empty.

**A rule matches the file, not a spelling of it.** `TargetFile` and `WrittenFile` give each file two names: as the action wrote it, and where it physically is. The home folder is `~/` in both, also when it is itself behind a link, and a folder that a link at the filesystem root leads to, such as `/etc` on macOS, has that link's name as well. Removing or replacing a link changes the link, not the file behind it. A regular expression on these two fields ignores case where the file's own filesystem does. Because one file has two names, a `not` on either field excludes the action when one of the names matches it.

Shell expansions and recalled history the host cannot observe stay unknown; they are never fabricated as argv.

### Effect reach

Before evaluation the host derives whether an effect is `local` (every resolved destination is inside the applied boundary), `remote` (a concrete destination is outside it), or `unproven` (the host cannot establish the destination). Rules may filter proven-local actions to reduce noise.

**`unproven` is not silence.** Unresolved paths, shell expansions, variables, and ambiguous destinations stay unproven and keep asking. Explicit endpoint sources (`explicit_endpoints` in bundled `detection-action-semantics.yaml`) cannot be widened by device overlays. An endpoint in the environment counts only for the program and service that use it. When several settings could apply, each possible destination must be local to classify the effect as local. For example, a package can specify a publishing registry that differs from the command-line option. Reach is resolved per process stage, so a contained `rm` cannot lend its local fact to a neighboring process.

## Severity and posture

Severity decides when a match may escalate (`detectionpack.Escalates`): Light admits only `critical`, Balanced adds `high`, Strict adds `medium`, and `informational` and `low` never ask. Severity follows consequence and its precision, not how alarming a command name sounds: a broad hostname or generic verb cannot justify the band of an exact operation plus target.

Effect tags decide whether a match is gate-shaped at all; level only says how loud the card is. A rule with no effect tag is treated as external and unrecoverable, so an unreviewed pack fails toward asking. An external effect reaches only when the action can dial: inside an egress-denied boundary a match is intent, not effect, and does not ask. See `authorityMisuse` in [`internal/gate/evaluate.go`](../lycaon/internal/gate/evaluate.go).

With approvals off (**Settings → Advanced → Approvals**), no approval card appears, detection asks included; host denies still apply ([Authorization](authorization.md#approvals-off)).

## Scope and composition

Packs come bundled, from installed extensions, or imported into device configuration. Every source is additive, and collisions resolve structurally rather than by load order:

- a duplicate pack id is refused, naming both providers;
- a rule id claimed by two packs keeps the first claim and marks the later one inert;
- a rule id claimed twice inside one pack makes every definition inert, because nothing distinguishes the intended definition from the accident;
- a pack cannot contribute files into another provider's pack.

**A project may turn a pack on, never off.** `.paintedwolf/detection-packs.yaml` may enable a device-admitted pack; it cannot disable one or carry rule content. Enabling can only raise more asks, while disabling would let unread repository content decide which rules a person never sees fire. Only the device turns a pack off, in Settings. See [Project overlay](project-overlay.md#detection-packs--project-enable-only).

Content that is not running stays visible in Settings with its reason: unsupported syntax, a shadowed id, a parse failure, a pack turned off, or a rule disabled after it panicked during evaluation. Otherwise "not running" would be indistinguishable from "ran and found nothing." The same holds for the engine: when packs fail to load, the approval gate treats detection as an unreported fact rather than a clean result.

Catalog reloads publish one complete generation; reloading rules never discards chat grants and quiets.

## Connections

Egress rules see the destination hostname before dial, not decrypted traffic or an API operation, and severity must respect that limited observation. An escalating match holds that exact connection while the ask is pending. Its decision is scoped to the action, host, pack, rule, and severity, so an ordinary host approval cannot silence a later detection match.

## Correlation

Correlation groups related observations for review; it never supplies authority to a different action. Byte-identical pending actions share one card. A changed command, argument, host, project, chat, or execution is a new card that inherits nothing. There is no time-based mute: acknowledgement is an explicit choice for a named rule and bounded duration, and it never clears another gate firing on the same action.

## Rehearsal

Each pack's `fixtures.yaml` states positive and negative cases, and rehearsal runs them through the production tool and egress adapters; negative cases run against every rule in the pack. It is an authoring gate, not a load gate: a failing pack may still load, because the floor already assumes detection can miss. The format and authoring loop are in the [pack README](../lycaon/config/packs/painted-wolf/security/host/detection-packs/README.md).

## Invariants

- Only execution-plane events are matchable, never chat or transcript text; declared and observed values stay distinct.
- A match may add an ask; it never grants, clears another gate, or denies beneath the floor. A miss never proves safety.
- `key-material` and `credential-stores` are the only floor packs: they tighten only, exact-path approval alone opens them, and their load failure stops boot.
- `unproven` effect reach asks; it is never read as local.
- A project may enable a pack, never disable one or author rules.
- Correlation never becomes authorization.
- Inactive content is visible and attributed.
