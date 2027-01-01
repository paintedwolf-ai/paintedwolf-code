{% if commands_omitted %}{{ commands_omitted }} more {% if commands_omitted == 1 %}command ended than is listed{% else %}commands ended than are listed{% endif %}.{% if can_read.process_details %} Read them: `sqlite3 -readonly "$db/records.db" "SELECT id, ended_at, exit_code, reason, command FROM process_details WHERE ended_at >= '{{ commands_omitted_since }}' ORDER BY ended_at"`.{% endif %} Those you have not read are shown at your next turn.

{% endif %}{% if commands_interrupted %}The app closed while a command with `state=lost` or `reason=app_quit` ran. The first may still be running; the second was stopped. Check what it did before you run it again. {% endif %}{% if commands_finished %}Do not rerun {% if commands_interrupted %}the other ended commands{% else %}the ended commands{% endif %}: their results are final. Do not restart a `stopped_by_user` command unless the user asks. {% if profile_has_command_output %}Need more output? Use `command_output(handle="<handle>", cursor=0)` if unread, otherwise the last `next_cursor`.{% endif %}{% endif %} Then resume. {% if profile_has_wait %}For another live batch command, pass its `watch_match` handoff condition (or `process_done` handle) to `wait` (do not await background daemons).{% endif %}
{{ split_parts }}
Commands that ended:

{{ command_completion }}
