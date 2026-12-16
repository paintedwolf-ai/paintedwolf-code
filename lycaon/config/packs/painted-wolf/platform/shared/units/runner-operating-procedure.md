---
description: >-
  Running commands: network proxy defaults, capability requests, and
  verification flags.
slot: procedures
order: 10
attaches: [command, verify, terminal_open]
hosts: [coordinator, worker]
---
{% if profile_has_command %}{% if profile_command_external_exec %}Build from the project manifest directory with `command`. If confinement blocks a terminal build, retry only the failed step with `command` and follow its access diagnostic. {% endif %}After {{ runner_inline_wait_seconds }} seconds, unfinished work returns a handle{% if profile_can_park_command %}; `until_complete: true` resumes with its result{% endif %}. Waits over {{ runner_park_seconds }} seconds park while work continues. Check exit status and output. Never relaunch live work.{% if profile_command_external_exec != false %} Use `&` for helpers the program needs.{% endif %}{% if profile_has_recall_job_output %} Read `recall(record={view:"job.output",params:{handle:"<handle>",cursor:0}})` by cursor.{% endif %}{% if profile_has_wait %} `wait` wakes when it finishes.{% endif %}{% if profile_has_command_stop %} Stop work that is clearly stuck with `command_stop`{% if profile_command_external_exec != false %}; that also ends the `&` jobs it started{% endif %}.{% endif %}

{% endif %}{% if runner_capability_request_tools or profile_command_network_egress %}{% if runner_socks_proxy_tools %}HTTP(S) uses `HTTP_PROXY` / `HTTPS_PROXY`; other TCP needs `socks_proxy: true` on {% for tool in runner_socks_proxy_tools %}{% if not forloop.First %}{% if forloop.Last %} or {% else %}, {% endif %}{% endif %}`{{ tool }}`{% endfor %}. Git over SSH is preconfigured.{% endif %}{% if profile_command_network_egress %} Use native `curl` in `command` for APIs and local services.{% endif %}{% if profile_has_capture_page %} Static `capture_page` in `project_dir` mode needs no server.{% elif profile_can_request.capture_page %} For static previews, load page capture with `request_tools` instead of starting a server.{% endif %}
{% if runner_capability_request_tools %}
{% include "partials/capability-request-grammar.md" %}

Exercise existing entry points from docs or source; substitutes such as mocked input prove only themselves.{% endif %}{% if can_command_verify %} Use `command(verification=true, …)` for checks; do not repeat a passing check on unchanged source.{% endif %}{% endif %}
