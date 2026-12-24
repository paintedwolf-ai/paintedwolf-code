# Security

This page owns the threat model, how the security layers compose, and confinement. Approvals and grants are in [Authorization](authorization.md); credentials and redaction in [Secrets and redaction](secrets.md).

**See also:** [Architecture](architecture.md#security-boundaries) · [Project overlay](project-overlay.md#project-trust) · [Detection packs](detection-packs.md) · [MCP](mcp.md) · [Privacy](privacy.md)

**Machine truth:** [`internal/confine`](../lycaon/internal/confine), [`internal/egress`](../lycaon/internal/egress), [`internal/hostproxy`](../lycaon/internal/hostproxy), [`internal/isolation`](../lycaon/internal/isolation), [`internal/gate`](../lycaon/internal/gate), [`internal/protectedpath`](../lycaon/internal/protectedpath), [`cmd/pw-launch`](../lycaon/cmd/pw-launch), security catalogs under `lycaon/config/`; vulnerability reporting in [`SECURITY.md`](../SECURITY.md)

---

## Security usability

Security is strongest when ordinary bounded work is quiet and exceptional effects are legible. Repeated low-value prompts teach people to dismiss the important one, so contained project work proceeds without a card at the balanced posture, while sensitive locations, new destinations, boundary widening and policy matches stay explicit.

| Principle | Consequence |
|-----------|-------------|
| Ask at the effect | Reading untrusted content is not an approval. A card appears when an action crosses an authority or disclosure boundary. |
| Confinement is the default floor | Posture changes when the host asks, not whether the sandbox applies. |
| Cards are host-authored | The model cannot choose the subject, consequence, reuse or recommended option. |
| Reuse is narrow and revocable | A prior answer applies only while its typed subject, scope and expiry still match. |
| Denials are actionable | A refusal names a structured reason and a reachable next step. |
| Claims match observation | "Observed", "declared" and "unobserved" stay distinct. |

Confinement answers whether an effect stayed inside permitted capability, not whether the change was correct; review, verification and rewind protect the latter.

### What stays quiet, and why

Each quiet is a decision with an accepted cost; changing one means revisiting its reason.

- **Recoverable work is quiet.** Source history keeps agent changes in attached folders, so mistakes are undone rather than prevented.
- **Observed work is quiet.** A recorded destination can be audited afterwards, so a new host does not ask alone. After reading untrusted content, the chat's next send to a host asks once.
- **Unobserved authority asks, once per chat.** Direct network, unowned services, OS credential store reads, process control and host execution ask at every posture.
- **Local development is contained.** The chat's own servers stay quiet; other services ask to guard against local SSRF.
- **Default roots follow OS conventions.** Ecosystem lists lag behind; tool homes stay out so caches cannot hold programs that later run.
- **Light keeps the gates that must not be dropped:** outbound secrets, changed tools, newly fetched packages, critical detections, unobserved channels, reads and writes outside the attached folders, rules the person wrote, and explicit requests for approval.
- **With approvals off, no approval card appears**, not even from an ask rule the person wrote. Every capability is granted; the sandbox, deny rules and refusals hold. What must never happen belongs in a deny rule.
- **Reviews are not approvals.** A review of content that the person, the project or a workflow set up is a step of the work, not a question about authority. It comes at every posture, and with approvals off too.
- **Detections protect the quiet.** No capability approval silences a detection or a person's ask rule.
- **Without the sandbox, launch fails.** A host that cannot apply the sandbox refuses rather than falling back to asking.

### What the host cannot see beforehand

Two effects start without a question because the host learns of them only while they happen:

- **Files a started program reads or writes.** The host knows the program, not the files it will open. The sandbox bounds them, and the control plane and the key and credential stores stay closed. Afterwards the person sees which project files changed and can restore them; reads inside the attached folders are not reported.
- **Packages a script fetches.** A script that restores dependencies looks like one that fetches a new package. Asking about each would interrupt mostly ordinary restores, so the download stays quiet and contained. Its destinations are recorded; the package itself is not named.

## Name vs place

A **resolved fact** is what the operating system returns: the address a name resolved to, the file a path refers to. It is the floor, because it describes where an effect lands. A **spelling** is the string, tested only where no resolved fact exists yet. `db.localhost` proves nothing, and a public name resolving to `127.0.0.1` is not an exception.

Each spelling question has one authority: paths in [`internal/fspath`](../lycaon/internal/fspath), basenames in [`internal/fsname`](../lycaon/internal/fsname), loopback hosts in [`internal/egress`](../lycaon/internal/egress). Contract scans fail a second implementation.

## Isolation is an approval tripwire

A confinement stop discovers authority the action needs; it is not a verdict that the effect must never happen. [`internal/isolation`](../lycaon/internal/isolation) has three dispositions: `retry` names a supported next request, `human_decision` means the person declined that exact authority, and `control_plane` reports an operation no exact review can represent. The approval engine therefore has two verdicts, silent or ask; a system-deny verdict would break the model.

---

## Local threat model

The host serves its owner over loopback. Loopback is not caller identity: a process running as the same user can reach the port.

| Untrusted input | Relevant risk |
|-------|---------------|
| Project files and configuration | Instruction injection, path escape, executable configuration, secrets |
| Model output and tool arguments | Unintended mutation, command injection, disclosure, runaway work |
| Fetched pages and search results | Instruction injection, hostile markup, misleading provenance |
| MCP definitions and results | Capability widening, schema manipulation, external effects |
| Same-user local process | API access, provider spend, state mutation, stored-value release (requires [native presence](secrets.md#unlocking-a-chat-and-revealing-a-value)) |
| Backup archives | Symlink escape on restore (untrusted whoever created it; restore accepts only relative links without `..` resolving inside the restore root) |
| Den web view | Arbitrary local file read or open after rendered-content compromise (sends a project ID; Rust resolves and caches roots from the engine) |

The host trusts the installed binary and its catalogs, the operating system's enforcement primitives, protected credential storage, and human decisions over host-authored plans.

The API bearer token reaches the engine on its private stdin, not its environment. It carries device-owner authority, not proof of a fresh human gesture.

The Linux vault custodian keeps its identity under a separate system identity. It does not protect against offline disk copies, root or kernel compromise, or a system backup holding both the identity and the vault. Locking a chat does not erase credentials already in process memory.

## Protected Linux launch

Both platforms apply one code-authority rule: the app executes its own immutable generation and code installed by the platform's code authority, never user-writable files. On macOS that authority is Apple's signatures and library validation; on Linux, root-installed package content selected by the administrator's launch policy.

The Linux package starts the desktop through a setuid bootstrap, `pw-launch`, that places the app in a user namespace owned by root. A same-user process outside holds no capability over it, so the kernel refuses its `ptrace` and memory reads. The vault custodian releases an identity only to an engine and desktop inside that boundary. The bootstrap scrubs the environment, drops every privilege before admitting the desktop, and refuses rather than launching unprotected. Inside, execution is limited to the selected generation and administrator-selected library roots.

A same-user process can still kill the app (availability, not access) or run the display server or session bus it connects to. The NixOS module installs the same launcher. Process roles and mount handling are in [`cmd/pw-launch`](../lycaon/cmd/pw-launch).

## Security model

```mermaid
flowchart TD
    action["Structured action"] --> scope["Project/root and granted-path scope"]
    scope --> confine["Filesystem, process, signal, and egress confinement"]
    confine --> policy["Deny rules and the control plane"]
    policy --> facts["Typed action, destination, path, secret, and detection facts"]
    facts --> decision{"Existing authority?"}
    decision -->|"yes"| run["Execute under compiled boundary"]
    decision -->|"no"| approval["Host-authored approval plan"]
    approval -->|"approved"| run
    approval -->|"denied or expired"| reject["Structured refusal"]
    run --> evidence["Receipt, evidence, and authorization event"]
```

The layers compose. A policy allow cannot widen kernel confinement; a detection miss cannot prove safety; an approval cannot make an unsupported boundary enforceable.

## Trust boundaries

Project trust admits content, not authority: repository policy may tighten the host but never grants or lowers the floor ([Project overlay](project-overlay.md#project-trust)). Inbound external content stays data. The outbound secret screen inspects host-built plaintext before it leaves. MCP definition consent admits an exact sanitized definition.

---

## Confinement

Every agent-spawned subprocess crosses one typed launch boundary carrying executable, arguments, environment, filesystem scope, signal rules, egress mode and approved capabilities. The engine applies it: a Seatbelt profile on macOS; on Linux, user, mount, PID, network and IPC namespaces with Landlock and seccomp. Descendants inherit it. If it cannot be applied or attested, the launch fails closed, uniformly across commands, terminals, background jobs, scanners, local MCP servers and the managed browser, because the posture would otherwise report a sandbox that is not there. A reviewed `host_execution` action runs unconfined and its receipt says so.

Agent commands start from a reduced environment; the engine's inherited environment never reaches them. Third-party processes the host starts receive only the credentials the person named for them. Environment switches that move the boundary itself are readable by anything that can set the engine's environment; each widening one raises a visible notice.

### Filesystem

Writes reach attached folders, path grants, operating-system cache conventions, bounded package stores and session scratch. Reads are broad enough for toolchains, with the app's configuration tree and protected locations held separately. Tool homes and their `bin` directories are not write roots, because programs installed there run outside the sandbox. On Linux, XDG data and state directories are not write roots, which keeps user services and desktop entries outside the boundary.

One ordered rule list, `confine.FilesystemRules`, renders the macOS profile, compiles the Linux plan and answers host verdicts, so the three cannot disagree; a kernel parity test holds them together. A worker's mounted view is its only path to its work; the backing store and other workers' branches are floors with no approval route.

### Host processes and exceptional execution

Native process tools inspect and signal the session's own descendants without a sandbox, rechecked before delivery so PID reuse cannot redirect a signal. For anything else, `command` and `verify` accept `process_control`, `credential_store` (read-only OS credential store, never the app vault) or `host_execution` (no sandbox). Each asks once per chat at every posture. Revocation applies from the next decision; a running process keeps what the kernel already admitted.

### Egress

A confined process gets no network, mediated network through the host broker, direct network (explicit, unobserved), or exact local capabilities.

One broker serves the host at a stable address, so proxy variables do not change between runs. Identity is the calling process, resolved through an inherited descriptor that fork, exec and setsid preserve; where descent cannot be observed, mediated egress is not offered. A process a command left running is recorded against its project's running action, or refused when none runs. On Linux a command's processes end with the command.

Plain HTTP is mediated per request; CONNECT and SOCKS tunnels are decided by host, port and transport together, and every redirect hop crosses the gate. Hosts known before a run share the call's one card; a host discovered while running asks on its own. Proxy settings that are invalid or unsupported fail rather than authorize a direct retry, and pinned routes keep proxy-side DNS from changing the destination. The engine's own TLS trusts the system store; on Linux it ignores `SSL_CERT_FILE` and `SSL_CERT_DIR`, which a same-user process could set.

### Denials are legible

Refusals are attributed from structured observations, never command prose: launch errors, broker markers and kernel reports. macOS tags each deny rule and reads tagged reports from the unified log. On Linux the seccomp supervisor reports refused socket calls and protected-name changes; other filesystem refusals have no readable stream, so Linux actions report `sandbox_refusal_witness: incomplete`. Each refusal names the capability that would admit it. An empty list is never evidence that nothing was refused.

### Platform coverage

Linux and macOS enforce the same policy. A capability a platform cannot represent fails that launch rather than running unconfined.

- **Linux** isolates more: private PID, IPC and network namespaces and a rebuilt `/dev`. Its seccomp supervisor performs every `connect`, `bind` and `listen` from its own copy of the address, so nothing changed after the decision reaches the kernel. The floor is Landlock ABI 3 and unprivileged user namespaces; a missing fact is a typed refusal. Where AppArmor restricts user namespaces, the package's own profile grants them to its executables only.
- **macOS** allows Mach service lookup broadly minus a short list, a posture limit rather than a boundary. It allows System V shared memory and semaphores so tools such as PostgreSQL run confined; with one machine-wide namespace, a confined command can reach same-user objects its mode admits. Linux runs each launch in a private IPC namespace and has no such reach.

### Newly downloaded package code

Actions that run newly fetched code are recognized from a [manager catalog](../lycaon/config/packs/painted-wolf/security/host/package-execution-managers.yaml). The card shows the resolved coordinate; a `package_coordinate` grant binds manager, name and version, so a changed version asks again. Each action runs in a fresh reduced boundary with egress limited to registries. This is a safer boundary, not provenance verification.

---

## External access boundary

Destination, filesystem and tool authority are separate. One grant store holds every subject (paths, local ports, sockets, direct network and hosts), and a card is raised once per tool call ([Authorization](authorization.md)).

### Public package registries

[`package-registries.yaml`](../lycaon/config/packs/painted-wolf/security/host/package-registries.yaml) lists hosts anyone may read and only publishers may write; general-purpose sites never belong. A tunnel to one is quiet at Balanced and Light until credential-class content enters the chat, because its payload is not screened.

<a id="loopback-connect-grant"></a>

### Local ports

Local ports are one `local_port` subject with a direction: listen, connect, or both, for named ports or any port. Connecting needs the grant whether the sandbox or the broker enforces it. At Balanced a connection is silent only when the chat owns the listener, proven by launch lineage or a container of this workspace, never by timing; anything else asks. A wildcard listener is reachable beyond this machine, so ownership never silences it.

### Local sockets and daemon authority

An exact socket may front a daemon with more power than its path suggests: approving a container engine's socket approves what the engine can do, and the host never claims visibility into it. A socket grant binds the retained kernel object, not the name, so replacement cannot redirect a connection. On Linux the Nix daemon is refused as a delegated service; reaching it takes host execution.

---

## Credentials the agent drives

A file card names exactly the path requested, and the person may widen it to any ancestor folder. No folder is refused as too broad: inside every grant, including `/`, the control-plane, protected and agent-policy floors stay closed, and key-material and credential-store paths are granted only by exact path. Those paths come from two detection packs the boundary reads ([floor inputs](detection-packs.md#packs-that-are-floor-inputs)). A write grant allows reading, and approving a missing path creates it. A refused command reports the refused paths; nothing is derived from a containing folder or repository.

Git runs in a hermetic boundary: repository configuration cannot gain execution, remotes are admitted before contact, and credentials go only to admitted recipients ([Agent Git](git.md#agent-git)).

## Untrusted content (inbound)

Fetched pages, tool output, MCP results, project prose and model output are data. A chat has read network content when text from beyond this machine reaches its transcript, or when it reads workspace content carrying external custody.

### Rule of two

The host avoids combining private data, untrusted content and external communication in one unbounded path; where a workflow needs all three, confinement, screening and approval reduce the combined authority. Untrusted content is framed as data, markup renders sanitized, and remote images never load in the app.

## Outbound secret guardrails

The secret screen checks host-built plaintext against observed credential evidence and patterns before it leaves, and redaction happens before anything persists. If a required checkpoint cannot be created, the action fails rather than proceeding. See [Secrets and redaction](secrets.md).

## Invariants

- Confinement is the default at every posture; only an approved capability widens or removes it.
- A spawn seam that cannot build its boundary refuses.
- The approval plane has only silent and ask verdicts.
- Floors stay closed inside every grant; key and credential paths are exact-only.
- Project content may tighten policy but never grants itself authority.
- Observed, declared and unobserved destinations stay distinct.
- A resolved fact decides where an effect lands.
