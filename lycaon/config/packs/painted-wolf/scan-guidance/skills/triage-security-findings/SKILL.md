---
name: triage-security-findings
description: Use stored scanner evidence to assess findings, credibility, and changes introduced or resolved by a fix.
metadata:
  paintedwolf.any_of_relations: scan_findings
---

# Triage security findings

1. Use the exact workflow `scan_ids` when supplied; do not substitute a newer ambient scan. Otherwise take them from `scan_runs`: {% include "partials/read-scan-state.md" %}. Board assessment ids are orientation. Report unavailable bound scans; never guess ids.
2. Look at `state` and `coverage_state` before its findings. A scan that is not `complete` has no findings to read yet, and that is no clean result.
3. Start with the groups, then read the findings that matter, with only the columns you need: `SELECT severity, rule_id, path, line, summary FROM scan_findings WHERE scan_id = '<scan_id>' AND state = 'open' ORDER BY severity_rank, path LIMIT 50`. Narrow by `kind`, `rule_id`, `severity` or `path`.
4. Inspect source only at paths returned by the scanner{% if command_runs_programs %}, with bounded `command` (`sed -n`, `grep -n`) reads, to decide whether the flagged data and control path are reachable{% endif %}. Do not replace scanner triage with a repository-wide manual audit.
5. Triage at category and rule level. Inspect up to three representative findings per requested category unless contradictory evidence or an explicit exhaustive request requires more. Separate confirmed positives from scanner noise and name unreviewed groups.
6. Once a post-fix scan exists, compare it with the baseline through `scan_comparison()`; do not compare two result sets yourself. If no later scan has landed yet, say so and stop — asking for one is the {% if worker_leg %}coordinator{% else %}user{% endif %}'s call, not a finding.
7. Cite scan evidence and exact source locations. Report failed, running, truncated, or unavailable scans as limitations; none means clean only when a complete scan establishes it.

See [scan triage routing](references/scan-triage-routing.md) for ids, pagination, comparison, and stopping rules.{% if can_run.sqlite3 %} See [dependency reach](references/dependency-reach.md) to find the code that uses the package a dependency finding names.{% endif %}
