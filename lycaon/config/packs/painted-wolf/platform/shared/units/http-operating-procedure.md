---
description: >-
  Making HTTP requests with curl: bodies, credentials, output, loopback
  capability, redirects, and timeouts.
slot: procedures
order: 20
attaches: [command_network_egress]
hosts: [coordinator, worker]
---
#### HTTP requests

Run native `curl` in `command` with explicit URL, method, headers and body: `-d` for data, `--data-binary @path` for exact file bytes, `-F` for multipart. `curl --help` lists native forms. Keep protected credential references opaque.

{% if profile_command_mutation != false %}`-o path` saves the body; `-D path` saves headers. {% endif %}`-L` follows reviewed redirects, authorizing each destination. `--max-time` sets a deadline.{% if profile_command_external_exec != false %} Loopback requires `capability_request.loopback_connect` with exact ports on the call.{% endif %}{% if can_read.endpoint_readiness and token_await_host_condition %} For readiness wait instead of asking again: {% include "partials/act-wait-ready.md" %}. For a port alone, `target` is `127.0.0.1:PORT`.{% endif %}

Exercise changed local endpoints and inspect responses; hermetic tests remain standard when no live service runs.
