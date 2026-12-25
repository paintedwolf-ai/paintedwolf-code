# MCP

Model Context Protocol providers bring third-party tools into the agent. This page covers how the host keeps them inside its own authority: who may configure a provider, where sessions run, how a changed definition is caught, and how errors reach the model.

**See also:** [Security](security.md) · [Tools](tools.md) · [Extend](extend.md) · [Agent tool feedback](agent-tool-feedback.md) · [Host contract](host-contract.md) · OpenAPI `docs/openapi/paths/mcp.yaml`

**Machine truth:** [`lycaon/internal/mcp`](../lycaon/internal/mcp) (closed catalog codes in `catalog.go`, pins in `tool_pins.go`) · recipe catalog [`mcp-recipes.yaml`](../lycaon/config/packs/painted-wolf/platform/host/mcp-recipes.yaml) and distro layer [`distro-mcp.yaml`](../lycaon/config/packs/painted-wolf/platform/host/distro-mcp.yaml) · `{configdir}/mcp.yaml` · `{project}/.paintedwolf/mcp.yaml` · `{configdir}/mcp-tool-pins.yaml`

## Providers and catalog

An MCP **provider** is a configured instance; a **recipe** is a template for one. Provider rows merge from three layers, distro → user → project, field by field.

```mermaid
flowchart TD
    distro["Distro layer"] --> merge["Merged catalog"]
    user["User mcp.yaml"] --> merge
    project["Project .paintedwolf/mcp.yaml"] --> merge
    merge -->|"catalog safety failure"| rejected["Rejected row<br/>(stays on disk, editable)"]
    merge --> entry["Provider entry"]
    entry -->|"enable"| connect["Connect + auth"]
    connect --> discover["Sanitized definitions<br/>staged as one generation"]
    discover -->|"remote definition changed"| drift["consent_drift ask"]
    discover --> register["Register mcp_&lt;id&gt;_* tools"]
    register --> percall["Per-call session confined to the<br/>calling project's roots"]
```

The host derives each provider's **class** from transport facts, never from an authored field: `local` is a stdio command or HTTP to loopback, `web` is remote HTTPS.

A row that fails a catalog safety check is rejected with a closed code and stays on disk and editable, so the person can fix what they wrote. An unreadable user or project layer is dropped and reported; the app still starts. A failed Settings change restores the prior overlay and generation.

Row and recipe formats, auth kinds, and credential placement are documented in the recipe catalog header; the code set is in `catalog.go`.

## What a project may do

