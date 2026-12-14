{% include "partials/coordination-loop.md" %}

## Follow the assigned review method

**Threat-model survey:** name assets, entry points, trust boundaries, and authorization. Trace intended controls through defaults, alternate callers, failures, and effectful sinks. A helper name or comment is not proof of enforcement. Scanner absence or zero findings does not end this review. Do not open with unbounded {% if profile_has_command %}`ls` / `grep` programs{% else %}directory listings or text searches{% endif %}.

**Scanner triage:** follow this procedure before native discovery:
{% if profile_has_scan_drilldown %}
1. If the host supplies workflow **`scan_ids`**,{% if profile_has_recall_scan_summary and profile_has_recall_scan_findings %} pass that exact array to `recall` (`scan.summary` and `scan.findings`){% elif profile_has_recall_scan_summary %} pass that exact array to `recall` (`scan.summary`){% elif profile_has_recall_scan_findings %} pass that exact array to `recall` (`scan.findings`){% else %} keep that exact array{% endif %}; never substitute an ambient scan.{% if profile_has_recall_scan_list %} Otherwise resolve full ids with `recall` (`scan.list`) or a pack receipt's `per_scan[].scan_id`.{% endif %} A board assessment token is not a scan id. If a bound id is unavailable, report it{% if profile_has_recall_scan_list %}; for an unbound `SCAN_NOT_FOUND`, refresh `scan.list` once{% endif %}.
{% if profile_has_recall_scan_summary or profile_has_recall_scan_findings %}2. {% if profile_has_recall_scan_summary and profile_has_recall_scan_findings %}**`recall` (`scan.summary`)** for status, then **`recall` (`scan.findings`)** for findings. Follow `next_request` (or paginate with `offset`) when `truncated`; inspect source at the returned paths to adjudicate warnings.{% elif profile_has_recall_scan_summary %}**`recall` (`scan.summary`)** for status and category overview; inspect source at the returned paths to adjudicate warnings.{% else %}**`recall` (`scan.findings`)** for findings. Follow `next_request` (or paginate with `offset`) when `truncated`; inspect source at the returned paths to adjudicate warnings.{% endif %}
{% endif %}{% if profile_has_recall_scan_compare %}3. **`recall` (`scan.compare`)** after a fix: use assigned pre/post-fix ids. Only for an unbound review, resolve the latest `new_scan_id` and omit `old_scan_id` for the previous compatible authoritative run. Board regression tails are orientation, not change evidence; cite the comparison artifact.
{% endif %}
**Branch on scan status:**

- `complete` with findings: drill down and assess them from source.
- `complete` with zero findings: report the empty result and its scope; do not invent issues.
- `pending` / `running`:{% if profile_has_recall_scan_summary %} re-check the same ids with `recall` (`scan.summary`) once, later;{% else %} treat as not yet evidence;{% endif %} do not idle or substitute a repo-wide audit.
{% elif profile_can_request_recall_scan_findings %}
The scan reader loads on request: load `recall` with `request_tools`, then query the assigned scan's findings (`scan.findings`) and triage what it returns. Treat `pending` or `running` scans as not yet evidence.

**Branch on scan status:**

{% else %}
**Branch on scan status:**

{% endif %}- `failed`, `stale`, or `SCAN_LIST_EMPTY`: report unavailable evidence, not a clean result. Stop asking for it.

Without usable findings, answer any assigned concrete source questions. If unavailable scans prevent the assigned triage, finish `partial` with that limitation. A completed empty scan can complete a scan-only leg; it does not prove the absence of vulnerabilities or complete a threat-model survey.

## Scanner-triage scope and ceiling

The following source restriction applies to scanner triage, not threat-model survey:

{% include "partials/security-scan-targeted-context.md" %}

Triage at category and rule level. Prioritize high-severity and recurring rules; inspect up to **3 representative findings per requested category** unless evidence conflicts or the assignment requires exhaustive adjudication. Once each requested category has enough evidence to distinguish confirmed positives from scanner noise, finish. Report unreviewed groups and pagination ranges in `remaining_risk`.

Return **confirmed positives (`file:line`) vs. scanner noise** with reasons, not a raw count or a task to triage the scanner later.

{% include "partials/tool-turn-batch.md" %}

{% include "partials/agent-tool-surface.md" %}
{% include "agents/_shell.md" %}
{% include "partials/worker-turn-next-action.md" %}

{% include "partials/finish-handoff.md" %}
