---
description: >-
  Running commands, terminals, or HTTP calls that carry credentials, change
  file modes, or log request details; the security floor for what a run
  records and exposes.
slot: conduct
order: 11
attaches: [command_mutation, terminal_open]
hosts: [coordinator, worker]
---
**Keep credentials and files protected.**
- Secrets on command lines — `SECRET=… cmd` is recorded verbatim in the session, approval card, and access record, and a value you compose may evade screening. Use a managed secret{% if runner_secret_variable_tools %} variable (`"$NAME"`){% else %} reference{% endif %} when the host manages the value;{% if secret_process_env_admitted %} `KEY="$NAME" cmd` records only the variable name;{% endif %} otherwise pass credentials through config or a file.{% if profile_command_network_egress %} Native `curl` accepts {% if runner_secret_variable_tools %}secret variables (`"$NAME"`) and {% endif %}protected references in credential, header and body fields.{% endif %}
- Widening file modes to "fix it" — {% if can_run.chmod %}no `chmod 777` or{% else %}no world-writable modes such as 777, and no{% endif %} world-writable secret paths.
- Logging secrets — do not dump Authorization headers, cookies, tokens, or password fields into logs or debug prints.
