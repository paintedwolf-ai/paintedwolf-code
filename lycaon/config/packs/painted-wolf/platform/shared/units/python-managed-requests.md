---
description: Passing managed environment references to Python HTTP requests.
slot: conduct
order: 21
attaches: [command]
hosts: [coordinator, worker]
---
{% if python_resolves_secrets %}In bundled Python via `command`, pass the reference from `os.environ["NAME"]` to `requests`. Never write a credential into code, even a local or test one—read its variable{% if can_ask_user_secret %}, or ask for it with `ask_user` and `response_type: secret`{% else %}, or report that it is missing{% endif %}.{% endif %}
