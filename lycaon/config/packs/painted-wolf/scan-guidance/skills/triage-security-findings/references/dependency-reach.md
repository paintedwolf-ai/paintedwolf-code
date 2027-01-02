# Where a dependency finding reaches the code

{% if can_read.packages %}A dependency finding names a package. The project's requirement leads to the imports of that package, and the imports lead to the calls. Run this with `sqlite3 -readonly` on {% if folder_databases %}{{ folder_databases }}{% else %}the folder's database{% endif %}:

```sql
SELECT DISTINCT f.rule_id, f.package_name, f.package_version, f.path AS found_in, r.path AS manifest, r.name AS requirement,
  i.path, i.line AS import_line, i.module, c.line AS call_line, c.spelling, c.qualifier, d.qualified_name AS used_in, k.caller AS called_from
FROM main.scan_findings f
LEFT JOIN main.finding_requirements q ON q.scan_id = f.scan_id AND q.fingerprint = f.fingerprint
JOIN main.packages r ON r.role = 'requires' AND r.ecosystem = f.ecosystem AND r.name = coalesce(q.requirement, f.package_name)
JOIN main.imports i ON i.package_id = r.id
LEFT JOIN main.unresolved_calls c ON c.path = i.path AND (c.import_id = i.id OR (i.local_name IS NULL AND c.qualifier IS NOT NULL))
LEFT JOIN main.definitions d ON d.id = c.caller_id
LEFT JOIN main.calls k ON k.callee_id = d.id
WHERE f.scan_id = '<scan_id>' AND f.artifact_current = 1
ORDER BY 1, 5, 7, 8, 10, 14;
```

- **Different names.** A requirement can be an alias of the affected package or bring it in through a dependency. A finding without a source matches every installation of that name and version. Check the manifest and source before tracing calls. Use of the requirement alone does not prove a call to the affected code.
- **Calls that are candidates.** A row with a `qualifier` is a Go call whose package is not settled. {% if profile_command_external_exec %}In the manifest's folder, `GOPROXY=off go list -json=Name <module>` prints the package's real name from the module cache or the `vendor` folder. Keep the calls whose `qualifier` is that name. If it prints none, the import is the answer and the calls stay candidates.{% else %}The import is the answer and the calls stay candidates.{% endif %}
- **Imports without a call** prove the import only. Read the file to see how it uses the package.

Compare `found_in` with `manifest`: in a folder with several projects, a finding in one project's lock file says nothing about another project's manifest. Keep every relation in one database for the same reason.

## No rows

No rows does not prove that the package is unused. Look for the step that ended:

```sql
SELECT f.rule_id, f.path, f.package_name, f.artifact_current, q.requirement
FROM main.scan_findings f
LEFT JOIN main.finding_requirements q ON q.scan_id = f.scan_id AND q.fingerprint = f.fingerprint
WHERE f.scan_id = '<scan_id>' AND f.package_name IS NOT NULL;
```

- `artifact_current` is 0: the file changed after the scan. Report the finding as historical until a new scan. NULL: the scanned or the current file could not be read.
- `requirement` is NULL: the file does not say what brings the package in, or it could not be read and the statement ends with status 3. If the project does not require the package itself, {% if profile_command_external_exec %}ask its package manager, for example `go mod why -m <module>`{% else %}its package manager knows what brings it in; name that as the open step{% endif %}.
- The project requires the package and has no import for it: `SELECT DISTINCT path, module FROM main.imports WHERE package_id IS NULL` lists the imports that no requirement explains. Python distributions and Maven artifacts can have another name than their import. An installed copy lists it: a `*.dist-info` folder in `top_level.txt` or `RECORD`, a jar in its folders. If nothing shows it, report the reach as open.{% else %}This reader cannot query the folder's database. Take the package from the finding, search the source for its imports, and report the reach as unconfirmed when you cannot.{% endif %}
