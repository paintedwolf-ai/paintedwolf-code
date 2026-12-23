# Where a dependency finding reaches the code

{% if can_run.sqlite3 %}A dependency finding names a line in a manifest. The folder's database under Workspace folders holds that finding, the packages the manifest names now, and the code that uses them. Run each query with `sqlite3 -readonly` on that database.

## Current reach

A finding belongs to a package only while the manifest still has the bytes that were scanned, so the join compares the digests as well as the path and line.

```sql
SELECT DISTINCT f.rule_id, p.package_name, p.version, u.path, u.line, u.spelling, d.qualified_name AS used_in, c.caller AS called_from
FROM main.scan_findings f
JOIN main.package_evidence p ON p.manifest_path = f.path AND p.manifest_line = f.line AND p.manifest_digest = f.artifact_digest
JOIN main.imports i ON i.path = p.path AND i.line = p.line AND i.module = replace(p.package_name, '/', '.')
JOIN main.unresolved_calls u ON u.path = i.path AND (u.spelling = i.alias OR instr(u.spelling, i.alias || '.') = 1)
  AND u.reason NOT IN ('dynamic_receiver', 'shadowed_binding', 'lexical_binding')
LEFT JOIN main.definitions d ON d.path = u.path AND d.id = u.caller_id
LEFT JOIN main.calls c ON c.callee_id = d.id
ORDER BY 1, 2, 4, 5, 8;
```

Each row is a call into the package, the definition that makes it and one direct caller of that definition.

Keep every relation in one database. Two folders can hold the same manifest at the same path, and a finding of one says nothing about the other. For a second folder, run the query on its own database, or attach it and change every `main.` to its name.

## No rows

No rows is not proof that the package is unused. Status 3 says that evidence is missing: only some npm and Go declarations have package evidence, and other ecosystems have none. `SELECT * FROM capabilities WHERE relation = 'package_evidence'` lists what each language supports. Search the source for the import before you call a finding unreachable.

## After the manifest changed

A finding scanned in other bytes has no current reach. This query lists what the manifest at that path names now:

```sql
SELECT DISTINCT 'historical' AS basis, f.rule_id, f.summary, f.path, f.line AS scanned_line, p.package_name, p.version, p.manifest_line AS line_now
FROM main.scan_findings f
JOIN main.package_evidence p ON p.manifest_path = f.path AND p.manifest_digest IS NOT f.artifact_digest AND p.role <> 'export'
ORDER BY 2, 6;
```

Compare the package in the summary with these names. Report a match as historical: the finding is from an earlier version of the manifest, and only a new scan shows whether it still applies. Never match by line number, because the line can now name another package.
{% else %}This reader cannot query the folder's database. Read the manifest at the finding's path, search the source for imports of the package it names, and report the reach as unconfirmed when you cannot do either.
{% endif %}
