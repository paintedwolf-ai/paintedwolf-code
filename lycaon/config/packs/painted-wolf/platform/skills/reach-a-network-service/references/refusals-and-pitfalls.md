# Network refusals and pitfalls

## Reading a refusal

Application errors are clues, not host decisions. Read the command result's structured network observations and `boundary_refusal` first. With no observation, keep the cause unresolved; a timeout alone proves neither permission nor peer failure.

| Observed need or boundary | Next move |
|---------------------------|-----------|
| Client resolves locally under mediation | Check proxy support and configuration; the broker resolves proxied hostnames. Use direct IP only when the required client cannot use the mediated route. |
| UDP or a confirmed raw-network requirement | {% if runner_direct_ip_tools %}Request `capability_request.direct_ip` on `{{ runner_direct_ip_tools|join:"` or `" }}` with declared destinations.{% else %}No offered tool accepts a direct IP request.{% endif %} SOCKS carries TCP only. |
| TCP listener | {% if runner_local_listen_tools %}Declare `capability_request.local_listen` with its ports.{% else %}No offered tool accepts a local listener request.{% endif %} An `EPERM` string alone does not prove this boundary. |
| Unix socket path | {% if runner_socket_tools %}Request that exact `capability_request.socket_paths` route or the matching host resource.{% else %}No offered tool accepts a socket request.{% endif %} |
| Loopback connection | {% if runner_loopback_connect_tools %}Declare `capability_request.loopback_connect` for its ports{% else %}No offered tool accepts a loopback connect request{% endif %}; listening is separate. |
| Proxy-ignoring TCP client | {% if runner_socks_proxy_tools %}Try its supported SOCKS route with `socks_proxy: true`; direct IP is the fallback when it cannot use mediation.{% else %}No offered tool accepts a SOCKS request.{% endif %} |
| Client reports missing SOCKS support | Inspect injected proxy fields and client support. HTTP clients should use the HTTP proxy; adding SOCKS env cannot install client support. |
| Host reports mediation unavailable | Report the broker failure and the bounded alternative; do not infer this from client text. |

`network_mode` describes the route, not a successful exchange. Even `exit_code: 0` can accompany handled lookup or connection failures. Report what structured observations and application results establish, including unresolved gaps.

## Do not

- **Do not declare the environment broken from one client error.** Recover through the matching route when supported by observations; report a proven broker failure or unresolved limitation honestly.
- **Do not narrate host policy.** Report what the command proved and the fallback you took. Do not explain why a command paused unless they ask.
- **Do not let a later omitted field retract an earlier working result.** A later {% if command_runs_programs %}`command`{% else %}call{% endif %} that omitted `direct_ip` and failed at lookup is that invocation's boundary, not evidence the earlier run was wrong or that the host cannot reach the network.
- **Do not reshape the project for this host box.** Mediation is host policy. Prefer {% if runner_socks_proxy_tools %}`socks_proxy`, {% endif %}one-shot env, or client flags on the invocation over durable product changes whose only purpose is to ignore injected proxy vars. Close out when a result was mediation-conditioned; green here is not ambient CI parity.
- **Do not partially strip proxy environment variables** to "fix" mediation. Clearing only some of `HTTP_PROXY` / `HTTPS_PROXY` / `ALL_PROXY` (and their lowercase forms) leaves the others and reproduces the same failure. {% if runner_socks_proxy_tools %}Prefer `socks_proxy` for SOCKS clients, or disable{% else %}Disable{% endif %} env trust in the HTTP client when the process must ignore mediation.
- **Do not retry the same call unchanged.** A boundary refusal is deterministic; the second attempt fails identically.
- **Do not request direct IP for TCP that mediation already carries** (HTTP via default env{% if runner_socks_proxy_tools %}, other TCP via `socks_proxy: true`{% endif %}).
- {% if can_command_external_selector %}{% if profile_command_network_egress %}**Do not run an installed shell HTTP client through `external` for an exchange native `curl` in `command` represents.** {% endif %}{% endif %}Readiness is a wait on `endpoint_readiness`, not a request loop{% if can_read.endpoint_readiness and token_await_host_condition and session_records %}: {% include "partials/act-wait-ready.md" %}{% endif %}.
- **Do not request direct IP just to run a server.**{% if runner_local_listen_tools %} `local_listen` covers the bind while egress stays mediated — a strictly smaller request than unobserved direct networking.{% endif %}
- **Do not use direct IP for loopback.**{% if runner_loopback_connect_tools %} `loopback_connect` leaves external egress unchanged.{% endif %}
- **Do not describe a declared destination as restricting *where* you connected.** It bounds protocol and port. The host cannot restrict the peer and does not claim to.
