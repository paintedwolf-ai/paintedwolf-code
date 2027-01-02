{% if commands_omitted %}{{ commands_omitted }} more {% if commands_omitted == 1 %}command ended than is listed{% else %}commands ended than are listed{% endif %}.{% if can_read.process_details and session_records %} Read them: `sqlite3 -readonly {{ session_records }} "SELECT id, ended_at, exit_code, reason, command FROM process_details WHERE ended_at >= '{{ commands_omitted_since }}' ORDER BY ended_at"`.{% endif %} Those you have not read are shown at your next turn.

{% endif %}{% if commands_interrupted %}The app closed while a command with `state=lost` or `reason=app_quit` ran. The first may still be running; the second was stopped. Check what it did before you run it again. {% endif %}{% if commands_finished %}Do not rerun {% if commands_interrupted %}the other ended commands{% else %}the ended commands{% endif %}: their results are final. Do not restart a `stopped_by_user` command unless the user asks. {% if can_read.output %}Need more output? {% include "partials/act-read-output.md" %}.{% endif %}{% endif %} Then resume.{% if can_read.process_details and token_await_host_condition %} For another command that will end by itself: {% include "partials/act-wait-job.md" %}. Do not wait for a server to end.{% endif %}
{{ split_parts }}
Commands that ended:

{{ command_completion }}
