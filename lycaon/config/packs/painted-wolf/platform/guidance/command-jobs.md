## Live handles

Host-authoritative ledger of this session's jobs.
{% for job in jobs %}{% if job.exited %}- handle={{ job.handle }} state=exited exit_code={{ job.exit_code }}{% if job.refusals_unknown %} sandbox_refusals=unknown{% elif job.refusals %} sandbox_refusals={{ job.refusals }}{% endif %} tool={{ job.origin_tool }}
{% else %}- handle={{ job.handle }} mode={{ job.mode }} tool={{ job.origin_tool }} elapsed={{ job.elapsed }}{% if job.deadline_in %} deadline_in={{ job.deadline_in }}{% endif %}{% if job.watch_handle %} watch={{ job.watch_handle }}{% endif %}
{% endif %}{% if job.command %}  command={{ job.command }}
{% endif %}{% endfor %}
{% if has_running %}{% if profile_has_command_output %}Read `command_output(handle="<handle>", cursor=0)` for diagnostics and continue from `next_cursor`.{% else %}Live job output stays recorded on `<handle>`.{% endif %}{% if token_session_owned_process_control %} Stop: `kill <handle>` in `command`.{% endif %} Do not relaunch a live job. You see a job's end at your next turn.{% if profile_has_wait %} To see it sooner, wait{% if profile_has_watch %} or watch{% endif %}.{% endif %}
{% endif %}{% if has_watched %}Continue independent work.{% if wait_watch_match_allowed %} When blocked, wait on the returned `watch_match` condition with `until_complete=true`.{% endif %}{% if watch_control_offered %} Use `watch_control` to manage observation.{% endif %}
{% endif %}{% if has_exited %}An exited row shows a terminal state you have yet to receive in a result. {% if profile_has_command_output %}Read the output and recorded refusals with `command_output` using the last `next_cursor`, or 0 for an unread stream.{% else %}Its output and recorded refusals remain on `<handle>`.{% endif %}
{% endif %}{% if has_held %}mode=held is a call that outlived its wait and keeps running.{% if profile_has_held_result %} Read `held_result(handle="<handle>", wait_ms=30000)`.{% else %} Output remains on `<handle>`.{% endif %}{% if profile_has_held_stop %} Stop: `held_stop(handle="<handle>")`.{% endif %} Do not repeat the call.
{% endif %}{% if has_unwatched_wait and wait_process_done_allowed %}No read needed → `wait(until_complete=true,conditions=[{"kind":"process_done","handles":["<handle>"]}])`.{% endif %}
