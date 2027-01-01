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

Every credential family shares one encrypted document, `{configdir}/credential-vault.age`, partitioned by namespace and encrypted to an age X25519 identity. Backups, diagnostics and agents never read it.

The design question is who holds the identity, because whoever holds it can read every credential:

- **macOS:** a random identity in the data-protection Keychain, this device only, never synchronized, readable only by the signed engine helper's private access group. There is no file fallback.
- **Linux:** a random identity held by the `pw-vault-identity` system service, whose state belongs to no login user. It releases an identity only to a verified engine of the requesting user, started by the installed desktop inside the [protected launch](security.md#protected-linux-launch).
- **Development and tests:** a plain identity under the development config root. Shipped builds never select it.

There is no app password, password-wrapped identity or custody transfer, because each would move the key back within reach of same-user programs. Without its custodian the vault stays as it is and credential operations are refused; only a confirmed reset removes saved credentials, never projects or history.

The boundary protects secrets at rest and keeps plaintext out of ordinary files and backups. It does not protect an unlocked vault from code running with the same process authority.

## Ignored public values

The `secrets` section of `.paintedwolf/ignores.yaml` is the single store of exceptions for exact public examples and fixture values. Each entry is an exact value with a required reason and optional expiry; there are no regex, path or prefix exceptions, because a pattern exception would silently cover a real credential. The file is committed plaintext under the usual overlay review ([format](project-overlay.md#ignoresyaml)).

Declarations apply only while the project's scanning-and-ignores trust surface is on, and they stop detection at project-attributed boundaries. Managed evidence always wins: an exception never reveals, sends or downgrades a protected credential. A bundled catalog of documented example credentials likewise only removes asks, only for the strings it names.

## Origins and scopes

A capability's origin is immutable provenance, never a claim that the copy still matches its source.

Chat scope makes a reference usable by the chat and its workers; project scope by later chats in the project. Scope decides which chats may spend a capability, never how long it lives ([Lifecycle](#lifecycle)). Promotion to project scope is one-way.

Values have a recognition floor of four runes, the length of a PIN, shared by the mint path and the screen, so the host never creates a capability the screen could not match. Marking a file never edits it.

Every screen hides the same parts of a value: the whole and, because diffs and excerpts show a key line by line, each line. A line counts from eight characters and only where it stands alone; otherwise a stored configuration's `data:` or `true` would hide ordinary text. The headings of a key are the same in every key and stay readable. Base64 of a longer text around a value or one of its lines is hidden wherever it stands. In an edited review, each hidden part comes back only at a place that the person left unchanged.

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

Every managed secret other than a jar has a variable name, unique in its scope. It is in `os.environ` in Python and an unexported shell variable in `command`. While a command runs, the variable holds a stand-in that travels through variables, functions, pipes and the commands that pass text on. The value replaces it at one place, after the approval, where a text is saved, given to a program or sent. So ordinary shell works, and what needs the text itself, such as a length, a slice, a pattern or an order, is refused: the stand-in would give a wrong answer, and the true one would show part of the value. An unquoted secret is never split: it stays one word, and a custom `IFS` that could split it is refused. Whether a whole value equals another is answered from the value, after its own approval, because the chat learns the answer.

Only references the program states count: a secret variable, or a token typed in the command. A reference that arrived in text read while the program ran stays a reference, because whoever wrote that text would otherwise choose where a secret goes. In SQL a secret can stand only in the text of a row, which keeps the reference. A saved text is an ordinary write with the reference in its `content`, which the person reviews. A value of several lines needs its reference alone on a line; elsewhere its rest would stand outside its place. A new file is readable only by its person.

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

Credential files (`.env`, keys, cloud and registry configuration) are indexed per root, and their values become exact screening evidence for the project. A value the model wrote into one from its own arguments, recorded at the write, is not harvested back, because a card would ask the person to approve the model's own output. A value built around a managed secret, such as a connection string, is not harvested either: the managed secret already stops it at every screen.

- **Current as of the call.** Admission compares every folder it listed and every file it read with the disk and reads again only what differs. File events do not take part, because macOS can lose them silently. While files keep changing, a pass that began after the request is enough.
- **File systems.** An unchanged file is skipped only where the file system's change times were measured and hold. Elsewhere, such as on a container's overlay root, a program can change a mapped file without moving its change time, so each admission reads the credential files again.

## Protected user responses

A secret answer to `ask_user` goes straight to the vault, and the waiting invocation receives the reference. See [Coordinator ask user](coordinator-ask-user.md#protected-secret-responses).

## Outbound screening and approval

Before host-built plaintext leaves through a mediated seam, the screen compares the final payload with exact credential evidence and deterministic patterns, once the destination is known and before the send. The provider-request screen inspects exactly the fields it would redact.

### Who receives the send, and which option is faced

Every card names its destination and a closed receiver kind: `model_provider`, `service`, `process`, `file`, or `comparison` with the command that compares. For a raw detection to a model provider the face is **Protect**, which vaults the value and sends a reference; for a managed value it is the chat release. **Redaction is never the face**: on credential-carrying seams stripping the value fails the call, and command input cannot be rewritten at all. A release covers exactly the reviewed values and recipients; a destination's identity includes its resolved endpoint, so repointing a provider withdraws the release.

### Images before perception

An image's text is screened before a model perceives it ([Visual surface](visual-surface.md#secret-screening-before-perception)). When its text cannot all be read, the gate asks rather than passing the image as clean.

### Reusing a secret with a service

A secret-use permission approves exact current bytes for particular recipients; rotation needs fresh permission. A command may name the services that receive the value alongside its process. Each tool call has one card, so the release and the socket, port or network access it needs are reviewed together. A recipient may still store or forward what it receives.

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

A value can become known after text that holds it was stored. A sweep then screens the messages and recorded tool results of the chat and its workers again. One matcher screens a result and the message that cites it, so a read of the records shows what the transcript shows, and a mask keeps the line breaks it covers so line citations still hold. Every other stored copy, such as raw model output or a backup, keeps the screening it was stored with.

## Lifecycle

A capability is active, past its agent-use deadline (agent use stops, human reveal continues), unavailable (bytes missing; supplying a value restores the reference), or revoked, the only terminal state. Scope never decides lifetime, because a managed secret stands for a credential that outlives the chat: deleting a chat revokes nothing, and no agent can spend its capabilities afterwards. The agent may revoke what the host supplied; a person revokes what a person supplied.

## Unlocking a chat and revealing a value

Presence is the only authority over a person-held value's plaintext. A challenge names its purpose (`reveal` or `unlock`) and exact subject; the desktop shell confirms the person through the operating system's presence prompt (Touch ID or the device password on macOS, the polkit authentication agent on Linux) and signs it. The bearer can begin a challenge but never complete one.

**Approval and unlock are separate.** Approval answers where a value may go; the unlock answers whether the vault may hand the person's values out now, for one chat and its workers. A held send needs both, so the person confirms once per sitting rather than once per recipient. An unlock ends after an idle period, after a fixed ceiling, from the composer lock, or when the person steps away; where the platform cannot observe stepping away, presence is unavailable rather than an unlock nothing would end. Unlocks live only in engine memory, so a restart locks every chat.

## Scanner findings and protection

A secret-scanner finding never becomes a managed secret automatically, because the vault would keep false positives and imply authority the scanner lacks. A secret scanner's own failure output is withheld, since it is a credential inventory by construction.

## Credential argument advisories

A catalog recognizes the places where credentials are usually written, and policies warn about a literal or weak one there. Matches never protect bytes or establish permission; misses never prove safety. Extension packs can only add recognition ([example](../lycaon/config/fixtures/example-packs/credential-recognition)); project content cannot change it.

## Invariants

- Agent-visible records carry variables, references or redaction markers, never managed plaintext; only the execution owner and the outbound screen hold resolved bytes.
- Plaintext of a person-held value leaves only under a reviewed release while its chat is unlocked, and both rest on fresh native presence.
- Custody and unlocks never rest on storage a same-user process can rewrite.
- Vault contents never leave this host; references resolve only where their vault is.
