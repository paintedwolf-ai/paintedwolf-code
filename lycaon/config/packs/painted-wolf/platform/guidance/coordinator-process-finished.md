{% if held_call_handle %}A held call settled: handle={{ held_call_handle }} tool={{ held_call_tool }} outcome={{ held_call_outcome }}.

{% if profile_has_held_result %}Read it with `held_result(handle="{{ held_call_handle }}")`, then resume.{% else %}Then resume.{% endif %} {% if profile_has_wait %}To await another live batch job: `wait(conditions=[{"kind":"process_done","handles":["<handle>"]}])`.{% endif %}{% else %}Commands that ended:

{{ command_completion }}

{% if commands_omitted %}{{ commands_omitted }} more ended.{% if profile_has_command %} Read them: `sqlite3 -readonly "$db/records.db" "SELECT id, ended_at, exit_code, reason, command FROM process_details WHERE ended_at >= '{{ commands_omitted_since }}' ORDER BY ended_at"`.{% endif %} Those you have not read are shown at your next turn.

{% endif %}{% if commands_interrupted %}The app closed while a command with `state=lost` or `reason=app_quit` ran. The first may still be running; the second was stopped. Check what it did before you run it again. {% endif %}{% if commands_finished %}Do not rerun {% if commands_interrupted %}the other commands{% else %}these commands{% endif %}: their results are final. Do not restart a `stopped_by_user` command unless the user asks. {% if profile_has_command_output %}Need more output? Use `command_output(handle="<handle>", cursor=0)` if unread, otherwise the last `next_cursor`.{% endif %}{% endif %} Then resume. {% if profile_has_wait %}For another live batch command, pass its `watch_match` handoff condition (or `process_done` handle) to `wait` (do not await background daemons).{% endif %}{% endif %}
