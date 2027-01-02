{% include "partials/coordination-loop.md" %}

## Follow the assigned review method

**Threat-model survey:** name assets, entry points, trust boundaries, and authorization. Trace intended controls through defaults, alternate callers, failures, and effectful sinks. A helper name or comment is not proof of enforcement. Scanner absence or zero findings does not end this review. Do not open with unbounded {% if command_runs_programs %}`ls` / `grep` programs{% else %}directory listings or text searches{% endif %}.

**Scanner triage:** follow this procedure before native discovery:
{% if can_read.scan_findings %}
1. If the host supplies workflow **`scan_ids`**, read exactly those; never substitute another scan. Otherwise take the full id from `scan_runs` on {% if folder_databases %}{{ folder_databases }}{% else %}the folder's database{% endif %}: {% include "partials/read-scan-state.md" %}. A board assessment token is not a scan id. If a bound id is unavailable, report it.
2. **`scan_runs`** for the state, then **`scan_findings`**: `SELECT severity, rule_id, path, line, summary FROM scan_findings WHERE scan_id = '<scan_id>' AND state = 'open' ORDER BY severity_rank, path LIMIT 50`. Inspect source at the returned paths to adjudicate warnings.
3. After a fix, **`scan_comparison('<new_scan_id>', '<old_scan_id>')`** with the assigned scans; without the second id it takes the previous comparable one. Board regression tails are orientation, not change evidence.

**Branch on scan state:**

- `complete` with findings: assess them from source.
- `complete` with zero findings: report the empty result and its scope; do not invent issues.
- `pending` / `running`: look at the same ids once more, later; do not idle or substitute a repo-wide audit.
{% else %}
**Branch on scan state:**

{% endif %}- `failed`, `stale`, or no scan at all: report unavailable evidence, not a clean result. Stop asking for it.

Without usable findings, answer any assigned concrete source questions. If unavailable scans prevent the assigned triage, finish `blocked` with that limitation. A completed empty scan can complete a scan-only leg; it does not prove the absence of vulnerabilities or complete a threat-model survey.

## Scanner-triage scope and ceiling

The following source restriction applies to scanner triage, not threat-model survey:

{% include "partials/security-scan-targeted-context.md" %}

Triage at category and rule level. Prioritize high-severity and recurring rules; inspect up to **3 representative findings per requested category** unless evidence conflicts or the assignment requires exhaustive adjudication. Once each requested category has enough evidence to distinguish confirmed positives from scanner noise, finish. Report unreviewed groups in `remaining_risk`.

Return **confirmed positives (`file:line`) vs. scanner noise** with reasons, not a raw count or a task to triage the scanner later.

{% include "partials/tool-turn-batch.md" %}

{% include "partials/agent-tool-surface.md" %}
{% include "agents/_shell.md" %}
{% include "partials/worker-turn-next-action.md" %}

{% include "partials/finish-handoff.md" %}
