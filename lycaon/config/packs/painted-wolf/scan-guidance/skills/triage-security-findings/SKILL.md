---
name: triage-security-findings
description: Use stored scanner evidence to assess findings, credibility, and changes introduced or resolved by a fix.
metadata:
  paintedwolf.any_of_tools: recall, scan_pack
---

# Triage security findings

1. Use the exact workflow `scan_ids` when supplied; do not substitute a newer ambient scan. Otherwise resolve full ids{% if profile_has_scan_drilldown %} with `recall` (`scan.list`){% endif %}{% if profile_has_scan_pack %} or `scan_pack`'s `per_scan` rows{% endif %}. Board assessment ids are orientation.{% if not profile_has_scan_drilldown and not profile_has_scan_pack %} With neither bound scan offered, report the ids as unresolved.{% endif %} Report unavailable bound scans; never guess ids.
2. Check the scan's completion state before drilling{% if profile_has_scan_drilldown %} with `recall` (`scan.summary`){% endif %}; if the scan is incomplete, follow its status or structured rejection instead of treating partial or absent ingest as a clean result.
3. {% if profile_has_scan_drilldown %}Use `recall` (`scan.findings`) as the primary finding source. Narrow by the requested category, rule, severity, or path and follow `next_request` whenever `truncated` is true.{% else %}Use the offered scan overview rows to identify affected categories and paths, and report when detailed finding query is not offered on this reader.{% endif %}
4. Inspect source only at paths returned by the scanner.{% if profile_has_summarize %} Use `summarize` first{% if profile_has_command %}, or bounded `command` (`sed -n`, `grep -n`) reads when needed{% endif %}, to decide whether the flagged data and control path are reachable;{% elif profile_has_command %} Use bounded `command` (`sed -n`, `grep -n`) reads to decide whether the flagged data and control path are reachable;{% endif %} do not replace scanner triage with a repository-wide manual audit.
5. Triage at category and rule level. Inspect up to three representative findings per requested category unless contradictory evidence or an explicit exhaustive request requires more. Separate confirmed positives from scanner noise and name unreviewed groups.
6. Once a post-fix scan exists, compare it against the baseline{% if profile_has_scan_drilldown %} with `recall` (`scan.compare`) for introduced and resolved findings. Prefer the host's comparison buckets over manually diffing two `scan.findings` result sets.{% endif %} If no later scan has landed yet, say so and stop — asking for one is the coordinator's call, not a finding.
7. Cite scan evidence and exact source locations. Report failed, running, truncated, or unavailable scans as limitations; none means clean only when a complete scan establishes it.

See [scan triage routing](references/scan-triage-routing.md) for ids, pagination, comparison, and stopping rules.
