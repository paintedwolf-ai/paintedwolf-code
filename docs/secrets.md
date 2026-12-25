# Secrets and redaction

Painted Wolf Code separates protected credential bytes from the references an agent can carry. The host may generate, accept, detect or capture a value; the model receives a value-free `{{paintedwolf-secret:…}}` reference, and supported outbound tools resolve it only inside a screened execution copy.

**See also:** [Security](security.md) · [Authorization](authorization.md) · [Tools](tools.md#managed-secret-references) · [Files stage](files-stage.md#secret-spans) · [Prompt assembly](prompt-assembly.md#secret-hygiene-boundary) · [Privacy](privacy.md)

**Machine truth:** [`secretcap`](../lycaon/internal/secretcap) (capabilities, custody, jars, reveal) · [`presence`](../lycaon/internal/presence) (presence broker, chat unlocks) · [`secretmatch`](../lycaon/internal/secretmatch) (reference grammar, catalogs, screening) · [`secretharvest`](../lycaon/internal/secretharvest) · [`credentialstore`](../lycaon/internal/credentialstore) (vault) · [`pw-vault-identity`](../lycaon/cmd/pw-vault-identity) · managed-secret schemas under [`docs/openapi/components/schemas/`](openapi/components/schemas)

## Scope and vocabulary

This is not a secrets manager or a KMS: it protects credentials local work already needs, so the model can use a reference without receiving the value. Commands that use the operating system's credential store request `credential_store` ([Security](security.md#host-processes-and-exceptional-execution)); the app's vault stays on the control-plane floor.

| Mechanism | Job |
|-----------|-----|
| Managed secret | Protect one known value behind a scoped, stable reference |
| Outbound secret screen | Inspect plaintext about to leave through a mediated boundary and ask before disclosure |
| Durable redaction | Replace matched bytes before any transcript, evidence, index, capture or log persistence |
| Secret scanner | Report repository findings through the scanning plane; it creates no references and decides no sends |

Exact-match screening can confirm a guessed low-entropy value, and split or transformed values may evade it. The host reports what it observed, not complete data-loss prevention.

## Credential vault

Every credential family shares one encrypted document, `{configdir}/credential-vault.age`, partitioned by namespace and encrypted to an age X25519 identity. The vault is owner-only and excluded from backups, restores, diagnostics and agent-readable paths.

The design question is who holds the identity, because whoever holds it can read every credential:

- **macOS:** a random identity in the data-protection Keychain, this device only, never synchronized, readable only by the signed engine helper's private access group. There is no file fallback.
- **Linux:** a random identity held by the `pw-vault-identity` system service, whose state belongs to no login user. It releases an identity only to a verified engine of the requesting user whose parent is the installed desktop, both running inside the [protected launch](security.md#protected-linux-launch) and matching the root-owned manifest of an active package generation. The NixOS module installs the same service, the protected launcher and the desktop entry that uses it,, trusting exactly the generations its configuration selects.
- **Development and tests:** a plain identity under the development config root. Shipped builds never select it.

There is no app password, password-wrapped identity or custody transfer, because each would move the key back within reach of same-user programs. A missing or unreachable custodian preserves the encrypted vault and refuses credential operations with a structured code; only an explicit, confirmed reset removes saved credentials, and it never touches projects or history.

The boundary protects secrets at rest and keeps plaintext out of ordinary files and backups. It does not protect an unlocked vault from code running with the same process authority.

## Ignored public values

The `secrets` section of `.paintedwolf/ignores.yaml` is the single store of exceptions for exact public examples and fixture values. Each entry is an exact value with a required reason and optional expiry; there are no regex, path or prefix exceptions, because a pattern exception would silently cover a real credential. The file is committed plaintext under the usual overlay review ([format](project-overlay.md#ignoresyaml)).

Declarations apply only while the project's scanning-and-ignores trust surface is on, and they stop detection at project-attributed boundaries. Managed evidence always wins: an exception never reveals, sends or downgrades a protected credential,. A bundled catalog of documented example credentials likewise only removes asks, only for the strings it names.

## Origins and scopes

A capability's origin (generated, asked, protected detection, marked in a file or draft, entered in settings, or a cookie or token jar) is immutable provenance, never a claim that the copy still matches its source.

Chat scope makes a reference usable by the chat and its workers; project scope by later chats in the project. Scope decides which chats may spend a capability, never how long it lives ([Lifecycle](#lifecycle)). Promotion to project scope is one-way.

Values have a recognition floor of four runes, the length of a PIN, shared by the mint path and the screen, so the host never creates a capability the screen could not match. Marking a file never edits it.

## Custody

Custody says who supplied a value's current bytes, and so what releasing them requires. The vault entry records it beside the bytes, inside the encrypted document, because a process that can rewrite the metadata store must not be able to relabel a value.

| Custody | Bytes come from | Releasing them |
|---|---|---|
| `person` | A person | A reviewed release to each recipient while the person's presence has [unlocked](#unlocking-a-chat-and-revealing-a-value) the chat, at every posture |
| `file` | A project file, which governs them | Ordinary screen and approval |
| `chat` | Chat-scoped generation | Local recipients of that chat, without a card at Light and Balanced |
| `host` | Project-scoped generated values and jars | Ordinary screen and approval |

**Require my approval** turns a `chat` or `host` value into a `person` value in place, one-way, when a generated credential comes to matter.

## Value, metadata, and reference

Protected bytes live only in the vault. The database holds value-free identity, scope, version, lifecycle and use metadata; ordinary API reads and agent tools never return a value, fragment, hash or derived length.

Every managed secret other than a jar has a variable name, unique in its scope. In `command` and `verify` it is an unexported shell variable holding the reference; in Python it is in `os.environ`. A variable is opaque: it may flow into a declared credential position (a header, credential flag, body value or an explicitly exported environment value), and computing on it (length, slicing, comparison) is refused with `SECRET_VALUE_OPAQUE`. The value is substituted only at those declared positions, for the services shown on the card.

```mermaid
flowchart LR
    sources["Generated · asked · detected · marked · entered · jars"] --> values["Protected value store<br/>bytes keyed by version"]
    values --> reference["Stable secret reference"]
    reference --> canonical["Canonical tool call<br/>keeps the reference"]
    canonical --> records["Transcript, approval, and receipt"]
    canonical --> copy["Detached execution copy"]
    values --> copy
    copy --> screen["Outbound secret screen"]
    screen --> sinks["Command · terminal · HTTP · MCP · file save"]
```

The reference is stable while values are versioned: replacing a value keeps the token, and earlier versions never resolve but stay screening evidence. A reference is host grammar, never evidence: screening masks complete tokens before any detector reads the text, and a damaged token is refused rather than sent as literal text. Resolution captures one version per invocation on a detached copy of the arguments, after every approval. Python resolves references only through the native HTTP owner, with the same sinks and screening as `http_request`. Echoed values are rewritten back to their reference before results leave the executor.

## Credential files

Credential files (`.env`, keys, cloud and registry configuration) are indexed per root, and their values become exact screening evidence for the project. A value the model wrote into one from its own arguments, recorded at the write, is not harvested back, because a card would ask the person to approve the model's own output.

[`credential-files.yaml`](../lycaon/config/packs/painted-wolf/security/host/credential-files.yaml) is the only list of names judged in any folder, compared without regard to letter case and through links. Places in the home folder such as `~/.ssh` stand in the ask catalog and the detection packs. At Balanced and Strict:

- Writing any listed file asks, also inside a project. Reading a private key, a key store or a credential file asks as well, `.kube/config` and `.docker/config.json` included. Reading `.npmrc` or `.pypirc` does not, because tools read them on ordinary runs and their values are screened.
- Examples without values ask for nothing. Only a `.env` name may carry `example` or `sample` in its middle; `www.example.com.pem` is a key.
- A `.pem` or `id_*` file that holds only certificates, public keys or parameters is read without a question. One that holds a private key, or that does not show what it is, asks.
- A folder with a listed name, such as `src/credentials`, asks for nothing.
- A public key such as `id_ed25519.pub` asks for nothing unless a private key is stored under that name.
- `certifi/cacert.pem` is read freely. Writing it asks, because it decides which servers a program trusts.

Registered are bindings such as `NAME=value`, the strings of a JSON or YAML document and the body of a PEM private key. The published text fields of a JSON credential file, such as `token_uri`, stay out. Key stores such as `*.p12` are not opened, so their values are not known to screening. While the other files cannot be indexed, tool calls in the project are refused, so no program reads such a file unscreened; a file over the size limit is named in the message.

- **Opening a workspace.** A repeated opening notification costs no extra walk when the same watcher has continuously covered the root since the recorded opening. Missing provenance, a new boot or lost events require reconciliation before admission.
- **Changes.** Unrelated content edits can advance the event counter without a directory walk. The index groups overlapping structural changes into one walk per affected subtree. Changes arriving after that batch remain pending.
- **Traversal.** Directory and file operations use the attached root’s handle to guard against path replacement and symlink escapes.
- **Lost coverage.** If fresh losses invalidate two repair passes, admission stops with a retryable error. Restore coverage or request a retry.
- **Watch limits.** Nonrecursive watchers share one registration budget across attached roots ([`MaxWatchDirectories`](../lycaon/internal/descriptors/watch_registrations.go)). Exhaustion reports incomplete coverage. A stable incomplete root needs a full validation on the first admission at or after its coverage expires ([`CoverageRevalidationInterval`](../lycaon/internal/repochange/watcher_registry.go)).

## Protected user responses

`ask_user(response_type: secret)` submits through a dedicated endpoint. The raw answer never passes through ordinary feedback, workflow variables, transcripts, events or tool results; the waiting invocation receives the reference. See [Coordinator ask user](coordinator-ask-user.md#protected-secret-responses).

## Outbound screening and approval

Before host-built plaintext leaves through a mediated seam, the screen compares the final payload with exact credential evidence and deterministic patterns, once the destination is known and before the send. The provider-request screen inspects exactly the fields it would redact.

### Who receives the send, and which option is faced

Every card names its destination and a closed receiver kind: `model_provider`, `service` or `process`. For a raw detection to a model provider the face is **Protect**, which vaults the value and sends a reference; for a managed value it is the chat release. **Redaction is never the face**: on credential-carrying seams stripping the value fails the call, and command input cannot be rewritten at all. A release grant binds the exact value fingerprints, the reviewed recipient set and surfaces, scope and expiry; a destination's identity includes its resolved endpoint, so repointing a provider withdraws the grant.

### Images before perception

An image's text is screened before a model perceives it ([Visual surface](visual-surface.md#secret-screening-before-perception)). When its text cannot all be read, the gate asks rather than passing the image as clean.

### Reusing a secret with a service

A secret-use permission approves exact current bytes for particular recipients; rotation needs fresh permission. `command`, `verify` and terminal calls may declare `secret_use.services`, HTTP origins that receive the value alongside the process, so one review covers the whole handoff. One card per tool call: every pre-run gate contributes its items to that card, so a secret release and the socket, port or network capability the call needs are reviewed and applied together. A one-use permit is a grant with scope `once`. A recipient may still store or forward what it receives.

#### Secrets the chat generated

A chat-scoped generated value exists only because this chat asked for it. At Light and Balanced it goes without a card to the chat's processes, files it saves and loopback HTTP services, recorded in the ledger as a policy release that grants no connection consent. Anything else asks, as does Strict.

### Redaction receipts and the agent's contest

A standing **Keep redacting** instruction acts with nobody present. Each redacted send gives the agent a single-use receipt; citing it turns the next send into an ordinary card. A contest re-asks; it never releases.

### Trusted AI providers

A person may trust one configured AI provider with credentials. It suppresses that destination's card and nothing else, and withdraws itself when the resolved destination changes.

### Requests the host composed

Requests the host makes for itself (compaction, titles, summaries) never need a credential, so a detected value is stripped without a card. A held send is never retried at another destination or replaced by a truncated stand-in.

## Durable and display redaction

Outbound rewriting acts on the provider-bound copy; durable redaction is the commit rule for every stored copy, card or not. Redaction precedes truncation, so a cap cannot cut a value into an unrecognized fragment. Den renders masks only from host metadata, never from marker text. Captures are screened by their owners before publication: terminal grids and browser pixels are masked in place without changing geometry, and a projection that cannot complete suppresses output rather than claiming redaction it did not perform.

A value can become known after text that holds it was stored. A sweep then screens the messages of the chat and its workers again, their recorded tool results (body, paths, addresses, titles and matched lines) and the search rows of both. One matcher screens a result and the message that cites it, so `recall` reads what the transcript shows, and a mask keeps the line breaks it covers so line citations still hold. What cannot be rewritten waits for the next sweep. An earlier body is reclaimed once no record refers to it.

Every other stored copy keeps the screening it was stored with, for example raw model output, retained output files, compaction views, draft versions, worker briefs and backups.

## Lifecycle

A capability is active, past its agent-use deadline (agent use stops, human reveal continues), unavailable (bytes missing; supplying a value restores the reference), or revoked, the only terminal state. Scope never decides lifetime, because a managed secret stands for a credential that outlives the chat: deleting a chat revokes nothing, and no agent can spend its capabilities afterwards. The agent may revoke what the host supplied; a person revokes what a person supplied.

## Unlocking a chat and revealing a value

Presence is the only authority over a person-held value's plaintext. A challenge names its purpose (`reveal` or `unlock`) and exact subject; the desktop shell confirms the person through the operating system's presence prompt (Touch ID or the device password on macOS, the polkit authentication agent on Linux) and signs it. The bearer can begin a challenge but never complete one.

**Approval and unlock are separate.** Approval answers where a value may go; the unlock answers whether the vault may hand the person's values out now, for one chat and its workers. A held send needs both, so the person confirms once per sitting rather than once per recipient. An unlock ends after an idle period, after a fixed ceiling, from the composer lock, or when the person steps away; where the platform cannot observe stepping away, presence is unavailable rather than an unlock nothing would end. Unlocks live only in engine memory, so a restart locks every chat.

## Scanner findings and protection

A secret-scanner finding never becomes a managed secret automatically, because the vault would keep false positives and imply authority the scanner lacks. A secret scanner's own failure output is withheld, since it is a credential inventory by construction.

## Credential argument advisories

A catalog recognizes credential slots in tool arguments, command flags, environment assignments and authored configuration, and OAR policies warn about literal or weak credentials there. Matches never protect bytes or establish permission; misses never prove safety. New credentials should come from `secret_generate`; existing ones from a variable, a reference or a protected `ask_user` answer.

## Credential-slot extensions

Extension packs can add recognition through credential-slot units; the [example pack](../lycaon/config/fixtures/example-packs/credential-recognition) shows the format. Contributions only add recognition; project content cannot add or disable them.

## Invariants

- Agent-visible records carry variables, references or redaction markers, never managed plaintext; only the execution owner and the outbound screen hold resolved bytes.
- Durable redaction precedes truncation and every persistence fan-out.
- After a sweep, no message or recorded result of the chat holds a value the sweep masks.
- Plaintext of a person-held value leaves only under a reviewed release while its chat is unlocked, and both rest on fresh native presence.
- Custody and unlocks never rest on storage a same-user process can rewrite.
- Vault contents never leave this host; references resolve only where their vault is.
