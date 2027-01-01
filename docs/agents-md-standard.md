# AGENTS.md standard

How Painted Wolf Code consumes the [agents.md](https://agents.md) open standard in a person's project: which files count, how they resolve, how they reach the model, and why agent edits to them are reviewed. What a project author writes and how to switch it on is in the SDK's agents page.

**See also:** [Projects](projects.md) · [Session](session.md) · [Authorization](authorization.md) · [Docs map](README.md)

**Machine source:** `lycaon/internal/governance/` (resolve, inject, degrade) · template [`platform/guidance/agents-md.md`](../lycaon/config/packs/painted-wolf/platform/guidance/agents-md.md) · `agents_md_inject.max_body_bytes` in [`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml) · agent-policy locations in `internal/protectedpath/agent_policy.go`

---

## Model

The host discovers exactly two shapes under an attached root: `AGENTS.md` at any depth, one per directory, and the project overlay `<root>/.paintedwolf/AGENTS.md`, which is appended **last** so it wins on conflict. Other filenames are not aliases; shipped prompts under `lycaon/config/` are product defaults, not project policy. Files are plain Markdown; the host does not parse frontmatter.

Resolution follows the standard's file-tree semantics:

- **Jurisdiction:** a file applies under its own directory.
- **Accumulation:** ancestors apply together with descendants; a child adds or overrides and never erases a parent.
- **Precedence:** on conflict, the file closest to the working path wins.
- **Progressive disclosure:** the session starts with an index naming the discovered files, and a body is read only when work enters its subtree.

Each attached root has its own jurisdiction; nothing accumulates across roots.

**AGENTS.md is guidance; the rules DSL is enforcement.** `AGENTS.md` tells the agent how to behave. `.paintedwolf/rules/*.yaml` are machine-evaluated rules applied at tool invocation, and to each row that an agent writes in the session's records, after bundled posture rules. A session can use both; neither replaces the other.

## Delivery to the model

Injection runs only when the `agents_md` trust surface applies (device and project switches both on). Human edits are never gated by that switch: the file is ordinary source.

- **Policy is chosen from structured facts, never command text.** The host selects a policy chain from attached root identity, the current physical workspace and the resolved paths of operations and source observations. Raw command text and old `path` arguments select nothing. This is the repository's [no heuristics](../AGENTS.md#no-heuristics) rule applied to policy.
- **Order preserves precedence.** Ancestors come first, nested files next and the root overlay last; a shared file appears once. The active root's stable policy sits in the reusable prompt prefix, after the system preamble, as repository text rather than system instructions. Path-specific chains go after history so precedence still holds.
- **Policy is never compacted.** Guidance is rebuilt from source for every completion and is not part of persisted history, so compaction never summarizes or drops it.
- **Whole chains or nothing.** When guidance does not fit the receiving model's context, whole chains are deferred with an explicit notice. A deferred or altered block grants no coverage for mutations.
- **Freshness is checked before effects.** The exact final request fixes which policy revisions a proposed mutation was made under. If an applicable file is new or changed before the effect, the host returns `POLICY_CONTEXT_CHANGED`, the next completion receives the current policy, and the model chooses a fresh operation. Completed effects are never replayed. Unavailable policy is reported separately from disabled trust and absent policy; reading continues, affected mutations wait.

### Provenance and size

Policy text is stamped with its project origin and sanitized before the model sees it. Invisible formatting codepoints are stripped first and the body is capped second, because stripping removes bytes and capping first could cut mid-sequence. The cap is a safety valve against a pathological file, not a budget to tune down: an oversized body with headings degrades to a heading digest with an omission count, and one without falls back to a byte cut. Both carry a truncation marker, because a silently clipped policy would read as complete. The `read` tool stays byte-faithful; sanitizing applies only to injection.

## Governance (write paths)

AGENTS.md is one kind of **agent policy**: a project file a trust surface loads into agent context or host behavior. The others are project skills, prompt overrides and the overlay's settings files. `protectedpath.AgentPolicyLocations` declares where each loader reads, and the loaders, the process floor and the approval gate all consume that one declaration, so they cannot disagree. A coverage test runs the trust scanners over a fully populated project and requires every file they load to be agent policy.

**Human edits are ordinary source edits; agent edits need explicit approval.** A person edits in Files or any editor with no agent approval. An agent may propose a change, and the `agent_policy_change` gate reviews it under the project's posture ([Authorization](authorization.md)). Why each rule holds:

- **The reviewed effect is the released effect.** A proposal is prepared before asking: contents, paths, hashes and sizes are part of the immutable approval plan, and the card's **View diff** opens it in Files. Approval releases only those bytes. A changed base needs a new proposal; rejection or expiry leaves the target unchanged.
- **Confinement backs the gate.** Agent-policy files are unwritable to commands under every project root. A reviewed command gets one exact file grant, or a subtree grant inside a tree a loader reads whole, revalidated at launch. Persistent terminals cannot carry that grant across later input. Same-named files elsewhere are ordinary, because no loader reads them.
- **Recovery is typed.** When a confined command stage fails after naming an agent-policy file, `SANDBOX_TRY_WRITE_ROOT` names the grant to declare, even if the command exits 0.
- **No authorship detection.** Governance uses structured paths and file effects, never phrase matching. It is a review, never a refusal: the host's own state tree is the only place agents can never write.

Enforcement lives in `internal/confine/agent_policy.go` and `filesystem_rules.go` (process floor), `internal/settings/gate_facts.go` and `internal/gate/` (approval) and `internal/tools/file_change_review.go` (prepared effects).

## Related

- [Projects](projects.md): project roots, trust switches and the `.paintedwolf/` overlay
- [Security](security.md#untrusted-content-inbound): inbound untrusted-content containment
- [Agent contract](agent-contract.md): structured tool outcomes
