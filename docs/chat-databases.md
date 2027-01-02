# Chat databases

A chat database lets an agent question a project with SQL and keep what it finds. Each chat has one for every attached folder it can read. It joins two kinds of table:

- **Project tables** describe the folder's code. The host computes them from the current files when a statement reads them, so they are never stored and never stale.
- **Saved tables** hold working notes the agent selected, classified or computed. They belong to the chat and cannot be rebuilt.

**See also:** [Projects](projects.md) · [Tools](tools.md) · [Search](search.md) · [SQL persistence](sql-persistence.md) · [Compatibility](compatibility.md#chat-databases) · [Security](security.md#filesystem)

**Machine truth:** `lycaon/internal/howl` (project tables in `schema/schema.sql`) · `lycaon/internal/project/database_*.go` (names) · `lycaon/internal/session/scope/databases.go` (views)

## Reaching a database

`$db` names the chat's databases in command programs and in Python's `os.environ`. A folder's database is its label plus `.db`:

```bash
sqlite3 "$db/api.db" "SELECT path, line FROM calls WHERE callee = 'parse'"
```

```python
import os, sqlite3
from pathlib import Path

with sqlite3.connect(Path(os.environ["db"]) / "api.db") as db:
    rows = db.execute("SELECT name, path FROM definitions").fetchall()
```

If a folder already uses the name `db`, the chat gets `$db_2` or the next free name. Labels are encoded where a file name could not hold them, so an agent uses the spelling its folder list gives.

`$db` is an address the host resolves, not a folder on the device. `sqlite3` on such an address runs in the host; no installed client opens the file. For an ordinary database file on the device, `sqlite3` is the installed client, under the usual command approvals. `ATTACH` joins another folder's database for reading.

## Project tables

| Subject | What a query can ask |
|---|---|
| Files and symbols | files, definitions, references, imports, syntax nodes |
| Calls | resolved calls, arguments and returned values; calls without one proven target are listed separately with their candidates |
| History | how the current code differs from the last commit: changed definitions, and the calls that commit held |
| Trust in the answer | what each language supports, which files were covered, and why something is missing |

The tables show what the caller's file tools show: its own worktree or worker branch, unsaved editor text, and only files inside its read scope. Ignored files and dotfiles are left out. Language support follows the [supported languages](supported-languages.md).

## Who can read and save

| Caller | Access |
|---|---|
| The chat's agent | Reads, and saves when its tool profile allows changes |
| A worker | The same, in databases of its own; it does not see its parent's saved tables, nor the parent the worker's |
| Ask mode | Reads project tables and saved tables; saves nothing |
| Python | Uses the same permissions as its chat or worker. Temporary tables last for one connection |

A [protected folder](projects.md#protected-paths-in-attached-folders) has no database.

A saved file belongs to one view of a folder: the chat or the worker's job, its worktree, its tool profile and its read scope. A different view opens a different database, so changing permissions never exposes rows gathered under wider ones. A worker keeps its view while a command or a question waits; an attempt that is lost and retried starts a new one. Each saved table also records the folders it was read from, and is readable only while the caller can still read all of them.

A watch follows the same database, view definition, table keys and columns it reads, so rebuilding a table in the same form or adding an unused column leaves it running.

A writable command can create, change and remove saved rows. SQLite commits a standalone statement as one transaction. If input ends with unsaved changes, the command reports a stop and rolls them back. Earlier commits stand. Each commit stores its receipt in the same transaction, so replay of the same operation cannot repeat the write.

## What a Python program saves

A Python program works on private copies of the chat databases. A commit keeps the change in the copy. An open transaction rolls back when the connection closes. Only a clean exit allows publication.

The host checks the databases the program used and reviews the file changes together. Before saving anything it holds the database writers, seals the new images and records the decision in the main store. A refusal before that decision saves nothing. After it, the host replaces each database and then applies the file changes. A reader can see one replacement before another.

After a stop, the host resumes unfinished work at startup and before the next program in that chat. If a target has changed in the meantime, the host leaves it alone and reports which changes could not be made.

## Names across folder changes

A name an agent has used must never come to mean another folder. Names therefore follow the folder's identity, not its path or label.

- **Rename:** the database takes the new label and keeps its saved tables. The old name stops working and is never given to another folder in that chat.
- **Draft promotion:** the draft folder keeps its identity, so `Draft.db` becomes the database of the chosen folder with its saved tables. Databases are unavailable while promotion runs.
- **Detach:** the database becomes unavailable. A folder attached again is a new folder with an empty database and another name.

The name history commits in the same transaction as the folder change. If it cannot be read back, that chat's databases stay unavailable rather than guess which folder a name meant.

## Files, clearing and recovery

Databases live in the app's own data directory under `session-databases`, one folder per chat. Reading creates no file; the first saved change does. No agent path, mount or link reaches them.

Clearing session scratch removes the saved databases of idle chats. Deleting a chat removes its databases. A chat with work in progress keeps its files when scratch is cleared.

A stopped engine can leave a half-finished change behind. SQLite's lock tells it from a change that is still being saved: a live writer means busy, and a leftover change is rolled back when the host next opens the database, even for a read.

A [backup](sql-persistence.md#backup-and-recovery) holds a consistent copy of every chat's database folder. A restore brings the folders back together with the chats and the names that belong to them.

## Changing the layout

A database is recognised by the tables that hold its data: the host's private records and the chat's saved tables. The relations and views the host also declares there hold no data. They never decide whether a database opens; the next writable open brings them up to date.

- **A layout change after a release ships its upgrade step in the same change.** A writable open runs it in one transaction. An unknown layout is refused without mutation.
- **A new host relation name needs a check for released databases too,** because a user's table may already have that name.

How released files are kept readable is in [Compatibility](compatibility.md#chat-databases).

## Limits

Storage limits apply to each database and to the chat as a whole. Statements and calls also have time, memory and output limits. A change that exceeds a limit rolls back while earlier commits stand.

When a read is incomplete, `sqlite3` exits with status 3. In Python, incomplete source analysis raises `sqlite3.PartialResultError`. If a record source may be missing rows, Python returns the rows it found, sets `cursor.incomplete` and issues `sqlite3.PartialResultWarning`. A missing row then proves nothing. `coverage` and `diagnostics` name the gaps, and reading one directory with `path LIKE 'dir/%'` needs less analysis. A table saved from an incomplete read stays marked partial.

## Invariants

- Project tables are computed from current files; only saved tables are stored.
- A database name never moves to another folder.
- Only a writable command can change saved rows.
- SQL never writes a project file.
- An incomplete answer is never presented as a complete one.
- Saved tables are never treated as a cache.
