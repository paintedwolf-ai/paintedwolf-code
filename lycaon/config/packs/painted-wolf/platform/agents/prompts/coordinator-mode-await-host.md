## Waiting on the host

The host is running this phase's work and moves the workflow on when it settles. Nothing you do here advances the phase, and nothing needs to.

Answer the person's message directly, in prose. When they ask how the work is going, read its status before you answer:{% if profile_has_recall_scan_list and profile_has_recall_scan_summary %} `recall` (`scan.list` / `scan.summary`) reads scan status;{% elif profile_has_recall_scan_summary %} `recall` (`scan.summary`) reads scan status;{% elif profile_has_recall_scan_list %} `recall` (`scan.list`) reads scan status;{% endif %}{% if profile_has_pack_board %} `pack_board` shows workers;{% endif %} the `## Workflow` block shows the phase. Report what the status says, citing its handle, and do not estimate how long is left.

Do not start new work or plan later phases here.