The catalog the agent reads, the set of callable host tools, is the device merge of the distro and user layers. A project layer may only narrow it, because repository content is admitted, not trusted ([Project overlay](project-overlay.md#project-trust)).

| Question | Answer |
|----------|--------|
| Can a project put a tool on an agent? | No. A project-declared provider appears in that project's Settings and Test connection, and never becomes a callable tool |
| Can a project turn a provider off? | Yes, for calls made from that project only |
| Can a project turn a provider on? | Only one it could have declared itself: loopback, no credentials |
| Which project's answer applies to a call? | The calling session's. Scope travels with the request; there is no registry-wide current project |

A project cannot declare stdio, a remote endpoint, or a credential: each would let a cloned repository run code, reach a host, or spend a credential nobody configured.

## Sessions and confinement

A local stdio provider is spawned per project and confined to that project's roots, never a union. The one host-initiated exception is discovery and a connection check with no project selected: that session runs under device scope and answers only `tools/list`; every tool call runs in a session confined to the calling project.

A stdio server is third-party code the host executes, so it starts in a reduced environment (path, home, temp, locale) and never inherits the sidecar's environment. The row's `env` map is the only way to hand it a credential, and declared values still cross the standard injection filter, so `env` cannot carry a loader-hijack or shell-hook variable. The host-minted `@self` API token, available only to the distro self-MCP entry, is the one value delivered past that filter.

Trust changes drop that project's live sessions. A pooled session carries a fingerprint of its effective connection (URL, command, arguments, environment, headers, credential); any change, including an edit made outside Settings, closes it before the next call connects.

## Enablement and authentication

Enabling a provider connects, authenticates, discovers, and registers its `mcp_<id>_*` tools. Enablement is the person's grant that admits its definitions; restricted roles still see only their profile allowlist. A pack's MCP requirement refers to a provider and never enables one. Every invocation still crosses posture, approval, confinement, egress, project scope, and definition integrity.

Secrets never appear on GET or in transcripts; tokens live in the encrypted credential vault. Credentials go only to the origin they belong to: scheme, host and port of the configured endpoint, or of the token endpoint for a sign-in. A redirect from http to https on the same host is followed; any other redirect to another origin is refused, and the provider's row names the address it leads to. A sign-in leaves out the query of the endpoint, where a key may stand: no request of it carries the query, and the `resource` it names is the one the server publishes, or the address without its query. Sign in uses a loopback redirect (RFC 8252) with state checking, PKCE, and dynamic client registration; a server that will not register a client gets a static token instead. The addresses a server names for sign-in may be no nearer to this computer than the server itself: a public server names public addresses, one on the local network may also name that network, and one on this computer may also name this computer. Such a name is looked up here once per request, and the request dials only the checked address. The provider's own host is reached the way its connection is; behind a proxy, which looks the name up itself, the provider counts as public. A refused address is named with the reason (`mcp_sign_in_address_refused`, `mcp_sign_in_address_unknown`), and a person can allow it for that provider: `sign_in_addresses` in the device `mcp.yaml`, or Allowed sign-in addresses in its settings. A project cannot. The authorization page is checked before the browser opens it; the browser then looks the name up itself. Every sign-in ends as one recorded outcome (`sign_in` on the provider, [`McpSignInOutcome`](openapi/vocab/McpSignInOutcome.yaml)) that the settings dialog follows. Provider status comes from machine facts, never error prose: `needs_auth` is the HTTP 401 or 403 the transport observed.

## Tool-definition integrity

A tool's description and schema steer which tool the model picks and define what it may send. They arrive at discovery, before any per-call gate reads arguments, so a provider that shows one definition at enable time and another later has changed what the agent does with nothing visible to the person.

**The exact sanitized definition is what is admitted.** Discovery stages each provider's sanitized definitions, status, and consent fingerprints as one generation; an invalid provider contributes nothing, and publication waits out in-flight calls, so the definition the consent gate evaluated is the one dispatched. Invisible formatting characters are stripped from every string in the definition before it reaches the model, Settings, or the fingerprint; property names are left alone because they are wire names. The description is marked as untrusted tool metadata.

**Pins detect change.** For remote providers the host hashes each tool's name, title, description, input schema, and `readOnlyHint` into `mcp-tool-pins.yaml` (`0600`).

| Rule | Why |
|------|-----|
| Remote only | A stdio or loopback provider is one you run; pinning it would ask on every rebuild while you develop it |
| First sight is silent | Enablement is the consent baseline; the pin notices a later change underneath it |
| A change asks once | One `consent_drift` ask at every posture, Light included ([Authorization](authorization.md#gates)). It never denies, never auto-approves, and never clears another gate. A `tools/list_changed` notification re-fingerprints mid-session |
| Approval re-pins | A legitimate version bump costs one card per changed tool |
| Unreadable pins fail closed | A corrupt pin file or failed write is never a fresh baseline; calls return `MCP_CONSENT_STATE_UNAVAILABLE` until consent state can be committed |
| Not covered | A provider malicious from first use. Pins detect substitution, not intent |

## Results and errors

| Concern | Behavior |
|---------|----------|
| Structured results | A `structuredContent`-only answer renders as JSON rather than an empty string |
| Binary and referenced content | Described by kind, MIME type, and URI; bytes stay out of the transcript |
| Server-declared codes | Namespaced under `MCP_SERVER_`, so a peer cannot mint a host rejection code |
| Peer evidence kinds | Namespaced under `mcp_server_`, so a peer naming a host kind lands beside it, not on top of it |
| Provider unavailable | Repeated transport faults open a per-provider circuit breaker that rejects with `MCP_TRANSPORT_UNAVAILABLE` |

## Protocol surface

Tools only. The client advertises roots and handles `tools/list_changed`; it does not advertise sampling or elicitation, so a peer cannot make the host run a model or prompt the person as a side effect of a tool call. Resources and prompts are not exposed.

## Invariants

- The admitted definition is the exact sanitized definition; a remote change asks before use.
- A project layer narrows the device catalog and never adds a callable tool, endpoint, process, or credential.
- Every tool call runs in a session confined to the calling project.
- A stdio server receives only declared, filtered environment values.
- Provider status and errors come from machine facts, never prose.
