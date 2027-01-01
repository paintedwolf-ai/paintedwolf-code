# Project overlay

The project overlay is commit-worthy configuration under `.paintedwolf/`. It lets a repository carry guidance, workflows, policy, and other declared artifacts without turning repository content into host authority: content is admitted, never trusted as permission.

Every build channel reads and writes the same `.paintedwolf/`; host configuration, credentials, and session state stay per channel.

**See also:** [Projects](projects.md) · [Extend](extend.md) · [Security](security.md#trust-boundaries) · [Compatibility](compatibility.md) · [AGENTS.md standard](agents-md-standard.md)

**Machine truth:** settings basenames in `settingsoverlay.SettingsOverlayBasenames()` · directory-shaped families and project-only files in [`internal/projectcontrib`](../lycaon/internal/projectcontrib) · repository approvals in [`internal/settings/project_approvals.go`](../lycaon/internal/settings/project_approvals.go) · format marker in [`internal/settingsoverlay/format.go`](../lycaon/internal/settingsoverlay/format.go)

## Why the overlay is project content

Everything under `{root}/.paintedwolf/` is meant to be read, edited, reviewed, and optionally committed. It holds configuration, never hidden engine state such as checkpoints, indexes, or caches.

Two consequences follow. Session rewind may restore overlay files a turn changed, like any other project file. And grants and credentials never live in the overlay, because a repository must not authorize itself: a clone would arrive carrying its own permissions.

### Agents change the overlay only under review

Every overlay file a trust surface loads (settings, postures, rules, workflows, scan configuration, skills, prompt overrides, the overlay `AGENTS.md`) is agent policy. An agent may read it and propose a change; the change reaches the `agent_policy_change` gate with its exact diff through every write door. The sandbox keeps these files unwritable for commands that did not declare them, including files that do not exist yet. A folder on the way to them, such as `.agents`, cannot be filled from elsewhere either: a command cannot put a link or a moved folder there. A link you made yourself keeps working, and what it leads to is protected in the same way. On macOS the sandbox cannot tell a new folder from a moved one, so it refuses a command that makes `.agents` or `.paintedwolf`. The host then creates whichever of the two is missing in that project, empty, and tells the agent how to go on. It does so only while the project folder is still the one the command started with. Files no trust surface loads, such as blueprints, are ordinary.

Review of the exact bytes is what makes "repository policy may tighten but never grant" hold: an agent editing `approvals.yaml` unreviewed could relax the project's rules, and one editing `extensions.lock.yaml` could change what code loads next turn. The merge algebra below is only the reading half. Explicitly approved [host execution](security.md#host-processes-and-exceptional-execution) removes the command sandbox, this restriction included.

## Merge order and algebras

For a primary root and the active session root, effective content resolves in this order:

```text
1. Bundled and admitted device content
2. Primary-root .paintedwolf/ project-wide content
3. Active-root .paintedwolf/ root-specific content
4. Active-root AGENTS.md ancestor chain
```

A no-folder project uses bundled and device content only. A [draft project](projects.md#draft-project) has one host-created root and resolves like any other.

Later layers do not all mean "replace earlier". The set of artifact families grows, so this page does not list them; each family declares one of a small set of algebras, and one resolver applies it for every consumer, so prompt assembly, tool policy, Den, and validation cannot disagree about precedence.

| Algebra | Used when | Why |
|---------|-----------|-----|
| **Additive tightening** | Policy: approval rules, OAR rules, detection-pack enablement | Deny wins and a project can only narrow, because a repository that could grant would let a clone arrive with its own permissions |
| **Keyed overlay** | A value per stable key: model policy, session postures, scan hints | Layers replace per key; an unaddressed key keeps its earlier value, so a partial project file is not a wholesale redefinition |
| **Union across roots** | A project-local fact with no natural winner: scan ignores | Every root's entries apply; there is no device layer, because a device-wide ignore would hide findings in unrelated projects |
| **Enable-only selection** | Choosing from what the device installed: extensions, MCP providers, detection packs | The project may select within what the device admitted; it can neither install, define, nor reach further |
| **Explicit collision resolution** | Two enabled packs contribute the same unit id | The unit loads nothing until a person names a winner; load order is not an answer a person could have meant |
| **Ordinary files** | Content a person reads: blueprints, `AGENTS.md` | No merge; `AGENTS.md` follows filesystem ancestor semantics |

A turn captures one immutable contribution frame at admission, so a mid-turn edit affects the next turn, never half of the current one.

`standing-patterns.yaml` is the one family that produces observations rather than policy: anti-patterns a project does not want reintroduced, counted on the board. A match raises no ask and blocks no tool.

## Project trust

Project trust shows what a project supplies to the agent and provides off switches. It is not an effect permission system. Instructions, skills, settings, MCP configuration, scan configuration, prompt overrides, and extension settings apply automatically when both switches are on:

```text
applies(surface, project)
  = device_enabled(surface) AND project_enabled(surface, project)
```

Opening a project asks for no permission: the switches admit content, not authority. The effect boundary stays independent of them:

- project approval rules and posture may tighten device policy but cannot grant, save, or widen authority;
- project MCP may select only device-configured loopback providers and cannot add remote endpoints or credentials;
- project workflows and rules use the host's closed vocabularies;
- confinement, egress, protected paths, and approvals govern every action.

An unknown surface id is refused rather than given a fallback meaning. Read baselines drive only the change marker; reading never pauses or authorizes anything. Extension suggestions are inert until a person selects one; acceptance binds to the exact proposal and catalog revisions and installs at device scope.

## Policy files

A path pattern covers the same files in every rule: review rules, workflow review policies, and approval rules share one path-matching contract.

### `review.yaml` — edit review

Project rules add to the bundled and device rules. The host reads the current rules before deciding whether a person must review an edit. If the project file cannot be read, the host requires review and refuses to overwrite the file in Settings.

A review exception applies only to the file the person named. For a folder operation, any covered file without its own exception still requires review. If part of the folder cannot be inspected, the host asks for review. If the list of exceptions cannot be read, none apply. Workflow review takes precedence over exceptions. A change waits when the host cannot determine the workflow requirement.

### `rules/*.yaml` — refusals

A rule names the calls it refuses in `when`. One that matches because a call changes files (`tool_is_write`) holds for every way of changing them: commands, Python, started programs, restored versions, and files taken over from a worker. Started programs are held by the sandbox ([limit](security.md#trust-boundaries)). Files stay readable, and what Git records in `.git` stays open. Nobody is asked about a refused change, and no approval opens it. When a condition cannot be read, the call is refused. `phase_required` has no effect.

### `approvals.yaml` — additive tightening

A repository `approvals.yaml` may add ask and deny rules, raise the posture, turn approvals back on when the device has them off, and suppress generated rationale. It cannot grant, allow, lower the posture, or turn approvals off. Saved approvals are path grants held in the device's own configuration; a repository `grants` section is refused.

The host reads the file at every decision. A part that tries to grant or loosen (`grants`, an `allow` rule, `never_ask: true`) is refused as `project_fields_forbidden`, and a malformed rule or posture as `invalid_entry`; the rules beside it still apply. Because the file can only tighten, what the host cannot apply fails closed: an unknown posture applies Strict, and an unreadable file (`project_unreadable`) applies Strict with approvals on and none of its rules. The host will not save project approvals over refused parts, so a write never erases what a person wrote.

A rule's `path` names files by their place in a folder of the project, and covers everything below each match:

| Pattern | Covers |
|---|---|
| `secrets`, `*.pem` | that name at any depth, in the project and outside it |
| `secrets/**`, `./*` | places counted from each folder of the project |
| `@app/secrets` | a place in the folder labelled `app`; `@scratch` and `@output` are the chat's own folders |
| `/srv/keys`, `~/keys` | a place on this computer |

A name counts from the project folder: when that folder, or one above it, has the name, the project's files are not covered by it. Inside another attached folder, an attached folder's own name counts too. An unknown label reads as an ordinary folder name, so `@types/**` is a folder called `@types`. Device rules and the primary folder's rules hold in every folder of the project. Another folder's path rules hold for its own files; one that starts with `/` or `~` holds for every call of a project with that folder attached.

The host compares the pattern with the file an operation reaches, however the call spells it: links are followed, a worker's copy has the place of its original, and moving, removing or copying a folder counts for the files inside. A folder is covered when every file in it would be, so `secrets/**` also holds for listing or searching `secrets`. A search or listing that starts further up leaves covered files out, and its result names them and the rule. A call that names one of them asks, or is refused where the rule denies. A command that changes several files asks once, before the first change; when one of them is denied or declined, none changes.

A saved approval answers such a rule only for the files or folders it was given for, and only the rule of the folder that its card named; allowing a tool or a command does not. A Git object named by hash counts as the files holding it in the index or `HEAD`. For other versions, the host checks history and current files. Every path rule covers contents with no known location. Type and size stay readable. The rules hold alike for file tools, for the commands that carry out their own reads and writes, for the bundled Python, and, through the sandbox, for the programs a command starts.

### `limits.yaml` — spend tightening only

A project `limits.yaml` holds only a spend guardrail (`session_spend_ceiling_usd`, `spend_ceiling_enabled`, `spend_warning_ratio`, `spend_soft_stop`) and can only tighten the device's: arm or lower a ceiling, set the warning share, or turn the soft landing off. Other limits are device settings. An earlier release's file that sets them still loads with its guardrail; those keys are ignored and reported as `project_fields_forbidden`, and the host will not save over them.

### Detection packs — project enable-only

A project may enable a detection pack already installed on the device (`.paintedwolf/detection-packs.yaml`, rows of `id` and `enabled`). It cannot disable one, define rules, or install a pack.

Enabling only adds asks. A clone arrives with its overlay and the trust surface on, so a row turning a pack off would let unread repository content silence rules; it is refused and shown as ignored. Rule bodies stay device-scoped: a repository may call a pack relevant but cannot author the matcher that judges its own commands. See [Detection packs](detection-packs.md).

## Scan overlays

Scan configuration separates device integration from repository meaning. These files apply only while the scan-configuration trust surface is on, because they change what scans see and report.

- `scan-hints.yaml` maps scanner rule ids or namespaces to agent-public guidance codes, layered stock, device, then project. Matching is declared identifiers (exact id, longest namespace prefix, scan kind, default), never prose.
- `source-scope.yaml` declares what the host's own observation of the tree admits; semantics in [Scan findings § Source scope](scan-findings.md#source-scope).

```yaml
version: 1
exclude: ["fixtures/huge/"]      # gitignore grammar, relative to the root
include: ["generated/"]          # admitted past an ignore file
budgets:
  capture: { walk_entries: 5000000 }
```

### `ignores.yaml`

One project file holds two independent sections: `findings` for scanner decisions ([Scan findings](scan-findings.md)) and `secrets` for exact public values that are not credentials ([Secrets § Ignored public values](secrets.md#ignored-public-values)). Writes preserve the other section and comments and refuse concurrent edits. There is no per-entry acceptance step: the file is the exception record, and removing an entry stops it applying.

```yaml
version: 1
findings:
  - id: 6f1c…                    # host-assigned, stable
    path: test/**                # root-relative glob
    kind: sast
    scanner: opengrep-sast       # empty spans every engine
    rule: opengrep:go.lang.xss   # glob over the engine's rule id
    advisory: CVE-2026-21102     # every alias of one vulnerability
    fingerprint: abc123          # exactly one finding
    reason: fixture material     # required
    justification: vulnerable_code_not_in_execute_path  # OpenVEX; advisory entries only
    expires: 2026-12-09          # calendar day, exclusive
secrets:
  - id: public-example-token     # optional label
    value: "an-exact-public-fixture-value"
    reason: Published example, never used as a credential
    expires: 2027-01-01
```

A `findings` entry naming no predicate is refused rather than ignoring everything. An invalid entry disables only itself and is reported; it never disables its peers, the other section, or the scan. The file requires `version: 1` and `overlay_format: 3` in the same root's `overlay.yaml`.

## `AGENTS.md` coordination

`AGENTS.md` follows filesystem ancestor semantics from root to the active file's directory. The host never reads its prose as permission, workflow state, or a gate. Details: [AGENTS.md standard](agents-md-standard.md).

## Compatibility

Overlay files are `user-repo` surfaces ([Compatibility](compatibility.md)). The primary root's `.paintedwolf/overlay.yaml` carries `overlay_format`; a missing file reads as format 1. The host checks it before reading any project-controlled artifact and refuses a newer format rather than partially applying policy it does not understand. Unknown shapes are refused without modification; there is no automatic conversion.

## Invariants

- `.paintedwolf/` holds project content, never engine state, grants, or credentials.
- Content is admitted, not trusted: repository policy may tighten but never grant or lower the floor.
- Agents change agent-policy files only through review of the exact diff.
- Every trust surface needs both device and project enablement; last-read stamps never grant authority.
- Each artifact family declares its merge algebra, and one resolver supplies the effective view to every consumer.
- Incomplete warming is explicit, never an authoritative empty result.
