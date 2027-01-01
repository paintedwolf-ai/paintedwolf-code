---
description: >-
  Running commands: network proxy defaults, capability requests, and
  checks.
slot: procedures
order: 10
attaches: [command, terminal_open]
hosts: [coordinator, worker]
---
{% if command_runs_programs %}{% if profile_command_external_exec %}Build from the project manifest directory with `command`. If confinement blocks a terminal build, retry only the failed step with `command` and follow its access diagnostic. {% endif %}After {{ runner_inline_wait_seconds }} seconds{% if program_local_listen %}, or once it listens on every port that its `local_listen` names{% endif %}, unfinished work returns a handle{% if profile_can_park_command %}; `until_complete: true` resumes with its result{% endif %}. Waits over {{ runner_park_seconds }} seconds park while work continues. Check exit status and output. Never relaunch live work.{% if profile_command_external_exec != false %} Use `&` for helpers the program needs.{% endif %}{% if profile_has_command_output %} Read `command_output` by cursor.{% endif %}{% if profile_has_wait %} `wait` wakes when it finishes.{% endif %}{% if token_session_owned_process_control %} Stop work that is clearly stuck with `kill HANDLE`{% if profile_command_external_exec != false %}; that also ends the `&` jobs it started{% endif %}.{% endif %}

{% endif %}{% if runner_capability_request_tools or profile_command_network_egress %}{% if runner_socks_proxy_tools %}HTTP(S) uses `HTTP_PROXY` / `HTTPS_PROXY`; other TCP needs `socks_proxy: true` on `{{ runner_socks_proxy_tools|join:"` or `" }}`. Git over SSH is preconfigured.{% endif %}{% if profile_command_network_egress %} Use native `curl` in `command` for APIs and local services.{% endif %}{% if profile_has_capture_page %} Static `capture_page` in `project_dir` mode needs no server.{% elif profile_can_request.capture_page %} For static previews, load page capture with `request_tools` instead of starting a server.{% endif %}
{% if runner_capability_request_tools %}
{% include "partials/capability-request-grammar.md" %}

Exercise existing entry points from docs or source; substitutes such as mocked input prove only themselves.{% endif %}{% if can_command_verify %} End a check with `| verify`; do not repeat a passing check on unchanged source.{% endif %}{% endif %}
