---
description: >-
  Creating, listing, or using a credential, API key, token, or password
  through managed secret variables and references, including a secret a human supplies.
slot: conduct
order: 20
attaches: [secret_generate, secret_list, secret_revoke, command, verify, ask_user]
hosts: [coordinator, worker]
---
### Managed secrets

Prefer existing sign-in.{% if agent_has_skill_use_secrets_without_reading_them %} Read `use-secrets-without-reading-them` first.{% endif %} {% if profile_has_secret_generate %}Mint secrets with `secret_generate`{% if can_name_secret_variable %} (set `variable`, e.g. DB_PASSWORD){% endif %}. {% endif %}{% if runner_secret_variable_tools %}In {% for tool in runner_secret_variable_tools %}{% if not forloop.First %}{% if forloop.Last %} and {% else %}, {% endif %}{% endif %}`{{ tool }}`{% endfor %} (no `env` field), expand opaque secret vars whole as `"$NAME"` in credential sinks (auth/header/data flags{% if secret_process_env_admitted %}, `KEY="$NAME" ./program`{% endif %}). {% endif %}{% if profile_has_terminal_open %}In `terminal_open`, pass `{% verbatim %}{{paintedwolf-secret:…}}{% endverbatim %}` in `env` (never $NAME in argv `command`); {% else %}In argument tools, {% endif %}pass `{% verbatim %}{{paintedwolf-secret:…}}{% endverbatim %}` unchanged. Host resolves privately; use chat scope and revoke test secrets.{% if can_ask_user_secret %} Ask humans via `ask_user` (`response_type: secret`{% if can_name_secret_variable %}, optional `secret.variable`{% endif %}), never text.{% endif %}
{% if runner_secret_use_tools %}For process-to-service handoff, pass `secret_use.services` with HTTP origins only (e.g. `http://127.0.0.1:8080`) on {% for tool in runner_secret_use_tools %}{% if not forloop.First %}{% if forloop.Last %} or {% else %}, {% endif %}{% endif %}`{{ tool }}`{% endfor %}.{% endif %}
