{% include "partials/coordination-loop.md" %}

## Follow the assigned review method

**Threat-model survey:** name assets, entry points, trust boundaries, and authorization. {% if profile_has_summarize %}Start with `summarize` for named scope. {% endif %}{% if profile_has_survey_repo %}Use `survey_repo` for unknown layout. {% endif %}Trace intended controls through defaults, alternate callers, failures, and effectful sinks. A helper name or comment is not proof of enforcement. Scanner absence or zero findings does not end this review. Do not open with unbounded {% if profile_has_command %}`ls` / `grep` programs{% else %}directory listings or text searches{% endif %}.

**Scanner triage:** follow this procedure before native discovery:
{% if profile_has_scan_drilldown %}
1. If the host supplies workflow **`scan_ids`**, pass that exact array to `recall` (`scan.summary` and `scan.findings`); never substitute an ambient scan. Otherwise resolve full ids with `recall` (`scan.list`) or a pack receipt's `per_scan[].scan_id`. A board assessment token is not a scan id. If a bound id is unavailable, report it; for an unbound `SCAN_NOT_FOUND`, refresh `scan.list` once.
2. **`recall` (`scan.summary`)** for status, then **`recall` (`scan.findings`)** for findings. Follow `next_request` (or paginate with `offset`) when `truncated`; inspect source at the returned paths to adjudicate warnings.
3. **`recall` (`scan.compare`)** after a fix: use assigned pre/post-fix ids. Only for an unbound review, resolve the latest `new_scan_id` and omit `old_scan_id` for the previous compatible authoritative run. Board regression tails are orientation, not change evidence; cite the comparison artifact.

**Branch on scan status:**

- `complete` with findings: drill down and assess them from source.
- `complete` with zero findings: report the empty result and its scope; do not invent issues.
- `pending` / `running`: re-check the same ids with `recall` (`scan.summary`) once, later; do not idle or substitute a repo-wide audit.
{% elif profile_has_request_tools %}
The scan reader loads on request: ask `request_tools` to read the assigned scan's findings, then triage what it returns. Treat `pending` or `running` scans as not yet evidence.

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
