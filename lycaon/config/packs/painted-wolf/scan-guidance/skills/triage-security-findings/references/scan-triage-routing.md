# Scan triage routing reference

Scanner results are bounded evidence from configured engines, not proof that unreported code is safe.

## Find and read

Run these with `sqlite3 -readonly` on {% if folder_databases %}{{ folder_databases }}{% else %}the folder's database{% endif %}. Each folder has its own.

- Which scans there are, and whether they ended: {% include "partials/read-scan-state.md" %}
- How many findings, by severity: `SELECT severity, finding_count, scope_complete, withheld FROM scan_totals('<scan_id>') WHERE finding_count > 0`
- The same findings as groups: `SELECT group_id, rule_id, level, finding_count, location_count, message FROM scan_groups WHERE scan_id = '<scan_id>' AND state = 'open' ORDER BY finding_count DESC`
- The findings: `SELECT severity, rule_id, path, line, summary FROM scan_findings WHERE scan_id = '<scan_id>' AND state = 'open' ORDER BY severity_rank, path LIMIT 50`
- What the scan could not look at: `SELECT path, warning_kind, detail FROM scan_coverage WHERE scan_id = '<scan_id>'`
- What a fix changed: `SELECT change_kind, severity, rule_id, path, line FROM scan_comparison('<new_scan_id>', '<old_scan_id>') WHERE change_kind <> 'persisted'`; without the second id it compares with the previous comparable scan
{% if can_write.scan_requests_insert %}
Start a scan only when one is asked for: {% include "partials/act-start-scan.md" %}. It runs in the background{% if token_await_host_condition %}; {% include "partials/act-wait-scan.md" %} returns when it has ended{% endif %}.
{% endif %}
Keep the scan ids of a workflow throughout. On `SCAN_NOT_FOUND`, report a missing bound scan; look for another one only in unbound work. No row in `scan_runs` means that nothing was scanned, not that the project is clean.

## Adjudicate a finding

1. Read the rule, severity, message, path, line, and scanner provenance.
2. Inspect the bounded source region and the nearest relevant definition or caller.
3. Establish whether input is controlled, validation occurs earlier, the path is reachable, and the reported sink or consequence is real.
4. Classify the example as a confirmed positive, scanner noise, or unresolved with the exact missing fact.
5. Stop sampling a rule when representative results establish its repeated shape; disclose the remaining count.

Do not tune or suppress a scanner merely because a finding is inconvenient. Rule changes and detection-pack authoring are separate tasks.

## Ignore ledger (`.paintedwolf/ignores.yaml`)

Deliberate test fixtures, test canaries, and confirmed false positives are ignored in `.paintedwolf/ignores.yaml` rather than tuning detection rules or suppressing scanners.

```yaml
version: 1
findings:
  - id: <unique-id>
    path: <session-folder-relative-path>
    kind: secret  # optional: secret, sast, or sca
    reason: <why this finding is an expected test fixture or confirmed noise>
```

When proposing an ignore entry:
1. Confirm the finding is deliberate test material or verified false positive from scanner evidence.
{% if profile_has_write_tools %}2. Edit `.paintedwolf/ignores.yaml`{% if profile_command_mutation %} with `command`{% endif %}.
3. The user sees the exact change and decides on it.{% else %}2. Report the proposed `.paintedwolf/ignores.yaml` entry (`id`, `path`, `kind`, `reason`) for somebody who can change files.{% endif %}
