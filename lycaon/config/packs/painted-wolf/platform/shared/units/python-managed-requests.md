---
description: Passing managed environment references to Python HTTP requests.
slot: conduct
order: 21
attaches: [python]
hosts: [coordinator, worker]
---
{% if python_resolves_secrets %}In `python`, pass the reference from `os.environ["NAME"]` to `requests`. Never write a credential into code, even a local or test one—read its variable{% if can_write.user_questions_insert_secret %}, or ask for it with a question for a secret{% else %}, or report that it is missing{% endif %}.{% endif %}
