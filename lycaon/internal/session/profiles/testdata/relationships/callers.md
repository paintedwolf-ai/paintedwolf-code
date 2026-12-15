# Verify callers across files

Use only a database listed for the current root. Recheck its name and permissions after roots or views change. Read the source directly if the required view is unavailable. An ordinary SQLite file has separate access rules.

{% if profile_has_command %}In sqlite3, inspect `.schema calls` on the listed operand. Exit 3 means incomplete evidence. Check coverage and diagnostics before interpreting missing rows.
{% endif %}
Find the target, then choose its ID by checking the path and declaration. For example, two libraries could both export a function named unpack.

```sql
SELECT id, qualified_name, path, line
FROM definitions WHERE name = 'unpack'
ORDER BY path, line LIMIT 20;
```

Join the caller ID to definitions. Bind the chosen target ID to the parameter in this query.

```sql
SELECT d.qualified_name, c.path, c.line, c.col, c.site_id, c.returned
FROM calls AS c JOIN definitions AS d ON d.id = c.caller_id
WHERE c.callee_id = ?
ORDER BY c.path, c.line, c.col, c.site_id LIMIT 50;
```

Count distinct site IDs, including separate calls on one line. For another hop, match the next callee ID to the first caller ID. A returned value of 1 marks a direct return. NULL leaves its use unknown. Inspect unresolved calls, aliases and the cited source before claiming completeness. A limit can hide more sites.

{% if profile_has_python %}If Portable Python offers the workspace module, use its help to check currently available roots. On a connection to the selected root, pass the parameter separately with `db.execute(sql, (target_id,))`. Handle `workspace.PartialResultError` as incomplete evidence and check the source.
{% endif %}
Keep this investigation read-only. Reacquire IDs after changing snapshots.
