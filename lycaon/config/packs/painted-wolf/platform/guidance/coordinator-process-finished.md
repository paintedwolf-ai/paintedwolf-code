{% if held_call_handle %}A held call settled: handle={{ held_call_handle }} tool={{ held_call_tool }} outcome={{ held_call_outcome }}.

{% if profile_has_recall_held_call %}Read it with `recall(record={view:"held.call",params:{handle:"{{ held_call_handle }}"}})`, then resume.{% else %}Then resume.{% endif %} {% if profile_has_wait %}To await another live batch job: `wait(conditions=[{"kind":"process_done","handles":["<handle>"]}])`.{% endif %}{% else %}A command job is terminal.

{{ command_completion }}

This terminal envelope is authoritative; do not rerun, and do not restart a `stopped_by_user` command unless the user asks. {% if profile_has_recall_job_output %}Need more output? Use `recall(record={view:"job.output",params:{handle:"<handle>",cursor:0}})` if unread, otherwise the last `next_cursor`.{% endif %} Then resume. {% if profile_has_wait %}For another live batch command, pass its `watch_match` handoff condition (or `process_done` handle) to `wait` (do not await background daemons).{% endif %}{% endif %}
