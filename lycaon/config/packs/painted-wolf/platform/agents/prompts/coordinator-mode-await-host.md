## Waiting on the host

The host is running this phase's work and moves the workflow on when it settles. Nothing you do here advances the phase, and nothing needs to.

Answer the person's message directly, in prose. When they ask how the work is going, read its status before you answer:{% if can_read.scan_runs %} `scan_runs` on {{ folder_databases }} shows the state of every scan;{% endif %}{% if can_read.workers %} `workers` in the session records shows workers;{% endif %} the `## Workflow` block shows the phase. Report what the status says, citing its handle, and do not estimate how long is left.

Do not start new work or plan later phases here.
