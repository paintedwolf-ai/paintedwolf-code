# Host records

The host keeps the facts of a session: messages, observations, source changes, workers, reviews, scans, processes and costs. An agent needs them in combinations that no fixed set of tools can foresee, and an answer it reads must not look more certain than the record behind it. Records are therefore relations, and an agent reads them with SQL.

## Model

Every session has a reserved database, `records.db`, beside the databases of its folders. Its relations are the session's own records. A record that belongs to one folder, such as its changes, its Git history and its scans, is a relation of that folder's database. Statements can attach one to the other and join them.

Neither holds the records. A relation is a view that the subsystem owning the facts answers when a statement reads it. There is nothing to refresh, repair or migrate, and a statement never sees more than its owner would give through any other surface. `records.db` takes rows only where its catalog names an operation, such as starting a worker or keeping the plan. The subsystem that owns the facts applies them with its own rules when the statement's transaction commits. A folder's database can be written, but its record relations cannot.

Relations are declared in one catalog, [`record-relations.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/record-relations.yaml), and their columns in the product schema, [`schema.sql`](../lycaon/internal/howl/schema/schema.sql). A declaration names the owner, the kind of record, the columns that can hold text the host did not write, the columns that identify and carry evidence, and what an answer may lack. The Go row types are generated from it, so a relation cannot exist without these answers.

## Who reads what

One decision covers every program that reads records: `sqlite3`, Python and recorded versions of files. It is taken from the tool profile and the reader's place in the session.

- **The kind decides whether a relation can be read.** A tool profile can withhold a kind. If the host cannot read the profile, it withholds every kind.
- **Workers need `coordination` on both sides.** The profiles of the coordinator and the worker must include it to start, instruct or continue a worker. If one of them narrows during a round, the worker reads its coordination until the round ends, and the coordinator until the work is delivered.
- **The reader's place decides the rows.** A worker reads its own rounds, reports and paths, and what workers share. A coordinator reads its whole chat. Only a coordinator may ask for more, and only of `observations`: with `scope` it can read those of the whole project or of every project. Nobody else reads another chat's records.
- **Files decide the rest.** A row about a path that the profile may not read is left out before SQL sees it, so a count, a join or a view reveals no more than a list.

A relation is recognized by the database that serves it, never by its name. A person's table that happens to be called `messages` is an ordinary table.

## An answer says what it lacks

An empty answer means that there is nothing. When an answer lacks something, the statement ends with status 3, and the `coverage` relation of `records.db` holds every gap reported in the invocation, not only the statement before it. The reasons are a closed set in [`completeness.go`](../lycaon/internal/recordrelations/completeness.go), and each relation can report only those its declaration allows.

The distinction is between a gap and a refusal. A gap accompanies the rows that could be read: a command is still running, a file has no recorded history, a scan ended without a result, detail is no longer kept, rows are hidden from the reader, or the work limit was reached. A refusal has no rows, because any answer would be about something else: an unknown version of a file is never replaced by another version, and a scan that has not finished is not answered with an empty list of findings when the statement names it.

A hidden row is reported as withheld, never as which row or how many. A scan that a statement reaches through a join or a subquery was not named, so one without a result is a gap. A statement about a folder's findings rests on one rule: every scanner that a scan pass owes the folder, and the folder itself, has a result that covers it, or there is a gap. A scanner that still runs or waits for its turn is `settling`. One that failed, was canceled or never began is `not_completed`, until a later scan covers what it should have covered; a scan of one file never replaces a scan of the folder, and a scan that a later pass takes over counts from that pass. A scan that was replaced by an equal one owes nothing itself; the replacement answers for it. A join that reaches only the replaced scan is therefore empty without a gap once the replacement has its result; `replacement_scan_id` in `scan_runs` names the scan to ask. A scanner that is no longer selected for the folder owes nothing. The accounting of a workflow run is about the passes that its scans belong to, also a later pass that took one of them over: a scanner without a result in these passes, or a failed scan of the run outside every pass, such as that of a landed change, stays a gap there, even when another pass has covered the folder since. A folder that was never scanned as a whole is `not_started`. The rule holds for counts per pass as well.

A dependency finding keeps its scanned package. Only a lock file with the same bytes in the current project view can connect it to the names the project imports. Each locked source has its own dependencies. A missing package or snapshot leaves the other findings usable.

A NULL is a statement too. An unknown author is NULL and not a guess. So is the folder of a path that a worker holds or worked on when the host cannot tell it: the task is no longer recorded, its folder is no longer in the project, or the path lies in no folder of the project. A plain path whose task or folder is no longer recorded is shown to everyone who may read the relation, because nothing says that it is out of reach. A path that lies in no folder of the project is withheld from a reader limited to some folders. A path that a review took from a scan is in the scan's folder and shown only to a reader who may read the file. Where a relation lists the lines of a file, the lines without a recorded author are rows too, with the author `unknown`: they were written before the history began, or a change from outside the app replaced them. A removed line has no author, because the version compared does not contain it. Only a binary or empty file has no lines; text whose encoding the host cannot decode is a gap. A last line that only gained or lost its newline appears as removed and added with the same text.

## An answer says what it changed

A statement that matches no row is not an error in SQL, so a misspelled name would pass for work done. When the rows of a command are applied, its answer counts for each relation the rows that changed and those that already held the values, and it names each statement that matched none, with a query for the rows that exist. Every writable relation reports this from the one place where a commit's result is told.

## Command records

Join `process_details.id` to `output.task_id` by the session’s job handle. Each statement reads the command records from one database snapshot. A later statement can see a newly finished job. For a shell job, `exit_code` is the status returned by `wait`. Only an observed signal belongs in `signal`. A stop with no known requester is recorded as `stopped`.

Within an output epoch, `seq` orders chunks across jobs. Each job’s byte offsets refer to its original stream even when screening changes the displayed length. Output still awaiting screening can appear on a later read. An earlier chunk that the host has discarded leaves a gap when the read asks for it.

## Evidence and trust

A row that reaches the model unchanged, with the columns that identify it, counts as having been read, as the same record does through a tool. An aggregate, a view, a cut value or a changed one does not. The host then offers the query that would.

Output is marked as untrusted when a statement reads a declared column whose row holds text that the host did not write.

## Workers and messages

Every row that a statement writes is judged before any row of its commit takes effect, in one order: the reach of the session, the rules of the posture, the workflow and the project, what the service checks when it prepares the row, and then the approval rules, which may ask the person. After an answer all of it is judged again. The rules know a row by the lasting name of its operation, by the facts that the operation declares (it starts a worker, proposes a workflow, changes files) and by the row's own columns. An operation that declares no facts does not load, and a row that the rules cannot be asked about is not written.

`INSERT INTO workers` starts a worker, and an update that sets `stop` stops one. The rows and the worker tools use one service with the same rules, and a session writes the rows only where its profile has the tool that does the same ([Authorization](authorization.md#approval-pipeline)). A worker, its job and its first round are one transaction, and a commit with several rows starts all of its workers or none.

A worker's message is read once a model request that carried its whole body was answered. The host places outstanding messages in the next request, and a query of `worker_rounds` counts for the rows that kept their identity and body through every pipe and limit. A cut message stays outstanding, and the output offers the command that reads it alone. A message withheld by secret screening is blocked until a later whole read. Waiting on `worker_rounds` or watching it never reads a message.

## Cost

A relation reads only the columns and, where the order allows it, only the first rows that a statement asks for. Counting changes therefore loads no text, and the newest commits do not cost the whole history. Some answers need every file: `source_lines` without a path reads the saved text of each file in the folder, except that a `LIMIT` in path order, without another condition, stops it early. Every read is charged to the command's work and memory limits.
