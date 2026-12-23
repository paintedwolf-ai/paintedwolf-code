# Verify callers across files

Use only a database currently listed for the intended root. Recheck its name and permissions after roots or views change. Reacquire IDs after changing snapshots. An ordinary SQLite file has separate access rules. Keep this investigation read-only.

Find candidates for a symbol such as Callee. Check the source path, definition line and qualified name before tracing it.

```sql
SELECT id, qualified_name, path, line
FROM definitions WHERE name = 'Callee'
ORDER BY path, line, id LIMIT 20;
```

Join identities on both sides of the call. The example assumes a qualified name of Callee. If several definitions share that name, distinguish them by the target ID in the last column.

```sql
SELECT owner.qualified_name, c.path, c.line, c.col, c.site_id,
       c.returned, c.result_use, c.caller_id, c.callee_id
FROM calls AS c JOIN definitions AS owner ON owner.id = c.caller_id
JOIN definitions AS target ON target.id = c.callee_id
WHERE target.qualified_name = :symbol
ORDER BY c.path, c.line, c.col, c.site_id LIMIT 50;
```

{% if profile_has_command %}In sqlite3, inspect `.schema calls` on the listed operand. Set this text parameter on its own line before the second query in the same input. Exit 3 means incomplete evidence.

```sqlite
.parameter set :symbol 'Callee'
```
{% endif %}
{% if profile_has_python %}If Portable Python offers workspace queries, use the `sqlite3.connect` example from `python(module="portablepython.help", args=["sqlite3"])` with the current database name. With that connection as db and the second query as sql, pass the value separately.

```python
try:
    rows = list(db.execute(sql, {"symbol": "Callee"}))
except sqlite3.PartialResultError:
    print("Incomplete evidence")
else:
    for row in rows:
        print(*row, sep="|")
```

A partial result requires checking the source before reporting totals.
{% endif %}
Count distinct site IDs, including separate calls on one line. For another hop, match the next callee ID to the first caller ID. A returned value of 1 includes implicit returns. Use result_use = 'return' for an explicit return and treat NULL as unknown. Check unresolved calls, coverage, diagnostics and cited source before claiming completeness. A limit can hide more sites.
