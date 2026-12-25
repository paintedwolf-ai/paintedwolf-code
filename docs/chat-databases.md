# Chat databases

A chat database lets an agent question a project with SQL and keep what it finds. Each chat has one for every attached folder it can read. It joins two kinds of table:

- **Project tables** describe the folder's code. The host computes them from the current files when a statement reads them, so they are never stored and never stale.
- **Saved tables** hold an investigation: rows the agent selected, classified or computed. Nothing can rebuild them, so they are treated as the person's work.

**See also:** [Projects](projects.md) · [Tools](tools.md) · [Search](search.md) · [SQL persistence](sql-persistence.md) · [Compatibility](compatibility.md#chat-databases) · [Security](security.md#filesystem)

**Machine truth:** `lycaon/internal/howl` (project tables in `schema/schema.sql`) · `lycaon/internal/project/database_*.go` (names) · `lycaon/internal/session/scope/databases.go` (views) · `lycaon-den/src/components/databases`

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
| Python | The same as the chat or worker that runs it. Changes take effect together when the program ends cleanly |

A [protected folder](projects.md#protected-paths-in-attached-folders) has no database.

A saved file belongs to one view of a folder: the chat or worker attempt, its worktree, its tool profile and its read scope. A different view opens a different database, so changing permissions never exposes rows gathered under wider ones. Each saved table also records the folders it was read from, and is readable only while the caller can still read all of them.

## Reviewing a change

**Changes to saved rows.** Creating tables and inserting rows needs no database review, from `sqlite3` or from Python. A statement that could change or remove existing rows stops and appears under **Database reviews** in Files with the affected tables and row counts. The person authorizes one retry of exactly those statements against exactly that state. Nothing waits with a transaction open, and a restart drops the authorization.

**Source changes are proposals.** A statement can request a rename or redirect calls to another definition. It changes no file. The host prepares a diff from a complete reading of the folder, and the person reviews and applies it while the chat is idle. Applying derives the diff again and refuses if the source has moved. Files are written through the ordinary source door with a checkpoint, so a rewind covers them. If an interruption leaves the outcome unclear, **Check file history** settles it from the recorded file operations and repeats nothing.

Both reviews exist only in the parent chat, so a worker that wants to replace a table saves a new one.

## What a Python program saves

A Python program can change several databases and files. Nothing is saved until the program has ended and every change has been reviewed and compared with what is there now. The host then holds the writers of those databases, seals a finished copy of each next to it, and records in the main store that the change goes through. A refusal before that record saves nothing. After it the change only goes forward: each database is replaced by its sealed copy, then each file change is made and marked. For a moment a reader can see one database saved and the next not yet.

What cannot be carried out any more, such as a change to a file that another program changed in between, is left out and named in the answer. An engine that stops leaves the rest of the record, which is finished at the next start and before one of its databases is opened or another program runs in that chat. The write that finishes a file change, or ends the settlement, clears the content kept for it.

Deleting the chat lets a running settlement finish and stops one that an earlier engine left behind. Files do not change because a chat was deleted, and changes already made stay in the file history.

## Names across folder changes

A name an agent has used must never come to mean another folder. Names therefore follow the folder's identity, not its path or label.

- **Rename:** the database takes the new label and keeps its saved tables. The old name stops working and is never given to another folder in that chat.
- **Draft promotion:** the draft folder keeps its identity, so `Draft.db` becomes the database of the chosen folder with its saved tables. Databases are unavailable while promotion runs.
- **Detach:** the database becomes unavailable. A folder attached again is a new folder with an empty database and another name.

The name history commits in the same transaction as the folder change. If it cannot be read back, that chat's databases stay unavailable rather than guess which folder a name meant.

## Copying a worker's investigation

A worker's result does not carry its tables along. In the **Databases** panel the person chooses one table: from a finished worker into the chat, or from the chat to a running worker. The copy always creates a new table, takes its indexes with it and keeps the record of its sources, including whether they were complete. It is refused if either database or the worker's assignment changed since the person looked.

## Files, clearing and recovery

Databases live in the app's own data directory under `session-databases`, one folder per chat. Reading creates no file; the first saved change does. No agent path, mount or link reaches them.

| Action | Result |
|---|---|
| Export | One table as an ordinary SQLite file that any SQLite client opens |
| Import | A new table from an unaltered file that the same view of the chat exported; it never replaces a table |
| Recovery | Every table whose saved rows the last authorized destructive change removed or replaced, as it was before it and under the name it had, replacing anything saved in it since. Other tables made since stay |
| Clear in Settings | Deletes the saved investigations of every chat that is not running |
| Delete the chat | Deletes its databases |

A stopped engine can leave a half-finished change behind. SQLite's lock tells it from a change that is still being saved: a live writer means busy, and a leftover change is rolled back when the host next opens the database, even for a read.

Export, import and recovery show what they will do first and apply only to the state that was shown. When the answer to an approved import, recovery or copy of a worker's table is lost, the person can ask for its receipt until the app window closes, also after a reconnect to the same host. A receipt check can be made only while the chat may save; in Ask mode the row says how the request stands. While the change is still being saved, a check says so and settles nothing. Nobody on another host, in another chat or as another person sees the request.

Saved investigations are a storage group of their own in Settings. The group is marked as one that cannot be rebuilt, and the confirmation says so before anything is deleted.

A [backup](sql-persistence.md#backup-and-recovery) holds a consistent copy of every chat's database folder. A restore brings the folders back together with the chats and the names that belong to them.

## Changing the layout

A database is recognised by the tables that hold its data: the host's private records and the edit request tables. The relations and views the host also declares there hold no data. They never decide whether a database opens; the next writable open brings them up to date.

- **A layout change after a release ships its upgrade step in the same change.** A writable open runs it in one transaction. An unknown layout is refused without mutation.
- **A new host relation name needs a check for released databases too,** because a user's table may already have that name.
- **An exported table is an ordinary SQLite file with an encrypted description after the image.** Only the chat that exported it can import it. A change to that format takes a new format name and keeps the reader of the released one.

How released files are kept readable is in [Compatibility](compatibility.md#chat-databases).

## Limits

Size is bounded for each database, for all databases of a chat, and for an exported table; time, memory and output are bounded for each statement or call. A change that does not fit is rolled back, and changes committed before it in the same call remain.

Each database has room for a limited number of source proposals. Decided proposals make room for new ones; one that a person can still decide does not. A proposal belongs to its database: it stays in its state in every stage and mode of the chat, and whether this chat and this person may act on it is asked when it is shown and again when it is decided. When none can make room, a new request stops and says that the review list is full.

A request whose source could not be read, because it was busy, unreadable or over a limit, waits and is prepared by a later command. The person can cancel it while it waits. A request whose source was read and does not allow the change is refused with the reason.

A read that cannot cover everything still returns the rows it proved, and says it is incomplete: `sqlite3` exits with status 3, and Python raises `sqlite3.PartialResultError`. A missing row then proves nothing; `coverage` and `diagnostics` name the gaps, and reading one directory with `path LIKE 'dir/%'` needs less analysis. A table saved from an incomplete read stays marked partial.

## Invariants

- Project tables are computed from current files; only saved tables are stored.
- A database name never moves to another folder.
- Existing rows are changed or removed only after a person authorizes that exact change.
- SQL never writes a project file; an applied proposal does, through the source door.
- An incomplete answer is never presented as a complete one.
- Saved tables are never treated as a cache.
