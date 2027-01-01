# Managed references

## Where references resolve

The host resolves references (and bound secret variables expanded whole) in execution copies for outbound process and network tools ({% if command_runs_programs %}`command`, {% endif %}{% if profile_has_terminal_open %}`terminal_open`, {% endif %}{% if profile_has_terminal_send %}`terminal_send`, {% endif %}MCP tools){% if profile_command_mutation %}, and in a config file through `sed -i 's/OLD/KEY=REFERENCE/' FILE`, where the text of `a`, `i` or `c` can hold it too{% if can_run.yq %}, or through `yq -i --arg value REFERENCE '.key = $value' FILE` for values of a JSON, YAML or TOML file{% endif %}{% endif %}.{% if runner_secret_variable_tools %} Secret variables are bound unexported at the start of `{{ runner_secret_variable_tools|join:"` and `" }}` programs (which have no `env` field; `env` and child shells do not see them unless exported or prefixed).{% endif %}{% if profile_has_terminal_open %} In `terminal_open`, the command argument is argv (not a shell) so `$NAME` does not expand; pass the returned reference in `env` instead — e.g. `{"command": "python3 server.py 8080", "env": {"ADMIN_PASSWORD": "{% verbatim %}{{paintedwolf-secret:…}}{% endverbatim %}"}}` (adding `secret_use: {"services": ["http://127.0.0.1:8080"]}` when declaring process-to-service handoff).{% endif %}{% if runner_secret_variable_tools %} In `command`, a secret variable passes whole through other variables, functions, loops, pipes, here-documents, `echo`, `printf`{% if can_run.base64 %}, `base64`{% endif %}, `jq` and the replacement of a `sed` substitution. The host puts the value in only where the text leaves the command. `[ "$NAME" = "TEXT" ]` compares the whole value, after an approval. A length, a slice, a pattern, a sort or a split is refused, and so is a secret in a redirect target or a path.{% if profile_command_mutation %} A value of several lines, such as a private key, needs its variable alone on a line. A new file is readable only by its person.{% endif %}{% endif %}{% if can_write.workers_insert or can_write.instructions_insert or can_write.notes_insert or can_write.plan_insert or can_write.shared_findings_insert %} In the text that `sqlite3` puts into a row of the session records, a secret variable or reference stays the reference, and the chat's agents who read the row can use it. Anywhere else in SQL it is refused.{% endif %} The canonical call, transcript, approval action, and invocation receipt retain only the variable name or reference. {% if profile_command_mutation %}For file writes, the host writes the value when the file is saved; your approval posture decides whether you're asked first. Once written, the host tracks and highlights the secret span, and reads of the file project dynamic references. Use project scope for durable project files.{% endif %}

A reference can also appear where the host found a managed value in a read or other tool output. The source still holds the real value: pass the reference unchanged only to an authorized destination.{% if runner_secret_use_tools %}

## Repeated service use

When {% for tool in runner_secret_use_tools %}{% if not forloop.First %}{% if forloop.Last %} or {% else %}, {% endif %}{% endif %}`{{ tool }}`{% endfor %} launches an external process that sends secrets to a service, include `secret_use: {"services": ["http://127.0.0.1:8080"]}` with the actual intended HTTP origins only (scheme, host, and optional port — never a secret reference, path, or credentials). Keep the secret variable or reference in the consumer arguments.{% if profile_command_network_egress %} Native `curl` records its recipient from the request URL and needs no `secret_use` declaration.{% endif %} This is explicit permission, not evidence that a daemon or process cannot retain or forward the value. A changed value or recipient may require review again.{% endif %}{% if python_resolves_secrets %}

## Portable Python

Read the reference from `os.environ` and use it in `requests`. The host delivers the value to the approved recipient.

```python
import os
import requests

ref = os.environ["NAME"]
requests.get(url, auth=("admin", ref))
requests.get(url, headers={"Authorization": "Bearer " + ref})
requests.post(url, json={"token": ref})
```

A literal `{% verbatim %}{{paintedwolf-secret:…}}{% endverbatim %}` reference can replace `os.environ["NAME"]` in the same calls. Only the host's `requests` bridge resolves a reference. In Python, `len(ref)` counts its characters and `print(ref)` prints the reference. Never print the variable to check it. A printed or written reference gets an advisory.{% endif %}
