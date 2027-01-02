# Authorization

Authorization decides why an effect was allowed, denied or put to a person, turns an answer into bounded authority, and keeps tamper-evident evidence for the life of the session.

**See also:** [Security](security.md) · [Secrets](secrets.md) · [Tools](tools.md#capability-request) · [Project overlay](project-overlay.md#project-trust) · [Detection packs](detection-packs.md) · [SQL persistence](sql-persistence.md)

**Machine truth:** gate and consequence vocabularies in `docs/openapi/vocab/` · plan wire shape in `lycaon/pkg/api` · gates and posture in [`internal/gate`](../lycaon/internal/gate) · plans, options and approval copy in [`internal/hitl`](../lycaon/internal/hitl) · path coverage in `internal/pathgrant` · the ledger in [`internal/authzledger`](../lycaon/internal/authzledger)

---

## Why authorization is separate from confinement

Confinement answers what a process can physically reach. Authorization answers why a particular effect was allowed, denied or shown to a person. Neither replaces the other: a grant cannot make an unenforceable boundary safe, confinement cannot prove that a person intended a sensitive action, and an audit record does not enforce what it records. 

## Approval pipeline

```mermaid
flowchart TD
    effect["Effect reaches pre-spawn, pre-dial, or pre-send boundary"] --> enforce["Apply the control plane, confinement support, and deny rules"]
    enforce -->|"denied"| reject["Structured denial"]
    enforce -->|"eligible"| facts["Assemble typed action and boundary facts"]
    facts --> authority{"Live covering grant?"}
    authority -->|"yes"| run["Release exact held effect"]
    authority -->|"no"| posture{"Policy requires ask?"}
    posture -->|"no"| run
    posture -->|"yes"| plan["Compile one immutable approval plan"]
    plan --> checkpoint["Persist checkpoint and park effect"]
    checkpoint --> decision{"Human decision"}
    decision -->|"approve option"| install["Install option authority + seal decision"]
    install --> run
    decision -->|"reject, stop, or expiry"| reject
```

**One card per tool call.** Pre-run gates combine into one plan and ask once; a command program's declarations are reviewed once per call, not per step. Every card a call opens is answered before the agent sees that call's result; a background job whose call already returned settles without waiting.

Before opening a card, the host records every reason, matched rule, and file (physical path, action, and current content). Later checks compare against that record, never against live state. The answer holds for the call, including prepared-change review. For mutating actions, a file repointed, rewritten, or replaced while the card is open asks again. Read-only actions allow a place, so a growing log or content written by the approved command itself does not ask again; content written by another program in the same call does.

Before a program runs, only literal path operands are known. What only the running call can decide, such as an unseen host or a path built from a variable or a glob, asks when it is reached. That answer also covers later stages the same rule asks about in this command, except stops and file changes, which are reviewed one by one. Multi-file removals or metadata changes ask for all operands together.

**One card per commit of host records.** A row that starts or stops a worker is judged by the rules for that act. A saved rule that names `task` or `worker_cancel` still speaks of it, so writing SQL neither widens nor avoids it. A commit whose rows need an answer shows them all on one card and changes nothing until it is given. What changes while the card is open is decided again before the commit is applied. An answer still counts, so the person is asked again only about what became a question since. The call keeps the mode it started in.

**Coalescing and suppression.** An open card joins only actions with the same opaque grant key and held subject, and its answer covers exactly the actions it held when the person answered. A rejection stops the held action and suppresses another ask for the same operation under the same user intent. New visible user input, including direction attached to a rejection, ends that suppression. Direction never installs authority.

**One route for a file change.** Every prepared change to a file passes `ToolContext.ReviewFileChanges` just before it lands, whichever tool made it and whether the file is on disk or open in the editor. The route decides both the review and the progress check. All changes of a Python program are asked about before the first is made, so a refusal of one saves none of them, in files or in chat databases.

## Approval policy and leases

A **policy rule**, from device settings, an admitted extension or a tighten-only project overlay, is an exact structured predicate with an `ask` or `deny` effect. A **grant** is revocable authority the host installs from the option a person chose.

Deny wins before ask, across layers and whatever the breadth or order of the patterns. A path rule covers the place it names and everything below it, for reading and writing, however the path is spelled and whether a built-in command, a page, Python or an installed program reaches it. A standing approval of a file or folder answers only the ask rules that its card named, so a rule added later asks again. A built-in command that takes several files settles the rules for all of them before it changes the first; what `find` runs with `-exec` is settled one at a time. Settings refuse a pattern that names no place, such as `/`; one that an older file holds stops programs in the sandbox, and outside it the approval card names it among the rules that do not hold. Project and extension policy may ask or deny; they never grant and never remove the host floor ([approvals overlay](project-overlay.md#approvalsyaml--additive-tightening)).

A grant is not a fuzzy memory of consent. Reuse matches typed action identity, canonical paths and destinations, project and chat identity, expiry and the confinement witness in force when it was granted. Changed material facts ask again. Package operations are granted per package coordinate.

### Approval plans

Every checkpoint carries one immutable plan: what the person sees, the options, the authority each installs, and the decision evidence. Its id is a content digest; a mismatched plan fails closed.

The host mints one option per duration. Den receives presentation and opaque option ids, so it cannot widen what an option installs. On a file card the person also picks a path rung, which the host checks against the subject before installing ([Path grants](#path-grants)).

Cards recommend **this chat**: a chat is the unit a person can see, stop and delete, so its end is predictable. Project and device are never the default. A secret bound for a model provider recommends protecting it ([Secrets](secrets.md#who-receives-the-send-and-which-option-is-faced)), and a detection-only card recommends acknowledging the named rule.

A pending plan changes only by escalating to the [high-risk band](#high-risk-approval-band) when a riskier identical action joins.

### Approval modes

Posture chooses which eligible gates ask. **Light** keeps fewer judgement asks, **Balanced** (the default) leaves bounded work silent and asks about exceptional effects, and **Strict** asks about more declared risks. Each gate's quietest posture is its row in `gateFloor` ([`gate/posture.go`](../lycaon/internal/gate/posture.go)), so every posture runs the gates of the quieter ones by construction. Missing facts ask at every posture. Posture never changes the control-plane floor, deny rules, confinement or observed and unobserved reporting. What Light leaves quiet, and why: [What stays quiet](security.md#what-stays-quiet-and-why).

### Approvals off

Turning approvals off (Settings → Advanced → Approvals, `never_ask`) suppresses eligible asks and grants requested capabilities without a card. Commands still start sandboxed and deny rules still apply. A program that would leave the sandbox still asks while a path rule denies something, because that rule could not hold there.

### Gates

A gate is a pure predicate over typed facts. Counts never decide whether an ask occurs. The roster is `docs/openapi/vocab/ApprovalGate.yaml`.

## Grants

Authority beyond the project is a grant: a subject (a path, port, socket, direct network, host or capability), what it allows, a scope and an expiry. One store holds every grant, one matcher decides coverage, and one card asks once per tool call. A one-use permit is a grant with scope `once`, consumed by the action it was approved for.

An option installs one of four authority kinds: `current_action` continues exactly the held action; `grant` installs a capability grant whose subject says what it is; `ask_quiet` suppresses a matching ask for a bounded scope; `trust_destination` records a standing trust decision about a destination, such as a provider trusted with credentials.

A capability a tool declares that the platform cannot enforce fails at launch: approval cannot authorize a boundary the host cannot apply.

### Path grants

A file card's subject is the canonical path from structured requests (never prose): the file for redirects or file tools, the folder for `mkdir` or declared folders. When the agent used another spelling, the card shows "Requested as". Reading a sensitive file by name asks inside the project too; templates such as `.env.example` and public keys are not sensitive.

Allowing a folder for reading opens its contents but never the sensitive entries in it: a file is judged alike whether it is named or walked. A command that reads contents across a folder skips entries that would ask or be refused, reports what it omitted and how to ask, and returns its usual unreadable-file status when a copy or archive is incomplete. A command that only lists names shows them without asking, and shows protected folders without entering them; path rules still hold. The command catalog declares which of the two each form is. Only removals and moves take a place whole.

The person widens from the card. Every ancestor of the requested path, up to `/`, is a rung; the requested path is preselected and the primary button names the chosen scope. Nothing is derived: no containing folder, no repository work tree, no automatic widening. After a sandbox refusal the card names the refused paths themselves. The finished command does not resume: its result says which paths were approved or declined, so the agent can run the remaining work again. Shared temporary folders are outside paths like any other. The accepted cost is that a write to a sibling file asks again unless the person widened. Reaching outside the attached folders always has a route to a card at every posture; only the floors are refused without one.

- **No folder is refused as too broad.** The control-plane, key-material and credential-store floors stay closed inside every wider grant, including one on `/`.
- **Key and credential paths are exact-only.** Only a grant on that exact path opens one; its card shows one rung and says why.
- **A write grant also allows reading** the same paths.
- **Approving creates what is missing**, bound to its reviewed parent and removed on rollback if unchanged.
- **One verdict.** Commands and file tools share the grant, and macOS and Linux give the same verdict for it.

A path grant never becomes an attached root. Attaching a file or folder from outside the project installs a chat path grant in the same store.

### Other capability grants

Local ports are one subject with a direction: listen, connect or both. Sockets, direct network and hosts use the same record. A socket grant names its socket; a call without one and a binding that does not resolve to the reviewed recipient are refused with distinct codes.

Direct network, host execution, process control and OS credential store access are granted per capability, not per command. The choice that grants one names everything it covers. Secret releases use the same plan and option model ([Secrets](secrets.md)). A detection rule may add an ask over the exact action, and no general grant silences it; acknowledging the named rule quiets it for the chat while other gates still need their own answer ([Detection packs](detection-packs.md)).

## Scope discipline

- **Chat** authority covers the root chat and its workers, survives Stop and restart, ends when the chat is deleted, and never reaches another chat.
- **Project** authority binds stable project identity and expires.
- **Device** authority exists only for subjects defined that way and expires.
- **Once** authority binds a digest of the exact action and changes with any material argument. Reading outside the project is the exception inside a program: a yes holds for its later commands, for the places the card named, and ends with the call. A yes to one sensitive file opens exactly that file, for commands that only read. A rule, another sensitive file, a send and every write ask on their own.

**Saved approvals** (Project configuration → Approvals) is the one list of live reusable authority, one row per grant: the subject, what it allows ("Write · everything in src/"), its scope and **Revoke**. Once grants are not listed. Revoking a row removes everything that grant allowed, including access to attached outside files, before reporting success, and revokes a shared project or device grant for every consumer. It does not stop running processes.

The composer's lock appears when the chat holds **elevated access**: direct-network, host-execution, process-control, OS credential-store or outside-sandbox local-service grants. It opens Saved approvals, which lists those first with a confirmed revoke-all that reselects the records when it runs. The lock never certifies confinement.

## Decision write path

Resolving an approval is one recoverable transition: validate the plan and option under lock, persist a prepared operation, install each grant with that operation's provenance, commit the evidence and decision, then wake the held executor. On failure, and in startup recovery, only authority from that operation is revoked, so a person's own Settings decision survives.

Before publishing a card the host prepares every enabled choice within a fixed budget. A file card's size does not grow with path depth, since the path is left to the rung. A capacity failure keeps the decision pending and installs nothing.

## Who acted

Every record of a person's act names that person, read from the authenticated caller; a decision without one is refused. Agent work carries no caller, so an agent's effect is never recorded as the sender's. Every grant names exactly one approver, a person or a named policy rule, so a later silent reuse is attributable. Every state-changing API operation declares whether it records a person action.

## Authorization ledger

Each session keeps two append-only chains: **contexts**, the effective posture, grants, tool surface and lineage sealed before a turn runs, and **events**, the prompted decisions, denials and capability lifecycle under that context. The person who answered is part of the hashed payload.

- **Tamper-evident, not tamper-proof.** It detects corruption, edited or reordered rows and partial history, but not deletion of the whole database without an external witness, nor a same-user attacker who rebuilds the unkeyed chain.
- **Fail closed.** If the host cannot seal the context, create the approval or record a human outcome, the action fails. System denials stay effective even if their event append fails.
- **Redacted by default.** Raw arguments and environment need explicit audit opt-in.
- **Lives with its session.** Deleting the session removes both chains and revokes grants that depended on them.

The read-only `lycaon-debug authz` verifies and exports the chains.

## High-risk approval band

A plan carries a standard or high-risk band derived from a machine-defined consequence set (`ConsequenceBand.yaml`, `ConsequenceCode.yaml`). It changes emphasis only.

## Invariants

- One immutable plan per tool call drives display, installation and evidence; Den never computes grants.
- A card installs exactly the subject it shows at the chosen rung; nothing is derived.
- Deny wins before ask; project and extension policy never grant.
- Human outcomes fail closed if unrecorded.
