# Where one project uses what another one exports

{% if can_run.sqlite3 %}Both projects must be under Workspace folders. Open the database of the project that calls with `sqlite3 -readonly`, attach the other one with `ATTACH '<path of its database>' AS peer`, and run:

```sql
SELECT c.path, c.line, r.version AS required, r.local_path, p.version AS declared, e.name, e.path, e.line
FROM main.unresolved_calls c
JOIN main.imports i ON i.path = c.path
JOIN main.packages r ON r.id = i.package_id
JOIN peer.packages p ON p.role = 'declares' AND p.ecosystem = r.ecosystem AND p.name = r.name
JOIN peer.exports e ON e.package_id = p.id AND e.module = i.module AND e.name = c.member
WHERE i.id = c.import_id OR (i.local_name IS NULL AND c.qualifier = e.package_name);
```

Each row is a call in the first project and the definition it names in the second. `required` is what the caller asks for and `declared` is what the open source says. When they differ, or `declared` is empty, the caller can run with another version than the source you see: say so. `local_path` is set when the caller takes the package from a folder on this computer.

For uses that are not calls, such as a type or a constant, join the import itself with `e.name = i.name` in place of `unresolved_calls`.

No rows does not prove that the projects are unrelated. Check that `peer.packages` declares the name the caller requires, and that `peer.exports` lists the member. A package whose entry points are built files can export nothing until it is built.
{% else %}This reader cannot query the folders' databases. Compare the package name in one project's manifest with the requirements of the other, then search for its imports.{% endif %}
