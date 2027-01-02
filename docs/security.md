# Security

This page owns the threat model, how the security layers compose, and confinement. Approvals and grants are in [Authorization](authorization.md); credentials and redaction in [Secrets and redaction](secrets.md).

**See also:** [Architecture](architecture.md#security-boundaries) · [Project overlay](project-overlay.md#project-trust) · [Detection packs](detection-packs.md) · [MCP](mcp.md) · [Git](git.md#agent-git) · [Privacy](privacy.md) · [Chat databases](chat-databases.md)

**Machine truth:** [`internal/confine`](../lycaon/internal/confine), [`internal/egress`](../lycaon/internal/egress), [`internal/hostproxy`](../lycaon/internal/hostproxy), [`internal/isolation`](../lycaon/internal/isolation), [`internal/gate`](../lycaon/internal/gate), [`internal/protectedpath`](../lycaon/internal/protectedpath), [`cmd/pw-launch`](../lycaon/cmd/pw-launch), security catalogs under `lycaon/config/`; vulnerability reporting in [`SECURITY.md`](../SECURITY.md)

---

## Security usability

Security works best when bounded work stays quiet and exceptional effects stay legible. Repeated low-value prompts dull attention, so contained project work runs quietly at Balanced, while sensitive locations, new destinations, boundary widening and policy matches stay explicit.

| Principle | Consequence |
|-----------|-------------|
| Ask at the effect | Reading untrusted content is not an approval. A card appears when an action crosses an authority or disclosure boundary. |
| Confinement is the default floor | Posture changes when the host asks, not whether the sandbox applies. |
| Cards are host-authored | The model cannot choose the subject, consequence, reuse or recommended option. |
| Reuse is narrow and revocable | A prior answer applies only while its typed subject, scope and expiry still match. |
| Denials are actionable | A refusal names a structured reason and a reachable next step. |
| Claims match observation | "Observed", "declared" and "unobserved" stay distinct. |

Confinement checks whether an effect stayed within permitted capability, not correctness; review, verification and rewind protect correctness.

### What stays quiet, and why

Each quiet is a decision with an accepted cost; changing one means revisiting its reason.

- **Recoverable work is quiet.** Source history tracks agent edits in attached folders, so mistakes are undone.
- **A repository goes as a whole or not at all.** Removing a folder together with the Git repository in it is an ordinary removal: quiet in the chat's own scratch and wherever the host keeps it whole for undo, and asking once only where the host cannot keep it whole. A change inside `.git` alone stays refused, as does removing a repository that an attached folder or another worktree still uses. The built-in commands and the `python` tool judge this by what the removal covers on disk; a started program, a shell's `python3` included, writes within its sandbox and is not judged file by file.
- **Observed work is quiet.** A recorded destination can be audited afterwards, so a new host does not ask alone. After reading untrusted content, the chat's next send to a host asks once.
- **Unobserved authority asks, once per chat.** Direct network, unowned services, OS credential store reads, process control and host execution ask at every posture.
- **Local development is contained.** The chat's own servers stay quiet; other services ask to guard against local SSRF.
- **Default roots follow OS conventions.** Ecosystem lists lag behind; tool homes stay out so caches cannot hold programs that later run.
- **Personal folders are left out quietly.** A program that walks the home folder rarely needs the person's documents or photos. Asking at each walk would teach people to agree, and on macOS that answer would open the folder to the whole app.
- **Light keeps non-droppable gates:** outbound secrets, changed tools, critical detections, unobserved channels. **Approvals off** grants every capability; the sandbox stays the floor.
- **Detections protect the quiet.** No capability approval silences a detection or a person's ask rule.

## Name vs place

A **resolved fact** is what the operating system returns: the address a name resolved to, the file a path refers to. It is the floor, because it describes where an effect lands. A **spelling** is the string, tested only where no resolved fact exists yet. `db.localhost` proves nothing, and a public name resolving to `127.0.0.1` is not an exception.

Each spelling question has one authority: paths in [`internal/fspath`](../lycaon/internal/fspath), basenames in [`internal/fsname`](../lycaon/internal/fsname), loopback hosts in [`internal/egress`](../lycaon/internal/egress). Contract scans fail a second implementation.

Path scopes and approval rules use [pathglob](../lycaon/pkg/pathglob). A file name counts exactly as the file system spells it, and a derived rule keeps that spelling.

A path rule is about the person's files where they lie. Git works out a change first in a private copy of the repository, which no agent command or file tool can read and in which no program of the project runs; it is removed afterwards, also after a crash. Each path of the result is judged by its real place before anything there changes.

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

Both platforms execute only the app's immutable generation and platform-authorized code, never user-writable files: Apple signatures and library validation on macOS; root-installed packages selected by launch policy on Linux.

The Linux package starts the desktop through a setuid bootstrap, `pw-launch`, that places the app in a user namespace owned by root. A same-user process outside holds no capability over it, so the kernel refuses its `ptrace` and memory reads. The vault custodian releases an identity only to an engine and desktop inside that boundary. The bootstrap drops every privilege before admitting the desktop and refuses rather than launching unprotected.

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

Project trust admits content, not authority: repository policy may tighten the host but never grants or lowers the floor ([Project overlay](project-overlay.md#project-trust)). A project rule against file changes holds a started program or a terminal through the sandbox. One that runs without it, by a reviewed `host_execution` or because the sandbox is off, can write what the rule refuses. Inbound external content stays data. The outbound secret screen inspects host-built plaintext before it leaves. MCP definition consent admits an exact sanitized definition.

---

## Confinement

Every agent-spawned subprocess crosses one typed launch boundary carrying executable, arguments, environment, filesystem scope, signal rules, egress mode and approved capabilities. The engine applies it: a Seatbelt profile on macOS; on Linux, user, mount, PID, network and IPC namespaces with Landlock and seccomp. Descendants inherit it. A file gets the same answer by relative and by absolute path. If it cannot be applied or attested, launch refuses instead of asking, across commands, terminals, background jobs, scanners, local MCP servers and the managed browser, avoiding a false sandbox claim. A reviewed `host_execution` action runs unconfined and its receipt says so.

Agent commands start from a reduced environment; the engine's inherited environment never reaches them. No program inherits the engine's open descriptors. Third-party processes the host starts receive only the credentials the person named for them. Environment switches that move the boundary itself are readable by anything that can set the engine's environment; each widening one raises a visible notice.

### Filesystem

Writes reach attached folders, path grants, operating-system cache conventions, bounded package stores and session scratch. Programs may read the home folder, because toolchains keep their files all over it. What the [personal folders](../lycaon/config/packs/painted-wolf/security/host/ask-triggers/paths.yaml) hold is closed to them for as long as the approval question would ask about it: a walk leaves them out without a card, and the agent asks when it needs one. Attached folders stay open there. The app's configuration tree and protected locations are held separately. [Chat databases](chat-databases.md#who-can-read-and-save) are never reachable as files. Tool homes and their `bin` directories are not write roots: programs there run unsandboxed. Nor, on Linux, are XDG data and state directories, which hold user services and desktop entries.

One ordered rule list, `confine.FilesystemRules`, renders the macOS profile, compiles the Linux plan and answers host verdicts, so the three cannot disagree; a kernel parity test holds them together. A worker's mounted view is its only path to its work; the backing store and other workers' branches are floors with no approval route.

### Host processes and exceptional execution

Native process tools inspect and signal the session's own descendants without a sandbox, rechecked before delivery so PID reuse cannot redirect a signal. Otherwise, `command` accepts `process_control`, which also shows other programs and their open ports; `credential_store` (read-only OS credential store, never the app vault); or `host_execution` (no sandbox). Each asks once per chat at every posture. Revocation applies from the next decision; a running process keeps what the kernel already admitted. As in a terminal, a program that a `host_execution` command started outlives that command and the app; stopping the command ends it.

### Egress

A confined process gets no network, mediated network through the host broker, direct network (explicit, unobserved), or exact local capabilities.

One broker serves the host at a stable address, so proxy variables do not change between runs. Identity is the calling process, resolved through an inherited descriptor that fork, exec and setsid preserve; where descent cannot be observed, mediated egress is not offered. A process a command left running is recorded against its project's running action, or refused when none runs. On Linux a sandboxed command's processes end with the command.

Plain HTTP is mediated per request; CONNECT and SOCKS tunnels are decided by host, port and transport together, and every redirect hop crosses the gate. Hosts known before a run share the call's one card; a host discovered while running asks on its own. Proxy settings that are invalid or unsupported fail rather than authorize a direct retry, and pinned routes keep proxy-side DNS from changing the destination. The engine's own TLS trusts the system store; on Linux it ignores `SSL_CERT_FILE` and `SSL_CERT_DIR`, which a same-user process could set.

### Denials are legible

Refusals are attributed from structured observations, never command prose, and name the capability that would admit them. Where an operating system cannot stream every refusal, the action marks its witness incomplete. An empty list never proves that nothing was refused.

Operating system refusals are reported separately, with a cause only when errno, file flags or mount flags establish it. The host offers to create a missing path only when the running process could. An approval cannot override the operating system.

### Platform coverage

Linux and macOS enforce the same policy. A capability a platform cannot represent fails that launch rather than running unconfined.

- **Linux** adds private PID, IPC and network namespaces and a rebuilt `/dev`. Its seccomp supervisor performs every `connect`, `bind` and `listen` from its own address copy, blocking post-check tampering. Outside write roots, protected paths stay closed even if replaced or created mid-run: sibling entries are granted individually, so newly appearing files in that folder stay unreadable until the next command. Floor: Landlock ABI 3 and unprivileged user namespaces (the package's AppArmor profile grants these only to its own executables). Path rules for reading hold at every open, which the supervisor makes itself, except for a name that another process swaps while an allowed program starts or while an allowed call changes a file's mode, owner, times or extended attributes, a hard link made before the command to a file that a pattern or a folder rule covers, and a file that an approved outside service hands over.
- **macOS** allows Mach service lookup broadly minus a short list (a posture limit, not a boundary) and allows System V shared memory and semaphores for confined tools like PostgreSQL; because the namespace is machine-wide, a confined command can reach same-user objects its mode admits (Linux isolates IPC per launch). A command can open only the terminal it started on and terminals it allocates, under every grant. Path rules for a program go by name, so an older hard link under another name stays open, and a program, though no built-in command, can move a folder out from below a `*` in a pattern.

### Newly downloaded package code

Actions that run newly fetched code are recognized from a [manager catalog](../lycaon/config/packs/painted-wolf/security/host/package-execution-managers.yaml). The card shows the resolved coordinate; a `package_coordinate` grant binds manager, name and version, so a changed version asks again. Each action runs in a fresh reduced boundary with egress limited to registries. This is a safer boundary, not provenance verification. Packages started inside a script or Makefile keep the script's access, including project secret files, because the host does not recognize them.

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

Inside every path grant, including `/`, the control-plane, protected and agent-policy floors stay closed, and key-material and credential-store paths are granted only by exact path. Those paths come from two detection packs the boundary reads ([floor inputs](detection-packs.md#packs-that-are-floor-inputs)). Card scoping, ancestor widening and refusal reporting live in [Path grants](authorization.md#path-grants).

## Untrusted content (inbound)

Fetched pages, tool output, MCP results, project prose and model output are data. A chat has read network content when text from beyond this machine reaches its transcript, or when it reads workspace content carrying external custody.

A file keeps its origin when a command copies, moves, unpacks, or changes it, and content committed to Git carries its origins back on checkout. An installed program's printed, piped, scratch, and output writes carry the origins of held files it could read, while files it writes into the project keep an origin only where the host knows the content came from a held source. An origin that cannot be read counts as outside.

### Rule of two

The host avoids combining private data, untrusted content and external communication in one unbounded path; where a workflow needs all three, confinement, screening and approval reduce the combined authority. A worker given copied untrusted text counts as having read it. Untrusted content is framed as data, markup renders sanitized, and remote images never load in the app.
