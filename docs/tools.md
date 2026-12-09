# Tools

Tools are structured capabilities published with argument schema, execution policy, a subsystem owner, lifecycle, and evidence behavior. The model proposes calls; the host validates them, and the selected owner states the outcome of an admitted execution.

**See also:** [Architecture](architecture.md#subsystem-owners) · [Adding a tool](adding-tools.md) · [Coordination](coordination.md) · [Grounding](grounding.md) · [Security](security.md) · [Authorization](authorization.md)

**Machine truth:** native manifest `native-tools.yaml`, per-tool `schemas/`, `profiles/`, and `tool-presentation.yaml` under `lycaon/config/packs/painted-wolf/platform/tools/` · non-native catalog allowlist `lycaon-tools.yaml` beside them · generated invocation contracts in `internal/toolcontract`

---

## Command operations and structured tools

`command` is the single model entry point for filesystem work, source inspection,
search, structural edits, repository surveys, summarization, Git operations, and
process inspection or signals. Its native forms use the existing operation
implementations, admission, source observations, mutation receipts, and recovery.
An operation identity in a receipt is not a callable tool name.

Structured tools manage capabilities with a distinct host lifecycle: worker and
workflow coordination, overlays, source history and restoration, user decisions,
managed secrets, browser and terminal sessions, retained command results, and
verification of the selected project check. They remain discoverable on the
surfaces that permit them. `verify` retains its selected-command enforcement and
terminal verdict; ordinary scoped checks use `command(verification=true)`.

Tool catalogs, exact-name discovery, standing surfaces, and training exports use
the same callable roster. Native operation schemas describe execution contracts;
they do not introduce additional tool choices. Retired public tool names name
`command` as their successor and retain their recorded historical meanings.

## Path addressing

Every path-taking tool resolves and displays paths through one addressing rule,
keyed to the session's attached roots. The model-facing grammar:

- **Bare relative paths** (`src/main.go`) and an empty `cwd` resolve in the
  **session folder** — the attached root the session currently addresses
  unqualified paths against.
- **`$<name>/relative/path`** in command programs, `cwd`, and `python` `script`
  addresses any attached folder (plus `$scratch` and `$output`) using the
  folder's stored shell variable name. Each attached or draft folder receives a
  stable, lowercase variable name derived from its label at attach or rename;
  the outside namespace receives none.
- **`@<label>/relative/path`** addresses any attached folder in callable-tool
  path fields, `cwd` fields, citations, and worker results. Every root carries
  a label — draft projects label their scratch root `Draft`, and single-root
  projects still carry a mandatory label — so the grammar is uniform across
  layouts.
- **`.` or an empty path in discovery operations** (`find`, `grep`, `ls` in
  `command`, `survey_repo`) walks the standing workspace scope. Use a specific
  `"$<name>/<path>"` in command programs (or `@label/<path>` in callable-tool
  fields) to request an exact protected operation.
- **`$scratch/<path>`** (`@scratch/<path>` in callable-tool fields) addresses
  the session's temporary scratch directory and **`$output/<path>`**
  (`@output/<path>` in callable-tool fields) addresses retained command/tool
  output spills. These virtual names are host-owned; no attached root may carry
  their labels or variable names.
- **Absolute paths are accepted on input** and canonicalize to display form in
  tool receipts — bare off the session folder, `@label/rel` off any other
  attached root. Prompts never print host absolute paths.

The prompt partials teach the same rule
([`workspace-roots.md`](../lycaon/config/packs/painted-wolf/platform/shared/partials/workspace-roots.md)
lists attached folders by `$<variable>` with their label in words, marks the
active ordinary working folder as `(session folder)`, and lists `$scratch`), and
[Compatibility](compatibility.md#agent-public-vocabulary)
records the grammar as agent-public vocabulary. Git operations are the one
deliberate exception: their pathspecs stay repository-relative on the session
folder rather than root-labelled, because they name Git revisions and index
entries ([Git](git.md)).

## Portable command language version 1

The versioned catalog defines the program language and native utility contracts.
Programs dispatch through host-owned operations; the catalog grants no execution
authority and provides no shell fallback.

Machine sources live in
[`command-language-v1/`](../lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/).
[`language.json`](../lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/language.json)
defines the syntax/expansion subset, source coordinates, numeric limits and units,
status/publication rules, representation, retained output and compact schema copy.
Each utility family defines argv grammar, option spelling/arity/value role,
effect modes, platform capabilities, status, encoding, examples and existing
implementation/test references. The stock disposition inventory covers the live
manifest and its domain operations.

`./task codegen:tool-command-equivalence` compiles the same catalog into
`toolcontract.LanguageV1`; its existing `:check` target detects drift.
`CommandHelp` derives option help from these facts rather than maintaining a
second executor/prompt option map. The parser consumes typed facts, and dispatch
binds executable operations through existing subsystem contracts. Pure catalog
facts carry no grant or execution authority.

The catalog freezes both GNU and BSD `sed -i` without backups, GNU `stat -c`
and BSD `stat -f` formats, and Base64 `-d`/`-D` decoding. Empty xargs launches
nothing; `wc -l` counts LF bytes. Ripgrep's conflicting short options retain
ripgrep roles rather than copying grep aliases. PCRE-compatible grammar is an
explicit bounded contract enforced by the native regex engine. File signatures name format-identification evidence,
not archive/database trust.

Native byte streams preserve the file representation, including its encoding,
BOM and newline policy; unsaved text the person has open streams as the bytes a
save would write. Checksums and byte counts cover those bytes; decoded transforms retain explicit source mappings. Exact delivered literal source windows may
qualify conversational edit evidence, while internal execution reads do not.
Diff reuses the existing engine; complete stream bounds are independent from
structured preview and context caps.

`patch` and `git apply` share one hunk applier over parsed unified and Git
diffs: offset search, GNU fuzz for `patch` (`-F`, default 2), exact context
for `git apply`, reversal and Git binary patches (`git apply` only). Both
capture every touched file before the first write and publish each file through
the pinned write door; `patch` publishes files whose hunks applied and reports
failed hunks on stderr and in receipt evidence without writing `.rej` or `.orig`
files, while `git apply` changes nothing unless every section applies.
`git apply --index` and `--cached` change the index through one reviewed Git
operation with `git add`'s session-staging rules, and `--3way` merges from the
preimage blob with Git's merge-file, reporting conflicted paths and index stages.

`git rm` and `git mv` compose recoverable filesystem deletion or movement with
the same Git stage operation. `git rm --cached` changes only the index. Both
commands support dry runs, preserve unrelated staging, and include affected
paths in session staging. Ordinary Git safety checks precede removal; force
does not change host authority. `git rm` removes the directories a removal
leaves empty, each through the same recoverable delete, and keeps the
repository root and the command directory. If index staging fails after a
filesystem change, the result retains the completed effect and its source
recovery. A following `git commit` builds its tree in a private index seeded
from `HEAD`, so staged deletions, both sides of a rename and the selected
paths are committed while unrelated staged work stays staged.

`git grep` searches a revision's tree, the index or the tracked working tree
with the same native regex engines as `grep` (basic by default, `-E`, `-F`,
`-P`) and prints Git's `REV:PATH:LINE` layout with paths relative to the
command directory. `git describe`, `git reflog`, `git shortlog`, `git ls-tree`,
`git cat-file`, `git show-ref` and `git for-each-ref` run through the Git
owner's read door with their catalogued options; `git shortlog` without a
revision summarizes `HEAD`. Batch object reads, reflog maintenance and
signature format atoms are refused.

A worker branch is a copy without Git metadata. A read there reports Git's fatal
and status 128 as on any tree, so shell probes work, and the `command` call then
carries the `GIT_NO_REPOSITORY_ON_WRITE_LEG` warning, whose copy names the
overview and session diff of `source_history` to a profile that holds it.
`external -- git …` is unaffected.

`git bisect` runs natively on the Git owner. Sessions live in the repository's
`BISECT_*` files and `refs/bisect` refs exactly as Git keeps them, so a user's
own `git bisect` and `git status` see the same session, and every step checks
out through the Git owner's checkout operation. `git bisect start` refuses a
tree with tracked changes with `GIT_BISECT_DIRTY_TREE`; a separate worktree
keeps that tree untouched. `git bisect run` dispatches its check as an ordinary
child of the program: status 0 marks the commit old, 125 skips it, 1 to 127
marks it new, and any other status stops the run. An interrupted run leaves
the session recorded at the commit under test and names the `git bisect reset`
to run. `git bisect visualize` and `view` are limited to `--oneline`, and
`replay` is refused because `git bisect log` is the session record.

Overwrite, append and in-place edits capture revisions before producers,
stage complete output, review exact bytes, then publish each eligible target.
Native grep no-match and diff differences have ordinary status 1 and complete
publishable results. Actual utility errors, unknown external nonzero results,
incomplete input, denied authority, stale revisions and cancellation discard
uncommitted staging. Earlier committed effects remain; programs are not
multi-operation transactions. Host terminal stops cannot be masked by `exit 0`.

Reached native operations freeze the normalized opaque-reference arguments
before capability and policy review. Their separate `operation_arguments_v1`
representation tags every scalar and container, sorts object keys by original
bytes, and explicitly Base64-encodes non-UTF-8 strings and keys. Literal arrays
cannot impersonate tags; numeric tokens retain their exact precision. The
existing semantic grant normalization still removes declared authority-neutral
arguments. Native review has a distinct identity domain; structured tool calls
retain their existing digest and grant contracts. Owners receive the original
frozen values, never a decoded inspection projection or resolved-secret record.

The program frame separately retains the actual submitted `command` model
arguments and real model call ID. Native operation arguments and child execution
IDs cannot stand in for that outer observation. The immutable submitted JSON is
borrowed until the frame closes. Closing denies new admission immediately;
addressed roots and argument reservations remain held until active owner calls
and prepared envelopes release their uses, then the shared facts are cleared.

The golden program and option/limit fixture definitions are normative inputs
for later acceptance suites. Catalog generation, reference probes and unit tests
are distinct from executing native owners, live model qualification and installed
platform evidence. macOS/Linux execution and installed qualification remain
required; Windows-shaped paths and compile results never qualify native Windows.

### Complete syntax units

[`commandsurface.ParseProgram`](../lycaon/internal/commandsurface/program_parse.go)
parses a submitted UTF-8 unit before exposing its typed plan. Original byte
coordinates and a source digest survive quote removal; words retain literals,
quotes, parameters and deferred substitutions. The private parsed tree returns
detached snapshots. Parsing grants no operation capability and invokes no shell,
filesystem operation, expansion or upstream interpreter.

[`commandprogram.LoadSourceUnit`](../lycaon/internal/commandprogram/source_unit.go)
captures an explicitly reached script through the source port. It requires the
owner's exact UTF-8 representation, revision, complete range and byte digest, and
validates the entire captured unit before any of its statements can be dispatched.
A malformed script supplies no proof that earlier parent effects did not occur.
Typed syntax diagnostics carry byte ranges, line/column, expected forms and
resource measurements through the existing rejection/OAR pipeline. They never
guess missing source contents or create executable replacement calls.

Program plans retain functions, loops and substitutions through evaluation.
Verify, terminal and process-launch surfaces use process-stage plans with their
own accepted arguments. Dispatch binds each reached program operation to its
owner rather than flattening the program into a process pipeline.

The syntax adapter charges parser scratch to the enclosing program before each
allocation and meters the selected upstream parser's allocations and recursive
frames. Brace classification and static quote removal share that allocation pool; admission never invokes general
field expansion or its account/environment/glob callbacks. The 8,192-node and
64-edge limits count the completed selected syntax tree before host-plan
allocation; temporary parser wrappers remain scratch. This clarifies the
catalog's former generic “before allocation” wording without changing either
threshold. Host lowering reserves a conservative typed-node, slice-growth,
cloned-text and frame envelope against the same pool before allocating its plan.

Source capture receives an explicit byte ceiling and representation before
materialization. Execution constructs `NewProgramParser` before capture and
admits an initial working chunk; parser growth uses that same incremental
account up to `evaluation_memory_bytes`. Capture and its byte-copy overlap
reserve bounded `program_state_bytes` capacity before materialization. Successful
lowering transfers the captured bytes into the retained plan/snapshot envelope;
closing parser scratch does not release that state.

Execution snapshots use `SnapshotWithMemory` and retain their own leases, including
while the original parsed program is released. `ParseProgram`, `Snapshot` and
`Source` are bounded inspection helpers and do not grant execution authority;
execution callers must retain the applicable leases while values remain reachable.
`ValidatedProgramIdentity` supplies a zero-copy source/catalog identity only while
that validated execution lease remains live. Admission can bind a whole-envelope
progress update to this unit without treating an inspection copy or a caller's
boolean as validation proof; the identity check itself applies no progress.
Local parser tests do not qualify the later command dispatch, native utilities,
publication or installed-platform wiring.

### Command review storage

Native operation review retains exact, domain-tagged canonical inputs. Encoding
writes that representation incrementally; decoding builds admitted result
containers directly, without a second representation tree. The durable format,
raw-byte string identity, sorted keys and numeric spellings remain unchanged.
Transient codec frames follow nesting depth. Retained containers, payloads and
screened projections follow their actual capacities and lifetimes. Secret
screening and execution keep separate values; inspection never becomes execution
authority. Retained input bodies have the invocation store's 8 MiB bound, and
native review node admission covers each option's structured fields and derives
from the catalog's expanded-field ceiling.

### Large JSON query inputs

JSON query input is a pull parser. Streaming mode retains only open container
keys, the current scalar and one delivered event. Ordinary mode admits one
complete value before evaluation; its lease lasts until the next input unless
an aggregate explicitly retains it. Slurp holds those input leases through the
aggregate evaluation and admits its own result container. Scalar size, nesting,
working memory, total throughput and aggregate value size have separate bounds.
Input positions come from the parser cursor rather than a growing copy or index
of the consumed stream. Raw lines retain their record bounds; YAML and explicit
whole-input operations retain their materialization contracts. Query event
parsing preserves object order, numeric spelling, empty containers and closure
events while cancellation and reader failures remain terminal host facts.

### Batched command resources

Batch-producing commands plan child argument bytes and fields against the
remaining program resources and declared parallelism. Explicit item, line and
exact-size constraints retain their command semantics. A resource refusal stops
admission before effects; it never triggers replay of an attempted child.
Input revision membership uses independently admitted fixed-capacity pages so a
large file set does not require a second complete membership table during growth.
Search releases completed pin pages after durable recording. Parallel pin events
retain their leases until ordered reduction or cancellation discards them.

### Complete byte streams

`commandprogram.BytePipe` uses unbuffered `io.Pipe` backpressure and an explicit
ingress byte budget. EOF, producer failure, deliberate consumer closure,
cancellation and budget refusal have separate typed settlement facts. A preview,
receipt, digest or truncation notice is never a pipeline source. Here-document
and native-null inputs use the same exact byte endpoints; typed null sinks count
ingress without opening a platform device or resolving secret references.

Pipes and file redirects receive the exact producer bytes. Secret screening runs
when output is delivered to the model or retained for the transcript and receipts;
it does not rewrite bytes consumed by another stage or published to a file.

`ScreenedPipe` connects the existing capture projection to that byte plane.
Screening reserves actual payload/candidate capacities incrementally against the
caller's aggregate working-memory ledger before allocation. It reuses the
catalog window schedule, exact-value policy and interval rewrite; independent
chunk screening is not equivalent. Managed-value and classification changes
stop complete publication. Raw received hashes and emitted screened hashes stay
separate, and emitted bytes preserve NUL, CRLF and invalid UTF-8 outside declared
redactions. No general transform receives a secret-resolution API.

`tooloutput.RetainScreenedStream` spools only already-screened bytes through the
existing blob store's staging, compression, commit, retention and recovery claims.
The plaintext and compressed staging overlap is admitted against spill quota;
codec scratch is admitted after input EOF, when upstream screening can release
its scratch. Preview and metadata have a separate retained-state lease. A
readable failure prefix remains incomplete. Canceling input closes its source;
copy/compression cancellation refuses a not-yet-committed body. Each live body
reference has its own retention claim, separate from its initiating operation.
Closing a spill releases its display preview and refuses future opens; body/disk
accounting remains until active readers and recovery claims permit physical
collection. `TransferBody` first durably attaches the exact reference, then moves
the same claim and body leases into the existing invocation/output lifecycle.
A failed attachment leaves the wrapper responsible. Preview closure cannot
release a transferred body's quota. Bounded spill reads use one decoder worker,
an8MiB history ceiling and admitted32MiB scratch; complete bodies may exceed
that history size. Generic blob readers retain their existing profile. Callers
keep applicable leases while their references remain reachable. These are
logical capacity reservations, not process RSS.

`StreamSourceMapping` carries only candidate ranges beside exact bytes. Its
capture pin and digest stay unchanged when an exact presentation slice narrows
the separate mapped range. `ProjectStreamMappings` admits and retains that
metadata for explicitly exact slices; unspecified/arbitrary transforms drop it.
Unseen retained bytes and printed source-like text establish no model read base.
A source operation and the existing delivery boundary must still attribute the
actual page before it qualifies as conversational evidence. These stream ports
do not activate the later command-entry integration by themselves.

Native utilities and input redirections read a path the person has open with
unsaved text as that text, pinned at the document's revision; other paths pin
published disk. Git and external programs read the saved file, and the person's
unsaved documents are saved before one starts
([The open document is the file](#the-open-document-is-the-file)). After a reached
operation is admitted, accepted changes authored only by that chat can publish
through separate write admission, current review and the editor save path.
Each preparation write has its own receipt. Read-only profiles read without
publishing drafts. Redirects contribute their mutation effects before
admission; input opening and destination capture happen after accepted-draft
preparation settles. Earlier admitted operations may already have published
when a later operation is refused.

A native operation that changes, moves or removes a path first saves the
person's unsaved text there, or anywhere beneath it, as an autosave would,
naming its call; each contribution keeps its own author. A draft held over a
file that changed outside the document is not saved and refuses with
`COMMAND_REVISION_CONFLICT`, since saving would overwrite that change. External
programs retain ordinary sandbox write roots. Their outside saves merge with accepted and pending typing through the
editor's existing filesystem-replica transition against the saved checkpoint.
The editor's typing stays in the document even when a program changes disk.

Each destination's revision or absence is captured before preparing its change.
A `WriteExecutionPinned` write rechecks the destination in the document owner or
write door and rechecks sources after review. In an open document the change is
anchored in the captured revision, so typing that arrives meanwhile merges as it
does for a conversational edit; review fences the revision it previewed. A file
changed outside its document, or a moved source or disk destination, refuses
with `COMMAND_REVISION_CONFLICT`, without refreshing or rerunning the operation. If an
editor accepts a command's write but cannot save it, that exact write stops with
`COMMAND_PUBLICATION_PENDING`. Its accepted revision and held recovery version
remain in the receipt; later children do not run. There is no dependent-launch
barrier or draft substitution.

Each operation captures its own inputs, so later statements see earlier saved
writes rather than a whole-program snapshot. Internal captures, pipes and
external printed paths grant no editor read basis. Exact source mappings credit
only complete source lines actually delivered to the model, at the matching
saved revision. Omitted, changed or partial-line bytes grant none. A later
structured `edit` or `replace_lines` may change those seen lines; other lines
still require a read. Read scopes stay frozen with both their revision and line
coverage for each model response. The current inline delivery withholds credit
when top-level output writers overlap or pass through nested tees rather than
assigning ambiguous source positions. Optional editor credit reserves bounded
snapshot and encoding capacity before opening the document; if that capacity is
unavailable, output remains delivered and a later edit needs a fresh read.

### Literal content and metadata commands

`internal/tools/native/literal` is the command frontend for cat, head, tail, nl,
wc, ls, stat, du, df, diff, cmp, file, xxd, hexdump, od, strings, the checksum
family, base64 and the outline, summarize and repo-map built-ins. Argv binds
through the catalog binder; each command runs under its catalog operation
identity (`read`, `wc`, `list_dir`, `stat`, `diff`, `summarize`, `survey_repo`)
over the same typed operations as the structured tools. `ExecutionRevisions.CaptureBytes` captures
each file as exact published stream bytes before any output, retaining its
encoding, BOM and newline policy. The pin names that exact representation. An input above the read budget,
or output above the stream ceiling, refuses; nothing is truncated or summarized
in its place.

Formatting follows GNU coreutils and diffutils, with BSD `stat -f` and
`base64 -D`/`-b` beside their GNU forms. The catalog fixes a few
representations itself: wc separates values with one space, `file` answers from
the versioned signature corpus, and `ls -l` prints owner and group names
(decimal ids under `-n` or when the account database has no name) and UTC
long-ISO times after GNU's block total, and bare `stat` prints the catalog's
GNU multi-line default. Ordinary operand failures (missing,
directory, permission) go to stderr with the utility's status and later operands
still run; authority, budget and platform refusals stop with their typed code.
Only diff's and cmp's complete status 1 is a publishable comparison. du walks
through the same bounded held-root directory reads as `ls -R` and refuses a walk
over `traversal_visits` rather than print a short total; df reads statfs through
each bound path, defaulting to the attached folders and session scratch.
Literal windows, strings runs and reversible numbering record exact source
mappings when the output endpoint implements
`commandprogram.SourceMappingRecorder`; notation, encodings and stdin record
none. The command never delivers a conversational read; only exact mapped
output that the delivery owner later delivers can qualify an edit base.

`tree` runs in the search frontend over the same walk as find and rg, so the
read boundary and visit budget apply and `--gitignore` uses the project ignore
owner. `iconv` and `envsubst` run with the text utilities: iconv converts
through `golang.org/x/text/encoding` and stages `-o` like a redirect; envsubst
reads the statement's exported environment, where a managed secret stays its
reference token.

diff `-N` compares an absent file, and under `-r` an absent directory, as
empty; `-x` and `-X` skip directory entries by base-name glob; and
`--strip-trailing-cr` drops CR before each newline. Archives keep every
extraction guard across gzip, bzip2, xz and zstd: tar `--exclude`, `-X` and
`--exclude-vcs` patterns match any run of whole name components and prune
excluded directories before their entries are examined, zip and unzip `-x`
match the whole stored name, and every xz block's dictionary is checked
against a 64 MiB ceiling before decoding.

One date package (`internal/tools/native/datetext`) reads the `date -d`
grammar, renders `+FORMAT`, parses `-j -f` strptime formats and applies `-v`
adjustments. `date`, `touch -d`/`-t` and `find -newerXY` share it and read
times in `TZ` from the program frame, UTC when unset. realpath resolves links
before `..`, canonicalizes under `-e`, the default or `-m`, and projects
`--relative-to`/`--relative-base`; an operand that does not resolve is an
ordinary status-one failure and later operands still run.

Name-only `ls` listings admit directory member names without fetching child metadata. Metadata is read only for selected formatting, sorting, classification or recursion. Hidden-name selection applies before the remaining `traversal_visits` bound, so an oversized listing refuses before allocating its full membership or inspecting its children. Completion logs report listing entries, directories and child metadata reads.

### Search commands

`grep`, `egrep`, `fgrep`, `rg` and `find` bind through the catalog and select
records with `internal/textsearch`, the line-search operation the structured
`grep` tool also scans with. grep's default BRE and `-E` ERE use POSIX
leftmost-longest matching, with GNU back references, `\<`, `\>`, `\b`, `\w` and
`\s` over fixed ASCII classes. `-P` is P01's bounded `pcre-common-v1` grammar
on the bounded backtracking engine; it is never RE2. A construct outside a
dialect refuses with `GREP_REGEX_UNSUPPORTED`, never a reinterpretation. rg's
default dialect is RE2. Each record search is metered against the catalog
regex ceilings. An overrun refuses a single-input search with
`GREP_MATCH_BUDGET`, naming the input, line and record length. A multi-file or
recursive search ends only that input, keeps its earlier output, searches the
rest and exits 2; the `command` call carries `GREP_STOPPED_FILES` naming each
stopped input and line.
Native rg JSON uses stream-backed ripgrep 15 record semantics. Reference checks
use `--no-mmap` because file mapping changes binary records and searched-byte
statistics on some platforms. Input pins and offsets retain the original bytes.

Traversal walks the invocation's held roots in unsigned byte order. Every
listed name counts against `traversal_visits`, and every file read is pinned
through execution revisions before it is searched. grep recursion visits
hidden entries and applies no ignore file. rg skips hidden entries and applies
the project ignore rules unless `-u` or `--hidden` say otherwise. find visits
every entry and follows links only when `-H` or `-L` requests it. All of them skip entries the read
boundary protects. A file holding NUL bytes prints GNU's
`grep: PATH: binary file matches` once on stderr. A complete search without
matches is status 1 and stays publication-eligible. An unreadable input, refusal or limit is status 2 or a
typed stop, never a no-match. `find -exec` dispatches each child through the
evaluator frame as an ordinary program child. `find -delete` removes entries
only through the recoverable removal owner.

Directory membership comes from the shared source catalog after current read
admission. Cold directories prepare bounded observations; repeated commands
reuse complete membership after watcher or directory-stamp validation. Hidden,
ignored, and VCS entries remain eligible. An incomplete namespace, a followed
link, or an external root uses live listing. Each listed name still charges the
command's traversal budget. Native find evaluates name and path predicates
before requesting live metadata; reached metadata predicates, actions, and
printed matches validate the current entry through its held root. Discovery
completion logs distinguish entry metadata reads, directory preparations,
membership reuse, and live listings.

File-backed grep and rg searches use at most eight workers, bounded by the
process CPU allowance. One reducer publishes files in operand and traversal
order, including diagnostics, source mappings and revision pins. Pending work
is limited to twice the worker count; output travels in 64 KiB chunks with a
two-event queue per file, charged to the program's aggregate memory admission.
The bounded buffer pool includes the reducer's current payload and recycles
storage after each write, including mapped records and cancellation cleanup.
The first output record is released promptly. Quiet matches, closed downstream
pipes and cancellation stop pending workers and release their held roots and
memory. Stdin and process substitutions retain sequential stream consumption.
Worker count shrinks when available working capacity cannot fund the transport
window. Reader scratch, record growth, retained context, regex sessions and
transformed output share the program account. Simultaneous work can reach that
aggregate ceiling before a per-file ceiling; it returns a typed resource stop
and releases all workers rather than waiting on its own leases or retrying reads.

Pure literal searches use exact byte matching for ASCII case-insensitive
records without creating a regex session for each line. The compiled matcher
proves literal eligibility once; records outside that proof retain the same
bounded regex engine, including Unicode case folding and malformed-byte offsets.

### Stream queries and format-aware edits

`internal/tools/native/query` runs jq, yq and the jq-edit built-in, each with
the real tool's results.

jq compiles one gojq program per execution through `nativejq.CompileProgram`,
the same compilation the structured jq and jq_edit tools use. The vendored
gojq ([third_party/README.md](../third_party/README.md#jq-engine)) behaves as
jq 1.8: objects keep input key order, unmodified number literals print as
written (`2.0`, `1E+3`), arithmetic is double arithmetic, and runtime errors use
jq's wording and `jq: error (at FILE:LINE)` positions. Statuses are jq's: 5 for
a runtime error in the last input or input that is not JSON, 3 for a compile
error, 2 for an unreadable operand, and `-e`'s 1 and 4. Complete input values
stream through the program in operand order, and the same iterator backs
`input` and `inputs`, so a file is captured and pinned only when the query
reaches it; `--slurpfile` and `--rawfile` files are pinned the same way. `$ENV`
and `env` present the program's exported environment. No module loader or
other file access exists. `query_depth`, `query_outputs`, `query_value_bytes`,
`query_elapsed_ms` and `stream_bytes` refuse rather than truncate. The jq
evaluation clock accumulates time across inputs inside the compiled program,
including its input/output callbacks. Preparing a reached input between program
runs is outside that clock. gojq exposes no instruction counter; cancellation is
cooperative at its existing VM boundaries, not a CPU-time or hard wall-time guarantee.

yq is mikefarah yq v4 on its own library: yq expression syntax, `eval` per
document and `eval-all` over every document, `-p`/`-o` formats, and YAML output
that keeps comments, key order and styles. `-i` evaluates into the first file
and publishes the result at the captured revisions through the pinned write
door. The library's environment, `load` and system operators are disabled, and
evaluations run one at a time because the library keeps process-wide state.
YAML alias expansion and the expression evaluator have no work counter; input
size and `stream_bytes` bound them.

Spellings are not dialect-exclusive. jq also accepts gojq's and jq's newer
forms (`--args`, `--jsonargs`, `$ARGS`, `-f`, `--raw-output0`, `--stream`,
`--yaml-input`, `--yaml-output`), runs `.` without a filter, and reports
command-line errors with jq's message and status 2. A python yq spelling
(`-y`, `-c`, `-s`, `-S`, `--arg` and the rest of jq's options) selects python
yq: the jq program over each file's YAML documents, JSON output unless `-y`,
and `-i` rewriting each file through the write door. Every other yq command
is mikefarah yq; spellings the two share mean the same in both.

A jq redirect re-serializes the document. jq-edit is the format-aware edit for
JSON, YAML and TOML: it runs `nativejq.Edit` over the pinned accepted text and
publishes the result through the pinned write door at its captured destination
revision. A rewrite that would drop comments, tags or literals refuses with
`JQ_EDIT_LOSSY`.

### Platform adapter evidence

`fseffect.Replace` reports whether replacement, directory durability and byte
verification actually occurred, even when a later step fails. Staged byte counts
alone do not prove publication. Source mutation settlement preserves the same
journal and reports committed publication separately from a later completion
error. Ownership changes return an explicit capability and applied result;
unsupported platforms never claim that metadata changed.

Native TCP observations carry exact endpoints, an opaque socket resource identity
and the holder's process incarnation. Fresh inherited-descriptor checks establish
lineage membership. Session pairing additionally requires complete observation
of every relevant holder: inaccessible process/socket tables produce
`ErrObservationIncomplete`, not a partial positive. Wildcard listeners retain
ordinary connection admission. These are observations for mediated admission,
not grants; mediated admission must recheck current identities at each required
boundary.

Portable external launch uses one prepared lifecycle through the existing
`exec.LaunchPlan` boundary for commands, pipelines, PTYs and retained native
process producers. Final sanitized environment, PATH selection, real cwd and
literal argv are captured before helper construction. The helper receives the
selected native executable path and held cwd, and never resolves a prepared
command through PATH a second time. A current invocation path owner may supply
its checked metadata handles; a held handle never grants source-read or execution
authority. Host-managed native producers retain their existing OS authority. Agent command
launches without an explicit scoped path port require their current initiating
execution-authority callback: it revalidates the actual live action, actor/root
identity, confinement and worker branch without consuming once-use permits twice.
This admits execution metadata only and never grants source-read authority.
Explicit strict confinement remains strict when the platform cannot apply it.

Selection captures metadata identity without reading executable contents or
preparsing shebangs. Execution-only files and directories retain their native
permission semantics. Before start and at the actual helper handoff, the initiating
owner rechecks current authority and captured entry/cwd identity. Existing process
or process-tree supervision registers before release. Guard registration only
establishes ownership; group, pipeline and PTY launch sites then require the
captured handoff explicitly. Missing or concurrently released capture refuses. The helper then uses
ordinary native pathname execution with the original literal argv, held cwd and
frozen environment; scripts keep kernel shebang behavior, `$0` and native argument
rules. The absolute metadata selection is separate from the native filename sent
to the kernel: relative slash operands and relative/empty PATH entries preserve
that spelling under captured cwd. Discovery without cwd facts retains its explicit
absolute-only lookup policy. Darwin uses O_EXEC for entry and O_SEARCH for cwd;
Linux uses O_PATH. Native capability availability remains platform qualification. Approved set-user-ID and file-capability behavior is preserved without a
tracer, descriptor pathname or extra no-new-privileges restriction. Existing
confinement still applies its own required restrictions.

These are captured selection and current handoff checks. Native pathname lookup
is not atomic with the final identity check, and mutable executable/interpreter
contents are not immutable historical bytes. A stopped postexec image, credential,
cwd or kernel-expanded argv snapshot is not a universal launch requirement.
Available native process observations remain separate truthful facts, and absent
observations never become successful enforcement claims. Exec transport EOF is
not completed output, effects or recovery proof. Changed identity, current
authority refusal, cancellation and actual native exec failures stop this launch;
none selects another execution mechanism or automatically retries it.

Synchronous and retained asynchronous groups share `ProcessGroup`: native Wait,
tree cleanup and guard release settle once, and Stop ignores a settled invocation.
Both managed browser postures use this lifecycle and the existing executor reaper;
Chromium keeps its own sandbox when no host boundary is selected. Browser URL
readiness stays separate from process admission, and both postures use the reduced
environment. SDK transports retain their own native pipe and Wait lifecycle inside
the prepared start callback; a failed handoff closes their terminal reader after
native settlement.

Complete macOS/Linux managed native fixtures, caller lifecycle regressions and
installed-platform qualification remain required. Component fixtures and native
helper success do not establish a connected command runtime or installed release.

Windows qualification requires actual filesystem replacement while handles are
open, reparse-point and exact-name identity checks, journal/error settlement,
metadata capability results, typed null operands, executable alias resolution
and launcher-stub refusal, literal argv/environment/cwd handoff, owned Job Object
cancellation that preserves unrelated processes, and observed confinement and
network enforcement. Packaging must deliver and verify the required executable,
helper and security prerequisites on the installed target. Cross-compilation,
Unix fixtures and unsupported results do not qualify those capabilities. The
same native macOS/Linux runtime and installed-platform qualification obligations
remain; individual adapter tests do not qualify the complete command evaluator.

## Altitude

The preferred tool is the highest-level capability that completely expresses the action.

| Altitude | Use |
|----------|-----|
| Domain tool | Files, git, scans, search, workflow, delegation, browser, and other host operations |
| Native analysis tool | A bounded first-party read or transformation with structured arguments, rejects, and evidence |
| Confined MCP | An external protocol tool whose complete effect remains inside host confinement and policy |
| `command` | Programs that compose native utilities and confined external processes |

Domain tools expose intent and consequences as fields. `command` expresses programs whose reached statements bind to the same native owners, project boundaries and approval gates. Both forms preserve operation evidence and structured recovery.

### Root-scope guards

Native file tools may change files in attached folders, session scratch, and locations covered by a reviewed grant. Strict also reviews confined writes. A write to another absolute path requires approval at every posture. Paths are normalized, symlink escapes are refused, and write scope is checked at the final mutation boundary. See [filesystem grants](authorization.md#the-filesystem-axis).

Native reads also resolve under the operating system’s temporary, cache, and tool data folders. Protected-path and worker restrictions still apply. Scratch files stay outside project identity, editor presence, and rewind, and show in Files and Review under the chat's `@scratch` location; files in `@scratch/.tmp` do not.

Multi-root calls use explicit root addressing when a relative path is ambiguous. Host-data-relative spill paths are a separate jailed namespace that never exposes the absolute config directory.

Each attached or draft folder is seeded into every `command` program and forked frame as an unexported shell variable (`$name`), alongside `$scratch` and `$output`, holding the caller's resolved directory (a worker with its own branch receives its branch directory). Standard Bash parameter expansion, double quoting (`"$api/go.mod"`, `${api}/x`), and `export name` apply unchanged; child processes do not inherit folder variables unless the program exports them. In `command`, `verify`, and `terminal_open` source, `@` words are plain text and do not expand — arguments, assignment values, redirect targets, `cd`, and native utility operands keep leading `@` literal, except that the retired `v1.0.2` unquoted `@scratch` / `@scratch/<path>` operand form refuses before execution with `COMMAND_SCRATCH_OPERAND_RETIRED` naming `"$scratch"` or `"$scratch"/<path>`. `native_path` still converts an explicit `@` operand, and `@label/<path>`, `@scratch/<path>`, and `@output/<path>` remain valid in structured path fields and `cwd`. Neither conversion nor expansion grants anything; the operation or launch that uses the path checks it, and approval/review surfaces display the resolved path. The `python` tool has no shell, so its process environment receives non-restricted folder variables, `scratch`, and `output` (`os.environ['name']`), while `cwd` and `script` accept a leading `$name` or `$name/...` and `args` reaches `sys.argv` unchanged. If an available folder variable and a managed secret share a name, that name refers to the folder in command source and in the Python environment. Use the explicit secret reference or give the secret a distinct variable name. `SCRATCH_DIR` remains exported, and `TMPDIR`, `TMP` and `TEMP` name scratch's untracked `.tmp` folder for native utilities and processes, where `mktemp` creates; literal `/tmp` names the machine's shared temp folder. `pwd`, `$PWD` and `$OLDPWD` are absolute, and the folder list shows each variable and its label without printing host absolute paths ([paths in command programs](projects.md#paths-in-command-programs)). A path or structured-field label of a folder that was removed, moved or renamed refuses with `ROOT_NOT_ATTACHED` and lists the current folders ([root changes](projects.md#root-changes-during-a-session)). A worker's scratch is its own, so a worker returns findings in its result rather than as a scratch path.

Each chat has a stable 10-character scratch folder name. A longer home directory or custom state root leaves fewer bytes for a program's Unix socket path under `TMPDIR`. The kernel's path buffer has 104 bytes on macOS and 108 on Linux, including the terminating byte.

`@output/<program>.stdout` and `.stderr` address the invoking chat's retained
command output copies in structured path fields. Failed child diagnostics use
`@output/<program>/<execution>.stdout` and `.stderr`; the result provides each
path and whether the retained prefix is complete. Command source does not expand
`@output/...` words; they stay plain text. The host prepares this folder under its own state,
outside writable scratch. These files are views,
not authoritative output: retained screened blobs and their size and SHA-256
identify the bytes. A host `read` repairs a missing or changed view and serves
the retained bytes. Commands read the current file; changed bytes cannot reuse
the original source mappings. Sandboxed commands receive read access through the
standard read-root rules; native writes refuse this read namespace. The command
result and receipt carry an `output_path` for each retained stream. Head and tail
windows keep the start and summary visible, and their notice gives the exact next
line to read with `sed -n`. Source mappings from later reads still refer to the
original delivered file spans. Copies follow the session cleanup lifetime.


Recovery reads and structured queries of retained tool output use the session's spill byte bound (64 MiB by default), including decompression. Ordinary project files keep the 8 MiB read bound (`read`, `summarize`, and `diff`; `grep` searches the leading 8 MiB) and the 64 MiB `jq` input bound. Native edits (`edit`, `replace_lines`, `code_rewrite`, `jq_edit`, `write`, and `restore_version`) have a lower 4 MiB bound, the size that version history and pre-turn checkpoints retain in full: a file or open document above it, or new content that would exceed it, rejects with `EDIT_FILE_TOO_LARGE` before any review or write, so every state a native edit replaces stays restorable. Removal and replacement follow the same promise without the bound: `delete`, `move` onto an existing file, and a `copy`, redirect, or extracted entry overwriting a file above it set the old entry aside in lifecycle recovery first ([Files live](files-live.md)). Portable `command` reads ordinary disk streams without a per-file gather limit; operations that need a whole input use a 32 MiB bound. Buffered stages keep a 64 MiB bound, records have a 4 MiB bound, and streaming throughput has a 1 GiB runaway guard. `grep -T` on nonseekable stdin needs a second pass and uses a quota-admitted anonymous spool bounded to 64 MiB; ordinary file searches stream. Program memory admission is aggregate, so representation conversion and concurrent work can refuse below an individual input ceiling. Editor documents and credential-read fallback retain their own bounded capture rules. The host's resolved path classification selects the bound; a similarly named project directory cannot widen it. Line and output limits still bound the returned page. A single long JSON string can be recovered in bounded substrings with `jq`.

A stopped `command` result keeps `refusal.code`, rendered `refusal.feedback`, and optional `refusal.details` from the actual screened rejection. Limit identifiers, maximum and observed values, and source coordinates stay typed. The program's separate completed and uncertain effect counts come from its settled receipt; a refusal does not undo earlier work. If feedback cannot be delivered, `refusal.delivery_failure` names capacity, cancellation or unavailable rendering; feedback and details remain empty, and the settled partial result remains available.

Scope is rechecked where the effect occurs. A model-visible schema, prompt instruction, or earlier path classification never authorizes a later write.

Each reached command retains its prepared inputs before approval. After admission,
the invocation recorder commits the screened reviewed inputs and owner-start marker
in one transaction before dispatch. Screening and blob staging happen outside the
writer transaction; attachment, trace charges, and the start marker commit together
for inline and blob inputs. Progress envelopes use the same boundary. A failed
acknowledgement never permits dispatch, and retained bodies remain charged until a
durable lookup reconciles their attachment. Recovery preserves unknown outcomes
without replaying the program.

---

## Prompt tool policy

One prompt listing captures workflow policy facts when its first eligible tool reaches rule evaluation. The active run and scaffold variables come from one stored revision; that run's manifest is resolved once. Each tool still runs its own pre-invoke guard and rule evaluation with its own arguments and detached mutable facts. A later listing or invocation captures again unless its context already binds a coordinator turn frame, whose authority remains in effect. The listing never stores its snapshot in the session or caller context.

An absent workflow and a failed state read are distinct. A failed capture cannot grant ordinary tool access. A missing blueprint retains its known path and empty content so normal rules can admit repair; other blueprint read failures propagate. The existing invalid-overlay repair exception remains limited to the declared overlay files.

## Tool lifecycle

Dispatch selects one complete definition (metadata, schema, handler, contract, presentation), freezes it with the structured arguments, and opens a receipt before generic pre-invoke checks. An admitted call crosses exactly one [subsystem-owner boundary](architecture.md#subsystem-owners), and the runtime settles the receipt exactly once. Unknown or off-surface names select no definition and create no receipt; once a definition is selected, every path settles it, including a pre-invoke refusal with `invoked: false`.

| Outcome | Meaning |
|---------|---------|
| Completed | The owner ran and stated a successful outcome and evidence |
| Rejected | A structured policy or contract refusal prevented the effect |
| Failed | The owner ran but could not complete its operation |
| Interrupted | The process or host boundary ended before settlement |

The ledger records only settlements that satisfy the receipt rules. A settlement it refuses is a host fault, not an outcome of the call. The receipt settles as failed with class `host_fault` and code `INVOCATION_SETTLEMENT_REFUSED`, keeping the owner's `invoked` fact. The call's result states that code in place of the owner's output, which never crossed result delivery. The batch's remaining calls settle as `TOOL_BATCH_NOT_RUN`, and the turn ends with the [`host_fault`](den-notices.md#host_error-the-session-notice-roster) notice, so no tool call is left without a result. A ledger that cannot write at all ends the turn the same way. That receipt stays running until the session stops or the engine restarts, and either settles it as interrupted. A host fault is never counted as the caller's repetition.

Result prose is presentation. Outcome, reject codes, process handles, source verdicts, owner references, and evidence ride typed receipt and result fields, so compaction or truncation cannot change their meaning.

## Held calls

A read-only tool that blocks on shared infrastructure must not hold the coordinator, and nobody can say in advance how long a walk, a search, or a repository read will take. The manifest lists such tools under `detach_after_budget`, and their call returns in one of two ways:

- It settles inside the foreground wait (30 seconds, like a command job) and returns its result as any call does.
- It does not. The call returns `{"running": true, "handle": "held-1", "tool": "find", "waited_ms": 30000}` and keeps running under a context the turn does not own. The turn continues.

The receipt settles at that handoff, as a promoted command's does. The handle joins the background-handle vocabulary: it rides `tool_result.process`, appears in the session's handle list and process topic, and Den shows it running until the topic reports it settled. `wait(until_complete=true, conditions=[{"kind":"process_done","handles":["held-1"]}])` subscribes to it; settling wakes only a wait that named it.

| Tool | Use |
|------|-----|
| `held_result` | State of a held call; once settled, its original outcome, codes, and result. `wait_ms` waits up to 30 seconds for a running call, which is how a profile without `wait` follows one |
| `held_stop` | Cancels a running held call. `stop_requested` acknowledges the request; the call settles with what its tool returns once it observes the cancellation |

A held call lives in memory, as a process handle does: a host restart ends it and its handle reads as unavailable. A session holds at most four running calls (`HELD_CALL_CAP_REACHED`), an identical call already running returns its handle instead of starting again (`HELD_CALL_DUPLICATE_RUNNING`), and the last sixteen settled results stay readable. The live-handle ledger injected each turn lists held calls beside command jobs.

Only `read_only` tools may be listed: an effect attempt or a journaled mutation must settle inside the turn that recorded it, and manifest validation refuses the listing otherwise. Canceling the turn cancels a call still in the foreground; only a call already held survives it, until the session is disposed.

## Native catalog

`native-tools.yaml` is the complete source for tool identity, description, schema reference, subsystem owner, lifecycle, approval reversibility, batch policy, per-tool concurrency limit, turn order, evidence kind, and profile membership. The owner is a stable subsystem category; `owner_ref` may narrow one result to a concrete job, process, or artifact without creating a new owner type.

This page does not reproduce the roster. The effective catalog changes through generated stock content, extensions, enabled MCP providers, and trusted project configuration, so a hand-maintained list would be stale by construction. Use the manifest and schemas, the generated contracts, the runtime tool list for the current session and profile, and `./task codegen:native-tool-contracts` plus its drift check after catalog edits.

Catalog-backed registration fails when metadata, schema, contract, and handler do not close over the same name. Dynamic MCP definitions publish one immutable generation so approval and dispatch see the same sanitized tool.

Tool classes are declared in the manifest's `tool_classes` lists, and each list is the only definition of its class. OAR facts such as `tool_is_task` and `tool_is_delegation`, the matching workflow conditions, guards, execution state and prompt facts read them through the generated contracts. `tool_is_state` and `tool_is_handoff` follow the contract owner (`workflow_state`, `handoff`). A tool outside the catalog, including an MCP or extension tool whose name starts with `state_` or `handoff_`, is in no class. A tool changes files when its contract declares the `file_change` capability; high-risk conditions, execution state and worker completion all read that one capability. Code generation refuses a class member with no contract.

### Sibling execution

One assistant response may carry multiple tool calls. Every tool declares one `batch_policy` from a closed set, and that class decides which consecutive calls may execute together:

| Class | Sibling rule |
|-------|--------------|
| `serial` | Never concurrent: the posture for anything that mutates, spawns, or holds a resource |
| `shared` | Two **different** `shared` tools may run in one concurrent group: the bounded read and query surface (`read`, `grep`, `find`, `stat`, `recall`, `survey_repo`, and their peers) |
| `same_tool` | Concurrent only with further calls to the same name |

On top of the class a tool may declare a boolean opt-in argument, a per-tool ceiling under the global host cap, and an argument whose presence re-serializes the call even after an opt-in. `web_search` and `fetch_url` are `same_tool` behind an explicit `parallel: true`, capped at four; omitting the argument keeps them serial. Research fetches are read-only; file downloads run through portable `curl` in `command`. `summarize` is `same_tool` with no opt-in argument, so its siblings run concurrently by default (capped at four), the only tool that does.

Calls keep separate receipts, policy checks, results, and evidence even when their execution overlaps.

`scan_pack` keeps its immediate enqueue default. Without `paths` it asks for a full pass of every admitted file by the selected scanners, the only way an agent starts one, and joins an unfinished pass that covers them rather than starting another. The receipt carries the pass's `pass_id`; a scanner still finishing earlier work reads as pending with its `pass_phase` and no `scan_id` yet, and `scan_summary` with `pass_id` reads the pass at any point. `completion: summary` waits inside the same call for the whole pass; `timeout_ms` bounds that wait, and a timeout returns the pass as it stands with each started scan's `progress` while the durable jobs continue. `scan_query` narrows to what recent edits did with `introduced_since` and, with `fixed_since`, what they fixed. A delta the host ran on the agent's own writes never blocks a tool; its outcome arrives as a host note.

## Tool vocabulary

Tools are grouped by responsibility rather than by implementing package:

| Family | Responsibility |
|--------|----------------|
| Source | Read, search, summarize, and mutate project or host-data files |
| Git | Inspect and change repository state through one hardened git boundary |
| Verify and scan | Produce current source or security evidence |
| Command/process | Run bounded argv and manage durable or interactive handles |
| Workflow | Query or transition the active run and submit verdicts |
| Coordination | Dispatch workers, record findings, manage overlays, and update progress |
| Research | Search and fetch external sources under web-research policy |
| Secrets | Generate, recover, and revoke value-free references to host-protected random credentials |
| Page/visual | Drive live surfaces, measure them, and produce durable artifacts |
| MCP | Invoke an admitted external definition through its MCP subsystem owner |
| Utility | Parse, query, or transform structured data without widening authority |

The tool name is agent-public vocabulary. Retire or replace meanings according to [Compatibility](compatibility.md); never silently reuse a name for different behavior.

### Managed secret references

`secret_generate` returns a `{{paintedwolf-secret:…}}` token rather than credential bytes. `secret_list` recovers visible references after compaction or in a later project task, with value-free lifecycle facts beside them (stored version, substitution count), and `secret_revoke` permanently disables one. Retired bytes remain protected screening evidence until project deletion. Adding, relabelling, rotating, restoring, and native-authenticated reveal are human actions in project settings, not agent tools. Agent tools never expose a value, fragment, hash, or derived length. The complete lifecycle is [Secrets and redaction](secrets.md).

The token is a first-class string substitution in tools whose contract declares a `secret_reference_surface`: command and terminal input, `http_request`, MCP, and file mutation tools (`write`, `edit`, `replace_lines`, `jq_edit`) ([surfaces](secrets.md#value-metadata-and-reference)). File tools use slot-level resolution (`secret_reference_args`) and support `resolve_secret_references: false` for literal token emission in tests and documentation. Substitution captures an immutable deep copy after structural validation and before composed capability review. Policy and review retain references; only the executing subsystem and secret screens receive the resolved copy, after approval or silent policy release. Other tools carry the token as literal text. Only complete namespaced tokens with a canonical UUID are recognized; partial markers, examples, and object keys remain literal. Each original string is substituted once; inserted protected bytes are opaque.

For service setup, command, verify, and terminal calls may include `secret_use: {"services": ["http://127.0.0.1:8080"]}` alongside the managed reference. This requests one permission for the process handoff and subsequent `http_request` use at the listed origins; known secret permission joins socket, direct-network, and local-network reviews. Origins are declared recipients, never observations of what a process does. The task permission covers repeated use of the same values at the reviewed receivers; another scheme, host, port, surface, or value needs its own permission. See [service reuse](secrets.md#reusing-a-secret-with-a-service).

Every mutation-capable profile can reach all three lifecycle tools; requesting generation loads only the selected schema. That includes file- and plan-writing profiles, which may create or carry a reference for a later step even when their own surface has no resolving outbound tool. Read-only and research-only profiles deny the lifecycle tools.

### Bundled profiles

A tool profile is a declared capability surface for an agent role: allowed tools, filesystem scope, command policy, loop and output budgets, and optional deferred tools. Profiles answer which capabilities an agent may request; the effect boundary still answers whether a particular request may proceed.

Open-world `tools: all` means all effective registered tools admitted to that workflow surface, including enabled extensions and MCP definitions. Restricted profiles remain closed and do not gain a tool merely because it registered at runtime.

### Native command admission

Typed command operations are selected explicitly from immutable native definitions.
Retained structured schema registration and discovery do not expose a native
binding. The effective profile declares the set-valued `command_effects` axes
(`read_only`, `mutation`, `external_exec`, `network_egress`); an absent declaration
admits none. Coordinator surface and session posture declarations further
intersect that set. Project posture overlays can tighten their shipped set.
These declarations do not activate the replacement command entry or remove
current structured tools and shell restrictions.

Each program frame pins the real initiating model call, actor, session, addressed
roots and source branches. A child has its own host execution identity, fresh
one-call capability state and owner contract; its identity does not replace the
model call used for checkpoint correlation. Binding and effect-class admission
supply no filesystem, network, revision, content-review or person authority.
Those existing boundaries still admit each reached effect, including resumption.

Reached admission freezes the actual reviewed opaque-reference argument object,
separately from the ephemeral resolved-secret copy, under the shared retained
state admission. The required recorder marker runs before entering the complete
native owner. `OwnerInvoked` is independent of mutation certainty: an executed
read with `NoEffect` still rules out a claim of zero program execution. A later
host stop cannot rewrite a completed owner result or make its output publishable.
Socket and direct-IP once permits bind session, the real model call and optional
native execution id; a structured-only permit cannot authorize a native child.

Progress requirements belong to immutable operation metadata. Retained operations
use the existing progress-gated catalog; native definitions declare `required` or
`not_required`. The shared progress predicate preserves worker and review-loop
exemptions. The introducing command entry must validate the complete syntax unit
and optional owner-prepared progress before applying that progress, then check
known prerequisites and recheck reached effects against current progress. A
progress update remains separate from program success and is never inferred
from utility output.

`PrepareProgramEnvelope` requires the actual parsed program's live validated
identity before admitting the optional payload through `update_progress` DML
validation and capturing a `PreparedProgressBasis` (`BaseVersion`,
`WasEmpty`, and targeted `RowLabels`) from the current store snapshot.
`ApplyProgramProgress` uses the existing policy, secret screens, review and
progress store, checking the held program identity, current root, and
`PreparedProgressBasis` before application (`PROGRESS_STALE_BASIS` rejects a
held edit when a targeted row was relabeled or a held `replace` when the plan
changed meanwhile). Its host envelope execution id has no invented shell node
or source span. The progress recorder marker and `MutationResult` remain
separate from program-child settlement; committed progress rows are preserved
after a later denied operation. These typed ports do not activate the
replacement command entry.

A listen request alone grants no connection. Automatic paired loopback access
requires narrowed per-action conditional admission, current policy, and a fresh
exact native listener/resource observation before dialing and before payload
writes. Incomplete platform ownership observations use ordinary approval.
Separately approved connect grants retain their existing authority. Resource
identity changes stop later writes without rewriting earlier delivered effects;
these checks do not claim kernel-atomic ownership across observation and write.

### Turn tool plans

Each model call compiles one typed tool plan from the active surface, profile, attached roots, live resources, session activations, web-research state, and current MCP definitions. Every consumer for that call reads the same plan: the provider receives its immediate schemas, invocation reachability sees its complete addressable set, and `request_tools` sees its deferred set. A named surface without a successful compile is closed, not an unrestricted turn.

Worker plans start from the profile-filtered capabilities rather than the coordinator surface catalog. In a profile, `sticky` exposes a schema immediately and `true` allows discovery through `request_tools`. Optional browser, research, scan, and administrative schemas are deferred in implementation and repository-research profiles; core editing, navigation, and lifecycle reporting stay immediate. Activating a tool loads only the selected schema; live-resource facts promote existing controls without admitting a new capability, and a prior activation cannot resurrect a tool removed from the current plan.

Invocation is bound to the schemas actually offered on that request. An unoffered call receives `TOOL_NOT_OFFERED` without running the handler; the call and rejection stay in the transcript so the model can load the deferred schema and retry.

On a surface, `floor` is offered on every call and `loadable` names the tools the turn may add. A loadable tool is immediate when the session's load ledger holds it (predicted by the turn decision, asked for through `request_tools`, or already used in the chat) and requestable otherwise. `request_tools` takes a description of the need: names the text spells out load directly, the decision engine ranks the rest of the loadable set against the text, and an unavailable ranker returns a paginated catalog of available names and descriptions. The model can select an exact name without ranking. Fallback results provide `discovery.next_need` to pass unchanged as `need` for the next page; healthy calls and standing schemas carry no discovery instructions. When the engine answers but no tool reaches `request.load_at`, its `nearest_loads` closest tools load anyway and the result lists them under `nearest`, so an answered request is never a dead end. Surface placement takes precedence over a profile's default deferral, while confinement, approval, and the profile's allowed-tool policy still apply at execution. Enabled MCP tools are deferred by default in the compiled plan and load as needed through `request_tools`, unless the provider is explicitly configured to always load. Catalog loading rejects ambiguous placement, duplicate or empty names, and loadable sets on surfaces that do not carry `request_tools` on the floor. Families expand the addressable surface before the plan is consumed, and requesting one member loads the others. A live resource's controls form one family that its launcher stays outside, so a launcher such as `terminal_open` can sit on a floor while its controls arrive with the live resource; those controls are never listed as a requestable capability. A tool's declared `companions` in `native-tools.yaml` do load with it when a request selects it, bounded by the surface: the file-mutation tools declare one another, because a need to create or change files ranks them near one another and a turn that does one soon does the rest. Live resources supply their required controls through structured resource facts. The decision engine, its data, and its offline evaluation live under [`scripts/bialy/`](../scripts/bialy/README.md).

### Session scope

Some tools are meaningful only on the session the human addressed: a human-facing mid-turn note, workflow proposal, or root progress update must not appear on a spawned worker's private conversation. The manifest's `session_scope` declares whether a tool is available to the addressed root, a worker child, or both, and the host enforces it independently of tool names or prompt copy.

### Recall

`recall` is the agent-facing lookup over the evidence ledger described in [Search § Recall](search.md#recall): what a session and its worker legs already observed, returned as bounded, citable records rather than a re-read of the tree. Every bundled profile that can observe anything carries it as a sticky tool.

Three situations call for it, and the host names the tool at each one so the pointer arrives with the loss:

| Situation | Where the host points at it | Query shape |
|-----------|-----------------------------|-------------|
| A finished worker leg's envelope omits a detail the leg saw | the leg-finished kick, which carries the leg id | `leg:<id> <term>` or `handle:<handle>` |
| Compaction replaced a row, or shrank a tool result in place | the continuation record's reacquire section; the `[compacted …]` banner on the shrunk row | `handle:<handle>` |
| An earlier session on this project may already have looked | the coordinator's tool teaching | any query with `widen: project` (or `all`) |

A tool result's index row carries the evidence handle minted with it (`command#2`, `read#1`) as `handle` and the producing tool's name as `tool`, so `handle:<h>` from a banner resolves to the row and its recorded body, and `tool:<name>` narrows by producer.

Scope derives from session topology, never from the agent's claim about itself. A worker sees its own leg only and may not widen (`Code: RECALL_SCOPE_NOT_PERMITTED`); a root session sees its whole tree, finished and archived legs included, and may widen to the project or every attached project. The prompt teaches widening only where it is reachable.

Every result states a `resolution` the caller branches on instead of counting rows: `matched`; `no_match_in_scope` (this scope observed things, not that); `scope_empty` (nothing observed here yet: dispatch or observe, do not search again); `record_deleted` (it existed and the content is gone); `executor_degraded` (a partial answer, never evidence of absence). Hits carry `observed_at` and `currency`; a `changed` hit describes the file as it was. A `kind:code` or `kind:file` query wants the working tree and is rejected with `Code: RECALL_LIVE_CODE_NOT_IN_SCOPE`; that is `grep` or `read`.

Compaction also supplies own-session `history` coordinates. These recover canonical messages independently of the evidence index. An index page identifies itself as `format: index`; each preview carries a `record_request` for the original public message, including tool arguments and content parts. Ordinary search hits also carry this request when their canonical message belongs to the caller's own session. Pass that object as `history` to retrieve the record. A truncated page supplies `next_request`, ready to pass back to `recall`; it preserves the search, record identity, source sequence, and cursor. `next_after_ord` and `next_offset` also expose the index and body positions. Recorded bodies preserve the original observation rather than reading the current file, and omit private provider replay fields.

### Audience and reachable remedies

A reject recommends only actions the receiving profile can perform: a worker without project write authority is not told to save a report, and a read-only agent is not told to repair a file. Remedy copy is rendered from registered facts and the current tool surface; structured reject codes remain the branching contract.

---

## Transcript presentation

On Linux, each command runs beneath a dedicated child subreaper. A completed or cancelled command settles its original leader status and tears down every descendant, including double-forked processes that start another session. Background execution retains the tree while its leader runs; disposal or engine exit tears it down. Descendants are attributed through the supervisor's own parent-child tree, never by comparing launch times between concurrent commands. Stable process descriptors prevent a recycled PID from naming another process. Linux command launches require kernel support for child subreapers and pidfds.

Tool execution and transcript presentation are separate concerns. `tool-presentation.yaml` declares each tool's action card label, titles, activity headlines and salience, long-running behavior, and which result fields form concise context. Every tool except the worker tools needs a label. A long-running call may appear on the live assistant row while unsettled; ordinary calls appear after settlement. Den reads typed invocation and process fields rather than parsing tool output for “running” or “failed.”

The host builds each call's action card in [`internal/actioncard`](../lycaon/internal/actioncard/actioncard.go) when it projects the call. Facts come from four sources, in this order, and the first fact of each kind wins, at most four:

1. **The family's presenter**, when there is one: commands, terminal sessions, page sessions.
2. **Facts the handler stated**: a handler records facts the result carries in no other typed field, such as counts, HTTP status, or how a tool or skill was resolved, with `ToolInvocationOut.StateCardFact`. They are stored as `card_facts` and never reach the model.
3. **Typed result fields**: file edits, captures, external access, processes and listeners, dispatches, approvals, verdicts.
4. **The call's status**: refused or failed with the host's code, or completed.

No card reads output text. A new tool gets a correct card from its label; a richer one needs only a stated fact in its handler.

Tool owners retain a readable `display_subject` with each result: the original command, worker brief, delegation task, or scan identity. Durable secret screening covers that subject before the host formats `display_title`. Den prefers the result title over the call's provisional argument title, so completed cards remain readable across pagination, reload, and resource retirement.

Routing handles stay in the expanded arguments. The catalog declares neutral fallbacks for unresolved targets; comparisons name both sides and lists retain their item count. Runtime tools use recognized descriptive fields rather than arbitrary string arguments.

### Activity spans

Every visible tool call projects into an activity span, including a singleton. Consecutive calls share a span only when the same durable workflow run or assistant batch proves membership; the durable transcript still holds the individual calls in order.

Each presentation entry declares an `activity.headline` and named `activity.salience`. Den sums salience by headline; the strongest accumulated headline names the span, with first appearance breaking ties. The collapsed header shows the headline, status, and applicable action and failure counts on one line. The command header reserves a blank second line for the activity sequence. Once a second type appears, the line shows up to three distinct labels in first-appearance order and a count of any others. Expanding the group reveals the calls in order.

Native search reports measured file and match counts on its running activity lease. Updates retain the activity and tool-call identities, are throttled to one per second except for phase changes, and cannot reopen a finished lease. Counts describe observed work, not an estimated completion percentage.

### Search in artifact-heavy repositories

`find`, `grep`, `wc`, and `summarize` read their file list from the source catalog and never wait for it to settle. A call waits at most two seconds for a generation newer than the tree, then answers from the last complete one and says so: the result carries `inventory: {"fresh": false, "revision": …}`, and files created or removed since may be missing or present. With no complete generation yet (cold indexing), the call is rejected with `SURVEY_INVENTORY_WARMING`. Warming is not an empty result: nothing in it says the tree holds no matches.

Each call walks the catalog generation top-down and skips a pruned directory whole: one the read profile denies, a nested repository, a hidden directory `grep` was not asked to include, or anything past `max_depth`. A walk therefore costs what it admits, however large the tree behind a pruned directory. A `find` with `name_glob` searches every depth unless `max_depth` is set; a listing without one stops at depth 8 and says so in `depth_notice`.

Discovery `path` values are literal filesystem names; scope options such as `max_depth` and `include_hidden` are separate structured fields, and a missing path uses the tool's ordinary path-not-found code. Discovery globs support brace alternatives such as `**/*.{go,ts}` in addition to `*`, `?`, character classes, and `**`; invalid syntax is rejected with `SURVEY_GLOB_INVALID` before searching. This grammar does not change permission-profile glob semantics.

Ignored directories and generated files remain searchable by default; `grep` and `find` prune them whole when a call passes `include_ignored: false`, except for a walk root named inside an ignored tree. A search that exhausts its deadline reports how many files it searched and which top-level subtree took most of them. `grep` and pattern-mode `summarize` accelerate literal searches of three or more characters by probing the catalog's per-file 3-gram Bloom filters before opening files. The literals a pattern requires include one from each branch of an alternation such as `foo|bar`, so a file the filters show holds none of them stays closed; unsaved editor text, uncached or modified files, and queries without such literals are read directly. `list_dir` and `stat` answer directory listings and child counts from the catalog snapshot without disk walks. `grep` applies its path filter before opening files, rejects binary prefixes before full reads, streams files to a bounded worker pool while applying results in walk order, and bounds concurrent reads across searches; a 60-second execution deadline returns `GREP_DEADLINE_EXCEEDED`, never a successful empty result.

Results count searched text files, binary skips, unreadable files, byte-capped files, and structural parse gaps. Absence applies only to searched text; any unreadable or capped file leaves coverage incomplete. `./task perf:bench` runs the grep engine benchmarks (`grep_engine_bench_test.go`) over the scale fixture tree that `PW_BENCH_ROOT` names, read-only.

---

## The open document is the file

A file the person has open in the editor is its editor document, for the agent as for the person. Agent reads of that path serve the document's draft, unsaved edits included; agent writes land in the document and save it. Inside `command` the native utilities follow the same rule. A program, Git command or terminal the agent launches reads disk, so it starts from the person's saved drafts. There is one text per open file, and it is the one the person is looking at.

| Tool | With an open document |
|------|-----------------------|
| Structured `read`, `diff` | Serve the draft. The receipt's `source.editor` carries the document revision and `dirty`; an unsaved draft is `recorded: false` with a note, because the ledger records saves, not keystrokes |
| Structured `grep`, `wc` | Search or count the unsaved text for open dirty files; `files_from_editor` and `in_editor` say how many were served that way |
| `write`, `edit`, `replace_lines`, `code_rewrite`, `jq_edit`, `restore_version` | Compute against the draft, land in the document, and save through the person's own journaled save door, recorded as the agent's write. One save publishes every contribution the draft holds, the person's unsaved typing included, and the ledger records each contributor, so such a publication reads as mixed authorship rather than the agent's alone. `EDITOR_DOCUMENT_CHANGING` rejects a document that kept moving under the write. A document diverged from disk, or a publication that fails after acceptance, holds the edit unsaved in the document: the receipt says the file was not written and why, that the disk still holds its earlier bytes for commands and tests, and names the retained state |
| Native utilities inside `command` | Read the draft. An operation that changes, moves or removes the path saves the draft first, then acts on the file |
| Installed programs in `command` and `verify`, Git forms that use the working tree, `terminal_open`, `terminal_send` | Once admitted, publish person-authored drafts across the project before the process or Git's first working-tree operation. Each contribution keeps its author. The result reports drafts the launch could not publish. A native stage or redirect keeps its pinned revision until the operation releases it |
| Git operations limited to the index, history, refs, configuration or a remote, plus `terminal_read` and `terminal_snapshot` | Leave drafts in the editor |
| Page tools given a `project_dir`, `scan_pack`, MCP tools | Read saved bytes through host services with their own lifetimes; drafts are not saved for them |

`unsaved_documents` lists up to 16 drafts as `path` and `cause`, and `omitted_unsaved_documents` counts the rest. It is absent when every draft was saved. A `command` or `verify` result includes remainders available when it returns. Each terminal result reports the remainders from that call. If a later launch in the same verification program publishes more drafts, verification returns `unverifiable` because its processes saw different source revisions.

| `cause` | The draft |
|---------|-----------|
| `changed_outside` | Sits over a file that changed outside its document; saving would overwrite that change |
| `not_written` | Could not be written: its publication failed |
| `agent_edit_held` | Holds an agent edit whose publication failed. Only the reviewed publication door publishes agent text, so a launch leaves it |

A worker on its private branch never sees documents: its tree is a copy. The design and the Den side are in [files-live.md § The open document is the file](files-live.md#the-open-document-is-the-file).

## Source provenance

The source ledger records every project mutation with its actor, and agents read that record through surfaces that share one closed actor vocabulary: `you` / `agent` / `user` / `external`, plus `mixed` for publications with several actor classes and `unknown` for provenance the ledger cannot place (SSOT: `internal/sourceledger` `ActorClass`).

| Surface | What it states |
|---------|----------------|
| Turn-start change brief | Files other actors changed between the previous turn boundary and this one, injected into coordinator assembly; itemized up to the row cap, working set first, then files only this session's commands touched, marked `during_your_command` and read "(during your command)", the rest counted (`inject.source_changes`) |
| `command` and `verify` results | `source_window` identifies an observation window with `id` and `settled`. Its `coverage` lists each decided folder as complete, partial, or unobserved. A result carries coverage alone if a process ran before a window could open. See [step through the run](files-live.md#step-through-the-run). |
| Read receipts | The ledger identity of the bytes a read served (recorded version id when the tracked head matches, an explicit note when not) plus the file's newest recorded change. `source.editor` states that the person's open document served the text, with its revision and whether it holds unsaved edits |
| Edit rejects | `EDIT_TARGET_CHANGED_BY_OTHERS` when an edit misses **and** the ledger recorded foreign changes to the file during this session, with actor-classified provenance rows. Effects inside the session's own command windows do not count |
| `source_history` | On-demand queries: with no arguments or `overview`, what the ledger recorded on the caller's branch this session, every actor, plus on a worker branch what its tree changed beyond that record; a file's change record (`effects`), per-line authorship over uncommitted state (`lines`), the session's own footprint (`mine`), historical version content (`version`), and version diffs (`diff`) |

`source_history` with `mode: version` returns exact bytes for any retained ledger version in the same line coordinates as `read`; `mode: diff` compares a version with its predecessor, two retained versions, or current head, or, with no version, the file's change since the session began, including its deletion. The session window starts at the session's first turn boundary; on a worker branch, which is private to its job, it is the whole branch, and a read-scoped worker on the trunk has no boundary and says so. A path recreated this session diffs from what the path held at the baseline, not from absence, except when only its parent directory was deleted or moved: descendants have no effects of their own. The overview groups the window's effects per file under each file's current path, waits briefly for the session's finished commands to settle, and lists any window still open or incomplete as `open_windows`, in which case the list is a floor. On a worker branch, external programs leave no ledger row until promotion, so the overview also compares the tree with the leg's baseline manifest, by the size and modification time promotion compares, over the paths promotion considers. A path it finds with no ledger row becomes a row with `unrecorded: true`, its path and operation, and no actor, version or time; a timestamp change with the same text reads as a `write`. A recorded move covers its unedited descendants: a delete and create pair whose paths map through the move and whose bytes match the baseline lists no row, and anything else keeps its row. Those rows share the row cap, and when the comparison fails or passes its budget the result lists ledger rows and says so in `note`. On a worker branch the default diff compares the baseline's bytes with the live file for every path, says so in `note` when a side has no text, and names a version only when its bytes are the side shown, so a program's rewrite of a recorded file appears. A moved file's base is the baseline at the move's source, so a program's edit before the move shows and a generated file shows as created; where the baseline holds no text there, the ledger's predecessor answers. The old name reads as absent and recorded. A path in neither the baseline nor the tree reads as absent. A diff whose sides differ past its work ceiling, on any path, answers with a note giving both sizes, and a change only to a final newline says so. Overview rows keep their ledger facts. Tracking is sparse, so an empty overview says a file the ledger never tracked may still have changed, and the first effect's pre-image is the baseline even when a person's unobserved save preceded it. `restore_version` reverts a file to any retained version, or to its immediate predecessor, as a forward ledger write.

The `implement`, `worker_readonly` and `plan_review_readonly` profiles hold `source_history` on their first turn. `explore_readonly` and the coordinator's implement and observe investigation surfaces load it through `request_tools`.

Two invariants hold everywhere. **Absence is unknown, never safe:** a failed lookup, a missing turn boundary, or an untracked path is stated as no record, never as “unchanged” or “yours”. **Facts, not policy:** the host states who changed what and when; what an agent does with that belongs to the project's own agent instructions.

A turn boundary is minted only for a real user-intent message. Host kicks, wakes, and other internal rows continue the current turn; repeating admission for the same user turn returns the original checkpoint, so every turn-relative source query resolves against one immutable lower bound.

Provenance rows are ledger facts, not prose inference ([Host behavior](dispatch-hints.md)). History begins when the ledger first observes a file; git history remains the authority for the committed layer (`git log` and `git blame` in `command`).

---

## Host process tools

`process_list` discovers or inspects host processes and `process_signal` signals the returned session-bound instance references. Only processes the session started carry a reference; any other target is refused with `PROCESS_NOT_OWNED` whatever the approval. Both request approval before their host operation. `process_list` with `listening_port` (and optionally `protocol`) answers which process holds a port: each matching process carries its listeners, and `unattributed_listeners` lists held sockets whose process could not be read. A host can withhold other processes' rows from the kernel table without an error, as macOS 27 does for some processes. The listener view then reports what this user's processes show directly, sets `snapshot_complete` to false, and leaves a port with no entry unknown rather than free; native `lsof` says the same on standard error. Native `lsof -i :PORT`, `-iTCP:PORT -sTCP:LISTEN` and `-iUDP:PORT` read the same kernel listener tables through the same owner. They always list the session's own listeners with their job identity; for a named port they list other holders only after the same inspection approval, and otherwise say those holders were not inspected. `process_signal` returns per-target delivery results, so partial failure is visible, and never expands a name, process group, or descendant set after approval. Command jobs keep their own handle controls; native `kill` and `pkill` also signal a process a job started, by its kernel instance, as `ps` and `pgrep` list it.

For command behavior native tools cannot express, declare `capability_request.process_control` to keep the sandbox while permitting external signaling, `capability_request.credential_store` to read from the host OS credential store inside the sandbox, or `capability_request.host_execution` to run the approved command outside it, including passwordless `sudo -n`. Declare the requirement on each invocation, as with `direct_ip`. See [host processes and exceptional execution](security.md#host-processes-and-exceptional-execution).

## Safe-command envelope

The safe-command envelope is the common contract for bounded capabilities that do not need live host coupling: structured argument and project-path validation; filesystem roots and, for spawned MCP servers, process and network confinement; time, byte, item, traversal, and process bounds; stable structured reject codes; and evidence with bounded output projection.

For a launched program that needs an exact Unix service, declare
`capability_request.socket_paths` and pass a whole
`{{paintedwolf-socket:/absolute/path}}` reference as the socket argument or an
environment value. For example, `export SERVICE_SOCKET='{{paintedwolf-socket:/tmp/service.sock}}';
external -- client --socket "$SERVICE_SOCKET"` supplies a bound endpoint without
changing the meaning of ordinary path operands. Percent-encode reserved URI-path
characters in a reference. Code and configuration can read the declared variable;
do not embed the reference inside source text. A terminal receives such variables
when it is opened. On macOS, a Unix datagram client uses
`{{paintedwolf-socket:unixgram:/absolute/path}}`; datagram boundaries and replies
are preserved within the same reviewed socket authority. Linux confinement refuses
Unix datagram sockets. Native operations such as `http_request` keep their ordinary
`unix_socket` argument; the host handles their connection. See
[local sockets and daemon authority](security.md#local-sockets-and-daemon-authority).

Clients expecting a Unix socket URL use the whole
`{{paintedwolf-socket:unix-url:/absolute/path}}` reference. For example,
`export DOCKER_HOST='{{paintedwolf-socket:unix-url:/tmp/docker.sock}}'; external -- docker version`
supplies Docker's ordinary `unix://` configuration value for the bound endpoint.
The service path must also be declared in `capability_request.socket_paths`.

A native Go handler suits a first-party operation. Confined MCP suits an external server whose invocation, transport, and result handling the host can still bound. A bespoke native subsystem owner is for operations that need host database state, journals, project identity, approval-plan construction, or another coupled lifecycle; do not hide those dependencies behind a generic command. Authoring details: [Adding a tool](adding-tools.md).

---

## Structured document edits

`jq` is read-only. `jq_edit` runs a jq program over a JSON, YAML, or TOML document and writes the result in the same format, in place or to `dest`, through the same write door, review, and recording as `write` and `edit`; with `dest`, `path` is only read. The program returns the whole document. A result the file could not faithfully hold is refused rather than written:

| Code | Refused write |
|------|---------------|
| `JQ_EDIT_EMPTY` | The program produced no document |
| `JQ_EDIT_RESULT_COUNT` | A single document became several |
| `JQ_EDIT_STREAM_CAP` | The result stream passed the scan cap, so only part of the file would be written |
| `JQ_EDIT_ENCODE` | A value the format has no representation for, such as `null` in TOML |
| `JQ_EDIT_LOSSY` | Source syntax the rewrite would drop: TOML comments or datetimes, YAML anchors, aliases, and complex keys, or a YAML tag on a changed value |

JSON keeps number literals, key order, indentation, and the trailing newline, and does not escape HTML characters; a stream of one-line documents stays JSON Lines, and a filter may drop records from it. YAML reuses the source node for every unchanged value, so comments, quoting, and literals such as `1.0` survive; a changed value keeps the comments at its position. TOML keeps integer and float types, key order, inline tables, and `[[array]]` tables. New keys follow the source's keys; other formatting is normalized. The encoder's output is well-formed by construction, so the write skips the grammar check below.

## Mutation syntax health

`write`, `edit`, `replace_lines`, and `code_rewrite` evaluate the complete post-edit buffer with the same tree-sitter grammar matrix as the structural tools. The result is `unsupported`, `clean`, `broken`, `incomplete`, or `failed`. Parser timeout, cancellation, failure, and panic are uncertainty and reject the mutation rather than counting as a clean parse.

The mutation boundary is monotonic. A new supported file must be clean, and an edit to clean supported source must remain clean. An already-broken file may be repaired incrementally, but each accepted edit must strictly reduce its recovery-node burden. Overlay promotion is stricter: every changed supported source file in the final merge plan must be fully clean. Reject data identifies the parser fault nearest the changed seam (with visible whitespace and indentation columns for Python); the acceptance rule is grammar-backed and shared across languages.

`replace_lines` has two atomic forms. The direct form replaces one inclusive range. `operations` applies up to 64 non-overlapping ranges against one original snapshot, so coupled changes do not depend on stale intermediate line numbers; a `shift_indent` operation adds or removes an exact whitespace prefix from every nonblank line in its range, and a mismatched dedent changes nothing.

`restore_version` restores a file to a retained source ledger version. Omitting `version_id` restores the immediate predecessor (zero-config undo of the last change); `base_version_id` enforces CAS protection against concurrent edits. Restoring an `absent` predecessor removes a newly created file.

---

## Worker scope coordination

The `task` tool creates a named persistent worker and starts its first round rather than running an in-process callback; `instruct_worker` sends follow-up instructions (and optional between-round agent or scope changes) to an existing worker, `plan_from_blueprint` seeds planned legs from an approved Blueprint, `shelve_overlay` holds an open write result out of integration without discarding it, `worker_history` reads a worker's full round and message history, `read_findings` pages sibling findings, and `read_review` inspects workflow review subjects. `task` validates agent eligibility, project attachment, read/write mode, reviewer targets (`review_of`), and any `base_overlay_id` or `after_workers` prerequisite before enqueue.

### Task assignment

| Field | Purpose |
|-------|---------|
| Name | Address the persistent worker across rounds, waits, and cancellations |
| Agent/role | Select an admitted worker capability profile (or read-only reviewer over `review_of`) |
| Brief | Give the worker its standing goal and completion conditions |
| Scope mode | Declare read-only or write intent |
| Paths/root | Optionally name the assignment focus |
| Dependency | Name `base_overlay_id` or `after_workers` prerequisites that must land first |

The brief is bounded because a worker should reacquire source through tools rather than inherit an unreviewable transcript dump; workers share progress mid-round with `message_coordinator` and ask blocking questions with `request_decision`. Task paths are guidance only: they do not grant, restrict, or filter reads, searches, mutations, verification, or promotion, and never widen the underlying boundaries.

### Worker workspace provisioning

A read worker uses an isolated session view of the project (or a pinned read-only view of a write result when spawned with `review_of`). A write worker receives a snapshot-backed private lane that persists across its rounds and refreshes when its result is promoted or resets when its result is rejected; the child never receives the absolute engine path as product context. Subprocess confinement also denies reads from the primary source roots while a write worker is attached to its branch, so an absolute import path, copied editable environment, or tool cache cannot silently execute primary-checkout source.

Provisioning failure settles the round without starting a child. A partially created workspace is reconciled by the worker-workspace subsystem owner, not left for the model to clean up.

### Promotion

Promotion validates current evidence, observed changes, target generation, conflicts, and final syntax health before applying bytes to the integration tree. Syntax is re-evaluated over the prepared target bytes, including command-authored files and caller conflict resolutions. Applying the overlay advances the source generation, records the landed change, and schedules an idle workspace refresh for the worker's next round. A failed preview or promotion preserves the overlay for repair; `shelve_overlay` retains it unlanded with a reason, and `reject_overlay` discards it and resets the worker's lane. See [Coordination](coordination.md#worker-workspace-refresh-and-dispositions).

### Caps

Worker count, tool bytes, assignment size, path count, and overlay size are host bounds whose exact values live in catalogs and code. Overlay capture enforces explicit ceilings (10,000 changed files, 100 MiB total modified bytes). When an overlay exceeds these budgets, the worker branch is left unsealed on disk for review rather than discarding changes or retrying unbounded captures. The invariant is that every resource dimension is bounded and truncation is stated. Worker rounds run without an artificial loop ceiling; consumption and quiet notices inform the coordinator, and an armed spend ceiling fences the round with reason `limit` while keeping its work under a result handle.

---

## Pack board

`pack_board` is a bounded orientation projection assembled from current host state: project roots, repository summary, workflow, workers, progress, overlays, scans, and other active facts. It is not a writable coordination document or a worker-status polling loop; it helps a coordinator decide what to inspect next, and the underlying domain facts remain authoritative. Small and empty repositories are represented explicitly: a warming source catalog is not reported as empty.

Worker summaries use the host-graded delivery outcome. A terminal run can return complete, partial, blocked, failed, canceled, or unreported work; stopping execution does not establish successful delivery. Returned outcomes remain visible alongside workers still in flight.


### Scan visibility (host inject)

When scan state is relevant, the host projects summary and freshness into the board and workflow context. Detailed findings remain behind scan tools so the prompt does not grow with repository size.

---

## Command composition

Command grammar guidance is defined in the catalog's command schema and worker partial; the executor appends only profile-specific native-tool alternatives to the description.

`command` accepts structured argv stages. The host tokenizes a small declared composition grammar for sequential conditions and pipes where supported; it does not reopen a general shell interpreter. Parsing never changes the call's arguments: one plan joins the stages with the explicit `stdin`, `stdin_from`, `stdout_to`, `stderr_to`, and `append` fields, and approval, detection packs, and the executor all read that plan.

### Redirection

Each stage keeps its own redirections, applied left to right as a shell opens them: `>`, `>>`, `2>`, `2>>`, `&>`, `&>>`, `<`, `2>&1`, and `1>&2`. A quoted target is one path, and `/dev/null` discards output or supplies empty input. `cmd 2>&1 > out` sends stderr where stdout pointed before `> out`; `cmd > out 2>&1` sends both to `out`. Stdout and stderr keep separate append modes.

Paths resolve under the call's `cwd` and cross the same write scope as `write`; the approval card lists every redirected file. A group's output lands when the group exits, so `make > build.log && grep error build.log` reads what the first program wrote.

The host refuses, with `COMMAND_REDIRECTION_UNSUPPORTED`, the forms it cannot run as written: descriptors other than 0, 1, and 2; `>&-`, `<>`, and `<&`; a stage before `|` that sends no output into the pipe; a stage after `|` that also reads a file; and an inline redirection alongside the structured field for the same stream. Here-documents remain `COMMAND_NOT_ARGV`; pass the body as `stdin`. Terminal surfaces own every stream and refuse file redirections.

### Globs

Unquoted `*`, `?`, and `[...]` expand once, before secret references resolve and before any card, so every card and the executed process read the same argv. The grammar is declared and bounded rather than a shell's:

- quoted or backslash-escaped pattern characters are literal, so `find . -name '*.go'` passes the pattern through;
- a component matches a leading `.` only when it starts with `.`;
- `**` as a whole component matches any depth of non-hidden directories without following symlinks;
- a pattern with no match stays literal, and an argument starting with `-` never expands;
- matches are sorted and resolve under the stage's `cwd`, in the worker's private branch whenever the call runs there;
- a path the call's boundary cannot read before any grant, including the control plane, is not a match; a later grant never widens what a pattern named.

One pattern may match at most 1,000 paths and one plan may examine at most 50,000 directory entries. Exceeding either returns `COMMAND_GLOB_BUDGET_EXCEEDED` naming the pattern; nothing is truncated. Redirection targets and environment values never expand.

Working directory and environment are per-call inputs; there is no mutable session shell state whose hidden `cd` or export changes later commands. Structured I/O and background handles replace shell idioms that would obscure resource lifetime: a stage that becomes long-running returns a handle, and output and stop use explicit control tools. Stopping a handle, cancelling the call that awaits it, or stopping the session ends the whole process session the command started, including jobs a shell moved into their own process groups: SIGTERM first, then SIGKILL for anything still running two seconds later.

A settled foreground result carries the last 8 KiB of screened output as `tail`. When the process wrote more, the result says so (`truncated`, `original_tail_bytes`) and names `wire_spill_path`, a host-data file holding every retained byte, readable by line with `read` `offset`/`limit` or with a native utility in a command program. A redirect into the tree is never needed to see the rest. An installed program cannot open that file: confinement denies the state tree and the bytes are compressed at rest, so it receives them from a native reader (`cat tool-output/<hash>.txt | program`, or `cat` redirected into `$scratch`).

A confined result also lists `sandbox_refusals`: each operation the kernel refused the invocation's processes, with its target, process, count, and the capability that would admit it ([Denials are legible](security.md#denials-are-legible)). A running result and `command_output` list the refusals so far; a finished one lists the settled record.

A run can fail for a reason its exit status does not carry. The foreground result, `command_output` for a job, and the job's completion then state `exec_failure` with a `kind` (`redirect_commit` when redirected output did not land, `stage_launch` when a later stage never started, `run` otherwise) and the error as `detail`. Such a run is never `ok`, and a verification check that ends this way fails. A timeout is reported by `termination_reason`, not here.

Non-interactive external programs receive pipes rather than a terminal. Their
default environment sets `TERM=dumb`, `PAGER=cat`, and `GIT_PAGER=cat`, and drops
ambient `COLORTERM`. This avoids pagers and automatic terminal color; explicit
program options still control their output. Interactive terminal sessions keep
their terminal setup.

### Command job lifecycle

When offered, `command(until_complete=true)` parks the originating call if its program outlives the inline budget, then resumes that call with the terminal result. Use `wait(until_complete=true, conditions=...)` to follow handles you already have.

A bounded foreground command may settle with captured output. A long-running command becomes a durable job reference with process-local control: spawn under the compiled confinement profile; record the handle and `owner_ref`; expose bounded output reads and an explicit stop action; settle on exit, stop, session teardown, or interruption. The host stops only processes it launched; process discovery by command-line or binary name is never authority.

`command_stop` reports `stop_requested` separately from `running`. Request stop once, then wait or read the handle until it settles; a kill request is not proof of exit.

### Wait

`wait` parks the calling agent without occupying a worker slot. A wait has a bounded timer backstop (60 seconds by default) and may subscribe to role-appropriate host events, exact process handles, an HTTP status range, or an exact loopback port. The published schema is pruned to the calling profile, so worker-only roles never receive coordinator-only event kinds.

For a known command or watch, `wait(until_complete=true, conditions=[{"kind":"process_done","handles":["<handle>"]}])` or `{"kind":"watch_match","handles":["watch-1"]}` requires exact handles owned by the caller and wakes on the first selected completion, loss of process ownership, terminal watch settlement, or kernel refusal no earlier result showed. A `next_worker_done` condition may likewise name task ids in `handles`; other workers finishing do not wake it. A refusal settles the condition with `outcome: refused` while the job keeps running. Every process wake carries the host's report of the job: how it ended, or what was refused, with the recovery guidance that applies. An omitted `timeout_ms` takes the call mode's default (60 seconds, or 1,800 seconds with `until_complete`) whatever the conditions; pass `timeout_ms` for an explicit backstop. Reaching `timeout_ms` ends only the `wait` call and leaves selected watches live. The host reconciles process and watch state without periodic model turns, including exits before subscription and unavailable handles after restart. `resume=true`, restart recovery, and host re-arms keep both the conditions and the deadline mode unless explicitly replaced. `scan_done` concerns scans the session requested; automatic scans of the same tree neither hold it open nor wake it. A denied HTTP readiness destination ends the wait with `HTTP_REQUEST_HOST_DENIED`; it is not disguised as a later timeout.

`watch` registers 1–8 condition alternatives asynchronously while the caller continues working, returning a `watch-<n>` handle, effective `expires_at`, and a reusable `{"kind":"watch_match","handles":["watch-<n>"]}` object for `wait`. `watch_control` provides read-only `inspect`, `set_delivery`, and idempotent `cancel`. The first time a match is claimed for a destination that shows it to a model (a request block, an ambient wake turn, an immediate `wait`, or a settled wait lease), the host mints one `watch_match#N` receipt in the owning session's ledger inside that claim transaction and stores the handle on the match so retries, releases, restarts, and replays reuse the same handle. Request blocks and ambient wake turns tag each row as `- [watch_match#N] watch-<k> [source/outcome]: {…}`, immediate `wait` results lead with `[watch_match#N]` and list the handles in `evidence_handles`, and parked `wait` resumes lead their wake text with `[watch_match#N]`.

A wait lease is durable: it persists the addressed session, optional worker job, active profile, optional deadline, conditions, and exact loopback ports, and restart reconstructs subscriptions and probes. The first condition or deadline settles it. Worker waits return through the durable worker queue, coordinator waits keep coordinator workflow gating, and direct agent modes re-enter the same session. Delivery uses the lease id as an idempotent receipt; live delivery retries with bounded backoff, and restart recovery can replay a settled wake without duplicating an admitted one.

A foreground `command` program that has not settled or parked after 30 seconds returns `state: running`, its `program_id`, and a session-scoped `handle`. The original program continues in order: later statements do not start early and nothing is replayed. Load `command_output` to inspect retained output by cursor and `command_stop` to stop that program and the `&` jobs it started; a stop that interrupts a waiting foreground reports how many jobs ended with it (`jobs_stopped`). Its final bounded program result is appended to the output, including refusal details and retained-output references. This handle uses the existing background-job capacity, output retention and stop lifecycle; if registration fails, the host interrupts the original program. Running is not a successful check or evidence of service readiness. Use terminal tools for interactive input.

A `command` call whose program is only waiting parks on the same lease. The evaluator reports a typed wait state when every live statement and job is blocked: the waiting statement, the earliest timer wake, and exact job handles. A known wait whose next wake falls more than ten seconds after that wait starts settles as `parked` with the waiting statement as its reason. Job-only waits park once the call's initial ten-second budget expires. Short polling intervals remain inline even when the program spans several intervals. Its turn ends and releases the worker slot, while the program keeps running under supervision; the lease subscribes to `program_done`, which only the host arms, and the program's end resumes the turn with exactly the result an unparked call returns. Shorter waits stay inline. A program runs until it finishes, until it is interrupted or stopped, or until its session ends; agents choose no deadline. `command_stop` on its handle and the session's end also end the `&` jobs it started. Anything else that ends the wait interrupts the program at its waiting statement while its `&` jobs keep running: user input or a stop of the turn opens the next turn with the interrupted result, and a replacement wait does the same. A restart cannot resume a program, so recovery resolves its lease with the program's receipts, interrupted, and the turn resumes with them; nothing is replayed.

Coordinator wakes retain their event identity, target, batch, and workflow revision while queued. One consumer drains a session's queue; each successful model request acknowledges the facts captured for it, and failed requests do not consume wakes. A matching event settles the lease and delivers its result even when optional workflow gates would suppress an ambient turn; a fresh permitted workflow interruption ends the lease before model execution starts; unrelated process events leave the selected handle's wait armed.

### Verify verdicts

`verify` and eligible command subsystem owners state a structured terminal source verdict bound to the workspace generation they checked. Consumers read that receipt fact; they do not search stdout for “PASS.”

A running, failed, stopped, timed-out, stale, or boundary-refused check cannot pass an explicit workflow test gate. `unverifiable` records a boundary refusal; other failures in the same run remain diagnostic evidence. Routine completion and worker promotion use validation as advisory information, not an admission requirement.

A selected project command is a default. Bare `verify()` runs it, while `command(verification: true)` nominates a targeted check. An identical selected command counts through either tool, with the same capability request and approval semantics. `declared_command_match` records identity, never success. Foreground and background checks carry launch-time source identity and one terminal check id, so duplicate receipts cannot spend the recovery budget twice.

---

## Capability request

Some command and terminal actions need authority that cannot be inferred from argv alone: an external write root, protected read, local listener, loopback connection, direct IP route, mediated destination, named host resource, process control, OS credential store access, or host execution. Terminals take neither direct IP nor the execution capabilities (`process_control`, `credential_store`, `host_execution`), because a held session outlives the invocation they would bind to. The model declares that need in structured `capability_request` fields before spawn. The host validates whether the current surface can provide it, builds an approval plan where appropriate, and compiles the resulting authority into the execution boundary.

Declaring a capability is not receiving it. Unsupported, unavailable, or denied requests fail before the effect starts. A reusable grant matches typed facts and current confinement, not similar prose or program names.

### Mediated SOCKS environment (`socks_proxy`)

`socks_proxy` on `command` provides proxy environment and broker routing for a program that can honor it. The broker observes destinations before dial and may hold a connection for approval. Software that ignores the proxy receives no fabricated destination evidence; if direct network authority is separately requested, the approval and reporting say that the destination may be unobserved.

---

## Interactive exec (PTY)

The host composes command launching, terminal interaction, captured output, and process lifetime as separate services over one synchronized process table. Terminal operations use the terminal service; output screening and publication use the output service; awaiting, stopping, index-watch transfer, and session teardown use the lifecycle service. Shared admission and process state keep launch, shutdown, and completion atomic across these services.

Terminal execution has two intentional lifetimes:

- `command` with `terminal_capture` runs one exact process in a sealed PTY, returns its settled virtual screen, and creates no mutable terminal handle. The capability request and the captured screen therefore describe the same reviewed action; this is the terminal-proof path for non-interactive programs and direct-network actions. Keep captures to one argv line and read `exit_code` from the result; for sequences or pipelines, omit `terminal_capture` and capture the final program separately.
- Interactive terminal tools manage one held PTY as a session resource when the caller must send input or observe multiple states: open with frozen argv, cwd, environment, confinement, and initial capability; send bounded input; read bounded stream output; capture a final screen or semantic snapshot; close explicitly or at session teardown.

Authority cannot be widened after the process starts. A held terminal cannot carry one-action direct-network authority across turns; use a sealed `command` capture when the same process needs both that authority and terminal evidence. A later network or listener need requires a new process opened with that compiled boundary.

PTY input is sensitive by default and is not echoed into observer projections as ordinary output. Sealed captures and held-terminal snapshots produce terminal surface evidence, distinguishing grid state, raw log, and optional visual artifact, so each claim cites the correct evidence shape; flat command output remains command evidence. Held processes inherit the same project, grant, signal, and egress constraints as other command effects.

---

## HTTP actions

HTTP runs as `curl` in a `command` program. The native HTTP owner (`http_request` in the catalog and in approvals) serves it: pinned-hop transport, egress approval, loopback and socket authority, and the outbound-secret boundary are the same for every first-party HTTP operation, and it inherits no research extraction or caching. `wait` handles repeated readiness checks so an agent does not rebuild polling with request loops.

The owner receives the request curl assembled: URL, method, ordered headers, an explicit `Host`, one body (`-d` text or `-F` multipart parts, up to 32 MiB in memory), basic or bearer credentials encoded by the host after secret substitution, a redirect policy, a deadline, and an optional unix socket. File cookie jars use `-b` and `-c`. A managed cookie jar named with `--managed-cookie-jar NAME` follows the chat or project scope and checks cookie release on every hop. Use `--managed-token-jar NAME` with repeatable `--capture-token NAME=json:PATH` or `NAME=header:FIELD` to capture response values. Inline headers and body text accept `{{token:NAME}}` and `{{cookie:NAME}}`. Managed transfers decode responses before capture and screen delivered bytes.

`--unix-socket` names the socket the request travels through, absolute or relative to the project. The socket is the destination: the executor reviews it as exact socket authority before the owner runs (the same subject `capability_request.socket_paths` gives a command), the URL supplies only the request path and `Host` header, a redirect to another origin is refused, and the retrieval label and the outbound-secret recipient name the socket ([local sockets and daemon authority](security.md#local-sockets-and-daemon-authority)).

Redirects under `-L` follow RFC 9110 method rewriting (303 becomes GET, 301 and 302 rewrite POST to GET, 307 and 308 preserve method and body). Caller headers drop when the origin changes, and a cross-origin hop that would re-send the body fails: those bytes were screened against the declared destination. Each hop records the URL that answered, its status, and where it pointed.

Failures separate what a retry can fix from what it cannot. A bounded body, a refused redirect chain, and an unusable declaration are permanent (`internal/outboundhttp` typed faults); a dial, a reset, or a deadline stays retryable. A transfer that stops mid-download is a transfer failure, not a failure of its sink.

Two facts reach the agent after the exchange. A request that reached a loopback port held by another chat's process, or by a container that does not match, raises `HTTP_REQUEST_LOOPBACK_OTHER_SESSION` with the holder. A remote GET whose HTML body the program printed as its own output raises `HTTP_REQUEST_WEB_PAGE` when `fetch_url` could read the page this turn; a page piped to another stage or written with `-o` raises nothing.

`curl` keeps its own spellings on that owner. `--cacert` and `--capath` add a bundle, read through read authority, to the trust of that one request; `-E`/`--cert`, `--key` and `--pass` attach a PEM client identity, and an encrypted PKCS#8 key opens with a passphrase that may be a managed secret reference and is never echoed. The identity belongs to the request's origin: same-origin redirects keep presenting it, and a cross-origin redirect keeps the added trust but offers no certificate. Verification has no off switch: `-k` refuses with `COMMAND_TLS_VERIFICATION_REQUIRED` even beside `--cacert`, and `--cert-type` accepts only `PEM`. `-T` uploads a file's exact bytes, or stdin with `-T -` (as `-d @-`, `--data-binary @-` and `-F name=@-` read stdin), and the receipt carries the sent body digest beside the received and emitted ones. `--resolve` and `--connect-to` change only where a hop connects: the override address passes the same address policy and loopback authority as a URL naming it, while the URL host stays in place for SNI, `Host`, cookies and the outbound-secret recipient. `-v` writes curl's `*`, `>` and `<` lines from the owner's observations of each hop, with `Authorization` and `Proxy-Authorization` shown by scheme alone and the rest screened at model delivery like any stderr. `--fail-with-body`, `-r` and the `-w` timing, peer, protocol, redirect and size variables report what the exchange observed. `-x`/`--proxy`, `--noproxy` and `--retry` stay unsupported because egress is mediated and HTTP is never replayed. An unsupported form refuses; it never falls back to an installed curl, which runs outside this owner and is selected only explicitly with `external -- curl`. Every file curl reads or writes is a reviewed path target, including `--cacert`, `--capath`, `-E`, `--key`, `-T`, `--json @file`, `--data-urlencode name@file` and `-F name=<file`. Managed secret references reach only curl's request slots ([secrets.md](secrets.md)).

## Web research sources

`web_search` and `fetch_url` are document-research tools whose availability depends on the session's web-research setting and effective provider catalog. `fetch_url` is a read-only source reader: it extracts readable text, maps and pages cached bodies by line, and screens images before perception. Compact JSON is re-indented for paging. Portable `curl` through `command` handles raw HTTP transfers and file downloads, with its normal effect admission and destination write boundary. The `mode` and `dest` arguments are retired; callers use `curl` for those operations. Stored fetch receipts retain their original meaning.

Direct search uses a catalogued set of keyless sources with declared roles, pacing, and normalization; user-configured providers join the effective set according to settings. Provider ids, endpoints, and enablement live in the generated catalog (`lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml`), not this page.

Web research opens its preferences and credential namespace from explicit storage resources. Missing preferences use defaults; unreadable or malformed preferences fail opening without replacing the file. Credential opening loads existing encrypted values and reports vault errors. Runtime composition selects platform paths; isolated tests use temporary resources through the same constructors.

Each web research runtime constructs a provider Registry, a Discovery scheduler, a Crawler, and a fetch budget. Interactive searches and warming share its discovery admission, crawl pacing, robots cache, and site indexes; independent runtimes have separate provider, search, and crawl caches and limits. Provider repair invalidates only that runtime’s affected state. Production exchanges use the bounded outbound HTTP door with per-operation egress and secret screening. Active host gates survive cache eviction, and canceled requests release their exact reservations. Tests construct isolated resources instead of replacing process transport or resetting shared state.

Search results are untrusted inbound content. Provider text is normalized at one fan-in, provenance is retained, and fetched bodies are marked as data before entering model context. Outbound destination and secret policy still apply. Caching and pacing are explicit and bounded: a cached result states that it is a repeat, and provider cooldown does not turn one failure into a permanent absence. Privacy behavior and the outbound inventory are in [Privacy](privacy.md).

### Shared operation invocation contracts

The registry publishes one immutable operation declaration with the existing schema, owner/lifecycle contract, OAR identity/rejection contract and selected command forms. Lookup is discovery, not permission: the evaluator binding checks the invocation's frozen offered definition digest before invoking the complete typed owner API. Each child still requires its own host effect admission; an outer command permit is insufficient. The evaluator settles each producer independently and publishes staged destinations only from complete eligible results.

Program, static node and dynamic execution identity are distinct. Loops allocate fresh execution ids, held approvals retain their exact execution and prepared input, and a new invocation allocates new ids. Actor, session, addressed scope, source unit/span and catalog digest are explicit. Source pins describe computation inputs. Delivery mappings describe exact source ranges represented in a response actually delivered; one cannot substitute for the other.

Producer results separate ordinary status, typed terminal/host-stop facts, completeness and publication eligibility. Status one from complete grep/diff can be eligible; status zero with partial output cannot. Accepted document edits expose saved publication and publication errors separately. Progress, child effects and process aggregate settle independently. Workflow and grounding project remaining obligations from authoritative facts. [Record classification and retention](compatibility.md#portable-command-records) govern persistence and wire producers.

### Command schema and guidance

`command` is offered on the routine floor across coordinator surfaces and bundled profiles. Read-only surfaces declare `command_effects: [read_only]` and admit read-only native utilities and pipelines. Domain source tools remain loadable where the profile offers them; routine operations run only through command. Native `CMD --help` runs through the admitted owner and returns the catalog's `CommandSpecification.Help`.

Stock coordinator surfaces and worker profiles offer `python` alongside `command` on the floor, including in Ask. Both take their effect limits from the current profile, posture, and surface. In read-only turns, Python can run inline code, modules, and workspace scripts and read the permitted files. Its execution boundary refuses workspace writes, host subprocesses, and network operations.

Use `requests.get(url, auth=("admin", os.environ["NAME"]))` to authenticate through the native HTTP owner. Python keeps the reference. Each request to loopback HTTP uses the review or grant for its target port. To follow a redirect to another loopback port, set `allow_redirects=False`, inspect `Location`, then request the intended target directly. Streaming responses decode gzip and deflate and screen echoed credentials before the guest reads the bytes. The timeout bounds each wait for the response head or more data. Pass upload bodies as bytes or text. Generator and open-file bodies raise `requests.RequestException` before dispatch.

The schema describes ordinary bash programs, including pipes, `while` and `until` loops, brace expansion, variables with assigning defaults such as `${PORT:=8080}`, functions, command substitutions, here-documents, here-strings, redirects and background jobs. Brace expansion is bounded by `expanded_fields` at admission, and a here-string counts against `here_document_bytes`. `timeout` and `nohup` dispatch their command exactly as a reached command, with its own receipt and confinement. `timeout` expiry signals the external process through program supervision (KILL after `-k`) or interrupts a native operation, and returns 124. `time` and `time -p` report on stderr with processor time from reaped external children; a report that counted native operations as zero sets `cpu_time_unmeasured` in the result. `ulimit` reports the limits external children receive and sets soft and hard limits for later children of the same call only, from the per-resource capabilities the platform's resource-limit owner declares; a limit the platform does not provide is refused. Native utility grammars accept their declared GNU and BSD forms. External toolchains use the process launch and confinement owners. Per-call guidance renders attached roots, the current directory, available effects and output delivery from structured host facts.

When every live evaluator activity is blocked, `sleep`, shell `wait` (`wait`, `wait %N`, `wait PID`), `timeout` and `read -t` report their timer deadlines and exact job handles to the shared wait lease, so a long wait parks the call as described under wait leases. Polling loops run each probe between full sleep intervals; no readiness event wakes a sleep early. A timed read keeps its partial input and returns 142 on expiry, and `read -t 0` reports whether input is ready without consuming it.

| Surface | Source |
|---|---|
| Tool arguments and capability requests | `platform/tools/schemas/command.yaml` |
| Syntax, utility forms, help and limits | `platform/tools/command-language-v1/*.json` and their generated catalog |
| Per-call guidance | `platform/shared/partials/command-surface.md` |
| Available command effects | `platform/host/coordinator-surfaces.yaml` and `platform/tools/profiles/*.yaml` |

OAR policies select the actual operation and typed rejection facts. A host refusal preserves the results already produced and identifies the stopped execution. Source pins describe computation inputs; only confirmed delivery of mapped source bytes establishes observation evidence.

---

## Portable command cutover inventory

The [command disposition catalog](../lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/dispositions.json) records how each stock tool or operation is exposed. Each entry names the responsible subsystem in `owner`, the tool surface in `disposition`, and the available command spellings in `command_forms`. To look up the replacement for a retired tool name, see the `tools` entries in the [agent-public retirement registry](../schemas/agent-public-retirements.json). Host process controls, Git mutations, and conversational document edits retain structured tool forms alongside command forms.

The current command entry parses and admits ordinary bash programs, dispatches cataloged utilities natively, and launches other programs through confinement. It returns child output and status, effects, a program receipt, and typed host refusals. Utility errors retain bounded stdout and stderr diagnostics with the utility's exit status. A withheld redirect records `output_withheld` without claiming the write owner ran. Verification verdicts apply to the submitted program; bounded `nonzero_executions` preserve earlier child statuses even when a later statement succeeds. OAR renders host decisions from typed facts; it does not classify a command by reading its output. The stopped statement's shell-voice stderr accompanies the structured refusal, and earlier child results remain available. The [feedback contract](agent-tool-feedback.md) and [command language](../lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/) define those surfaces.

| Area | Current path and cutover decision |
|---|---|
| Native utilities | `internal/toolhost/command_programs.go` composes literal, mutation, query, search, text, host-environment, Git, and HTTP operations. The catalog accepts common GNU and BSD spellings. Unsupported syntax is a typed admission refusal; utility option and input errors use native status and stderr. |
| External programs | The command program's process launcher applies the configured confinement and capability decisions at launch. A utility gap that falls through to an installed binary records `native_gap` for repair in the corresponding utility branch. |
| Results and receipts | Invocation records identify program and child executions, source pins, delivered ranges, effects, completeness, and host-stop facts. An incomplete result cannot become successful evidence merely because one child exited zero. |
| Approvals | Host decisions use structured operation and effect facts. Balanced cards and recommended options follow [authorization](authorization.md) and [security usability](security.md#security-usability); this cutover does not change their frequency. |
| Guidance and workflow | The command schema, per-call prompt, OAR policies, and workflow consumers use the current tool surface. The final live request capture must confirm rendered wording and model selection on the rebuilt composition. |
| Routine tools | `command` is on the routine floor. Routine file, search, query, Git inspection and HTTP operations have no callable registration or profile offer. Their contracts remain available for command admission, receipts, approvals and historical decoding. Domain tools and conversational edits keep their structured surfaces. |

### Command output publication

The host screens aggregate output and retained child diagnostics before storing them. It seals the custody facts for the program and commits both session and chat provenance in one transaction before publishing output. Source observations record the ranges actually delivered. A child can finish with visible effects while final output publication is still pending.

If the host restarts after the publication is sealed, recovery uses the retained bytes and the recorded facts to finish publishing. It does not run the program again. Live background process streams follow the separate process observation contract.

### Source-index behavior

A ready index accelerates the parts of a query it can prove current. The native `grep` and `rg` paths consult exact-revision Bloom filters per walked file; uncovered, changed, out-of-scope, still-indexing, symlink, and otherwise undecidable files are read live. The source-index coverage change in #1466 makes native survey and listing combine indexed covered entries with live directory reconciliation, including additions and deletions. `find` currently walks and stats live entries because its expression and traversal semantics require current filesystem facts beyond the safe index projection. Native search tests and #1466 exercise mixed indexed and live scopes through direct tools and the `command` entry. An index miss is never evidence that a live area is empty.

### Qualification and default cutover

The stock profiles and coordinator surfaces use the command environment for routine work. Its disable control refuses new program dispatch and settles its live work; it never sends a program to a shell as a fallback. Named operation contracts retain their authority, approval and history meanings after their standalone schemas leave the offered roster.

Focused tests establish the changed registry, catalog and runtime contracts on their recorded source. GitHub CI checks each PR; a local composition supports direct human command testing and application validation with the shipped prompts. Historical run-3 results remain diagnostic evidence. A local development build does not establish installed macOS/Linux qualification, and Windows-host qualification remains pending. No release is part of this cutover.

### Selected verification programs

`verify` retains the selected-project-check contract and runs the same Bash
program language as `command`. An omitted command resolves the selected check;
a different command is refused while a selection exists. Targeted checks use
`command` with `verification: true`. Native operations and external launches
keep their own effect admission, while the initiating receipt remains `verify`.
Background jobs retain that initiating tool, call ID and root session through
completion and output publication.

Verification program results use `result_version: 2`, the command program
status/output fields, and an `outcome` only after settlement. The outcome remains
`passed`, `failed`, or `unverifiable`, bound to the source captured before the
check starts. Running jobs provide no premature verdict. Historical argv-runner
results remain unchanged in stored receipts; their stage/tail fields are not
reinterpreted. Shell source carries environment assignments, redirections,
pipes and background jobs instead of separate argv-runner options.
