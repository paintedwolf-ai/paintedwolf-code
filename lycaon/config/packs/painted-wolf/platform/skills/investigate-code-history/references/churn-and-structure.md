# Compare change history with today's code

{% if can_run.sqlite3 and can_git_read %}The folder's database under Workspace folders holds its commits and the definitions and calls of its current files. Run each query with `sqlite3 -readonly` on that database.

## Often changed and often called

```sql
WITH churn AS MATERIALIZED (
  SELECT path, count(DISTINCT sha) AS commits FROM main.git_commit_files
  WHERE sha NOT IN (SELECT sha FROM main.git_commits WHERE parent_count > 1)
  GROUP BY path
)
SELECT h.path, h.commits, d.qualified_name, count(c.site_id) AS calls
FROM churn h
JOIN main.definitions d ON d.path = h.path AND d.kind = 'function'
LEFT JOIN main.calls c ON c.callee_id = d.id
GROUP BY d.id
ORDER BY h.commits DESC, calls DESC, 1, 3
LIMIT 40;
```

The commits are matched to today's code by path only. That is a correlation: an earlier commit can have changed another definition, or another file that had this path. Say "this file changed in N commits", not "this function changed N times".

Merges are left out because they repeat the changes of the commits they bring in. A folder without a repository gives no rows. Calls with no single proven target are in `unresolved_calls`, so `calls` is a lower bound. If the history is too long, the query stops at a resource limit; add `AND path = '<file>'` to the churn part.

## Across a rename

Commits before a rename are stored under the old path. Only a rename that Git recorded connects the two:

```sql
SELECT sha, old_path, path FROM main.git_commit_files WHERE status = 'R' ORDER BY path, sha;
```

Call it the same function only when its definition is in both versions: compare `git show <sha>^:./<old_path>` with `git show <sha>:./<path>`. Without that row, two paths with similar code are separate files. With it, but without the definition in both, only the file continued.
{% else %}This reader cannot query the folder's commits in its database. {% if can_git_read %}Count changes with `git log --oneline -- <path>`, and search for the callers of the definitions you name.{% else %}Report the comparison as not made.{% endif %}
{% endif %}
