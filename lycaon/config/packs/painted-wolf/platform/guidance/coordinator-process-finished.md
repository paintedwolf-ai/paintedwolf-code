A command job is terminal.

{{ command_completion }}

This terminal envelope is authoritative; do not rerun, and do not restart a `stopped_by_user` command unless the user asks. {% if profile_has_command_output %}Need more output? Use `command_output(handle="<handle>", cursor=0)` if unread, otherwise the last `next_cursor`.{% endif %} Then resume. {% if profile_has_wait %}For another live batch command, pass its `watch_match` handoff condition (or `process_done` handle) to `wait` (do not await background daemons).{% endif %}
