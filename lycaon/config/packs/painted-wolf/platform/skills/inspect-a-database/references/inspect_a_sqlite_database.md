# Inspect a SQLite database

The skill's rules for every engine apply. This page adds what differs for a SQLite file on the device, whose client id is `sqlite`.

SQLite is not a server — it is a **file the application uses**, usually while still running. That changes the discipline: the risk is not a bad query, it is disturbing live state on disk.

## Workflow

1. Open the file with the client's `-readonly` option and a read-only URI such as `file:path/to.db?mode=ro`. This protects database contents, but shared reader locks can delay writer commits in rollback-journal mode.
2. Identify what you are looking at before querying. `.dbinfo` reports file-header and page details; use `PRAGMA encoding;` and `PRAGMA journal_mode;` for the corresponding settings rather than inferring them from a label.
3. **If the file is WAL-mode and an app is running, the `-wal` and `-shm` siblings are part of the database.** Copying or moving the `.db` alone gives you a stale, possibly inconsistent snapshot. Read in place, or take a proper snapshot (below).
4. Map the schema with `.tables`, `.schema <table>`, `PRAGMA table_info(<table>)`, `PRAGMA index_list(<table>)` and `PRAGMA foreign_key_list(<table>)`.
5. Use `EXPLAIN QUERY PLAN` to see index usage. It does not execute the statement.
6. When you need a stable copy — for a slow analysis, or to work without touching the live file — take a snapshot: `VACUUM INTO 'snapshot.db'` from a read-only handle, or `.backup`. Both are consistent across WAL. Then analyse the snapshot freely.

## Do not disturb the application

- **Never `VACUUM` an application's live database.** It rewrites the whole file and takes an exclusive lock; a running app will block or error, and on a large file it takes a long time. Use the snapshot in step 6 instead.
- **Never delete or truncate a `-wal` file** to "clean up". The WAL holds committed transactions not yet in the main file; removing it discards them.
- Do not change `journal_mode`, `synchronous`, or other durability pragmas on an application-managed file. These are application decisions and they persist in the file.
- If a write is genuinely requested, confirm the process using the file is stopped first. SQLite's locking will otherwise either block you or return `SQLITE_BUSY`, and a partially applied change to app state is worse than no change.

## Boundaries

- Wrap a requested write in `BEGIN; … COMMIT;`. SQLite DDL is transactional, so a rollback undoes a schema change.
- `SQLITE_BUSY` or `database is locked` means another process holds it. Report that rather than retrying in a loop or forcing the lock.
- If the file is not a database, `sqlite3` will report "file is not a database" — that usually means an encrypted store or the wrong path, not a corrupt file. Report it rather than guessing.
