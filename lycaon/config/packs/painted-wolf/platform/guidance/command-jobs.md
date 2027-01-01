## Live handles

Host-authoritative ledger of this session's jobs.
{% for job in jobs %}{% if job.exited %}- handle={{ job.handle }} state=exited exit_code={{ job.exit_code }}{% if job.refusals_unknown %} sandbox_refusals=unknown{% elif job.refusals %} sandbox_refusals={{ job.refusals }}{% endif %} tool={{ job.origin_tool }}
{% else %}- handle={{ job.handle }} mode={{ job.mode }} tool={{ job.origin_tool }} elapsed={{ job.elapsed }}{% if job.deadline_in %} deadline_in={{ job.deadline_in }}{% endif %}{% if job.watch_handle %} watch={{ job.watch_handle }}{% endif %}
{% endif %}{% if job.command %}  command={{ job.command }}
{% endif %}{% endfor %}
{% if has_running %}{% if can_read.output %}Read a job's output with {% include "partials/act-read-output.md" %}.{% else %}Live job output stays recorded on `<handle>`.{% endif %}{% if token_session_owned_process_control %} Stop: `kill <handle>` in `command`.{% endif %} Do not relaunch a live job. You see a job's end at your next turn.{% if can_read.process_details %} To see it sooner: {% include "partials/act-wait-job.md" %}.{% endif %}
{% endif %}{% if has_exited %}An exited row shows a terminal state you have yet to receive in a result. {% if can_read.output %}Read its output with {% include "partials/act-read-output.md" %}{% if can_read.sandbox_refusals %}, and its refusals in `sandbox_refusals` by the same `task_id`{% endif %}.{% else %}Its output and recorded refusals remain on `<handle>`.{% endif %}
{% endif %}
