# Vendored dependencies

Every folder here is a named release plus our patches.
[provenance.yaml](provenance.yaml) names both, and `./task test:contract` takes
the patches back and compares the rest with the digest of the release. A change
in a folder therefore needs its patch written again. From the repository root,
with the unpacked release (`go mod download` leaves it in the module cache):

```sh
name=gotreesitter
release="$(go env GOMODCACHE)/github.com/odvcencio/gotreesitter@v0.52.0"
work="$(mktemp -d)" && cp -R "third_party/$name" "$work/b"
(cd "$work/b" && find . -type f) | while read -r f; do
  if [ -f "$release/$f" ]; then
    mkdir -p "$(dirname "$work/a/$f")" && cat "$release/$f" >"$work/a/$f"
  fi
done
(cd "$work" && git diff --no-index --no-prefix --no-renames --full-index --binary a b) >"third_party/$name.patch"
```

After a change in `gotreesitter/` also run `./task codegen:parser-version`.
`regexp2/` has two patches: `go-posix.patch` holds `syntax/posix/parse.go`
against the Go release, `regexp2.patch` everything else. After a change to a
patch in `mlx/`, renew its digest in `mlx/pin.json`. `tree_sha256` changes only
with the release or the selection of files; a failed check prints the new value.

## Parser dependency

`gotreesitter/` contains the complete Go module source for
`github.com/odvcencio/gotreesitter` v0.52.0, commit
`2295871057f860598a006d6068588a6303fefb02`.

Upstream module checksum: `h1:/CpWH3r0A7BbsM0jiKVn3s0/ZrzoOYZvXC0Kd/4Meww=`.
The upstream license and source notices remain in the module directory.

The upstream Git ignore files are omitted so all module files remain visible
to this repository.

The copy itself is the record of the modifications; compare it with the released
module to see them. `ParserRevision` in
[`revision.go`](../lycaon/internal/tsparse/revision.go) holds a digest of the
copy, and a test asks for the new value after each change to it.

The Swift table is generated from
[`swift_grammar.go`](gotreesitter/grammargen/swift_grammar.go), which departs
from the upstream grammar where that misreads valid Swift: operator precedence
follows the language, and a member, call or trailing closure belongs to the last
operand. Where the table alone cannot decide, `conflict_policy.go` does from the
open tokens: a brace in the header of a statement opens its body, elsewhere a
closure. No pass rewrites a Swift condition or its source. Integer generic
arguments, embedded feature flags in `#if`, and a modifier word as the operand of
`consume`, `copy` or `unsafe` are still misread.

The PowerShell grammar requires a statement in its program production, rejecting
valid scripts containing only comments or whitespace. The local compatibility
pass supplies that empty-program production only when the existing tree proves
every non-whitespace byte belongs to a clean comment. Missing nodes, executable
tokens, unterminated comments, and uncovered non-whitespace bytes retain their
errors. Regression cases live in
[`comments_test.go`](../lycaon/internal/scan/sourceview/comments_test.go).

TypeScript and TSX finalization stays inside the active parse whenever a timeout
or cancellation flag is set. The upstream lazy finalizer creates a new parser
without those limits, so deferring it would escape the caller's budget.

C# recovery parses a statement or member again inside a synthetic class. An
unfinished block then takes the closing brace of that class, and the recovered
node ends past the source. Such a node is refused, so the text stays an error.

The Cairo grammar blob (`grammars/grammar_blobs/cairo.bin`) and highlight query
are repinned from `https://github.com/amaanq/tree-sitter-cairo`
(`6238f609bea233040fe927858156dee5515a0745`, which did not parse Cairo 2
`visibility_modifier` / `pub` declarations) to the official StarkWare Cairo
grammar `https://github.com/starkware-libs/tree-sitter-cairo` (Apache-2.0),
commit `638b096f276196e0e201970f39f665c2e4613b0d`:

- `src/parser.c` SHA-256: `2fb592fda7bcad7f97e52c2c7bf5e41a715eb2fc2b4139737b8fb05b08ccf1c4`
- `queries/highlights.scm` SHA-256: `231ba765fbcb4bb313836196b988de0ec896fd0cef713dc7bc26cbc356776c02`
- Compiled with `go run ./cmd/ts2go -input <parser.c> -output <out.go> -package grammars -name cairo`
  yielding `grammar_blobs/cairo.bin` (2075 states, 250 symbols, no external scanner),
  SHA-256 `470a316a0b884aa48763286a6ef4462985763f277f92640fcc7829fbdad52dc9`.
- Removed the obsolete `amaanq/tree-sitter-cairo` external scanner files
  (`cairo_scanner.go`, `cairo_external_lex_states_gen.go`,
  `z_subset_scanner_register_cairo.go`) and updated `languages.lock`,
  `languages.manifest`, `grammar_updates.json`, `registry_builtin_gen.go`,
  `z_subset_registry_register_cairo.go`, and `zzz_scanner_attachments.go`.

Tables made from an original grammar keep the parse versions in the order of the
C runtime, with its limits and its rules for joining them. Each node of the stack
carries the best dynamic precedence of the paths to it, as in C. Tables from
`grammargen` (Go, Swift, YAML) rank their conflicts by rules of their own and keep
the older order, and so does an incremental parse, which the product does not use.
One token is still read for all versions; a version whose lexer mode reads the
same bytes as another symbol is dispatched with that symbol, and a version in the
error state whose mode reads nothing there waits, as in C.

Recovery after a fault is that of C wherever the table lists which external
tokens each state takes. HCL and XML got that list from their locked originals,
and HTML, JavaScript and Julia no longer opt out. C++ still does: C calls a macro
line without a semicolon a fault, and many files have one.

The Dockerfile scanner ends a heredoc only at a line that is exactly its word,
after tabs alone for `<<-`, as Docker does, and needs a word after `<<`. The
original scanner ends it at any line that starts with the word.

No recovery drops its fault. When a C++ or Perl declaration breaks off, the pieces
put down at the top level are checked against the table; only a macro before a
declaration is left out of that check. A root keeps an error behind its last
statement, and no pass replaces a broken Swift declaration by a second parse of
its text.

A missing token that is hidden stays in the tree when it is all its parent has: in
Kotlin `val x = }` was read without a fault before. Beside other children it is a
separator that only the grammar asks for, and is left out.

The Kotlin scanner ends no statement at a line comment that a call chain goes on
after (`// c` and then `.map`), as the newest original does.

The Kotlin table is made from the locked grammar with two changes. In
`collection_literal` everything between `[` and `]` is optional, so `@A(b = [])`
is read. In `_class_member_declarations` the `_semi` after the last member is
optional, so the body of `object : B { val x = 1 }` is a class body and not a
lambda. To make it again, change `src/grammar.json` so, run `tree-sitter generate
--abi 14` (0.25.10) on it and give the commit with the new `parser.c` to `ts2go`.
Without the changes the same steps give the trees of the original table.

JSON, PowerShell and Dart are at newer commits of their grammars than in the
release (`grammars/languages.lock`): JSON reads `1e+10`, PowerShell reads
`--name=value`, a bare `--` and `&` at the end of a pipeline, Dart reads
`f.of<Map<K, V>>(x)` as a call. All are MIT as before. Build their
tables with `go run ./cmd/ts2go -manifest <lines of languages.lock> -outdir <dir>
-package grammars -compact=true`.

The work of a parse follows the length of its text, also where the text is
damaged and followed by many blank lines. Upstream reads the same run of text
again for each token that starts in it, walks a nested list again at each of its
levels, and cuts a damaged end from the whole stack at each entry. The copy does
each of these once, and the tokens and trees stay the same. Scanners of
languages use `SkipBlanks`, `SkipBlankLines` and `AdvanceUntilAny` for this.

A parse counts what it reads (`parse_work.go`) and asks its limits by that
amount, also inside a scanner or a reduction, because one step can read much of
the text. A scanner of a stopped parse sees the end of the text.
`text_work_test.go` in `lycaon/internal/syntaxhealth/` holds every grammar to this.

The `parser` CI lane runs the tests of the root package. Tests that need
upstream's repository are not in the copy: the inventory and lifecycle of its
route campaign, and the witnesses kept in its C comparison harness (upstream's
`.github` workflow files still name the deleted campaign test, though nothing
runs them).
`compat_ownership_test.go` leaves out evidence that names files of that harness.

`ImportRef` names its kind with a type, and the generated language data also holds
the extensions of prose languages. `cmd/ts2go` checks the bounds of the tables
that it reads.

The host regression fixtures are in
[`swift_test.go`](../lycaon/internal/syntaxhealth/swift_test.go) and its adjacent
`testdata/swift/` directory. They retain the original source bytes.

To update this dependency, replace the module directory with the verified source
of the selected release, and bring over each modification that is still needed.
Update
`lycaon/go.mod`, its module checksums, and this record together. Run the source
parser regression suites and the repository closeout checks through `./task`.
When an upstream release includes the correction, remove the local replacement
and copy after those checks pass.


## Portable command parser

`mvdan-sh/` contains the complete Go module source for `mvdan.cc/sh/v3`
v3.14.1, commit `a3f0c75d21d918756fa38de8b5d3429efde7948b`.
The release archive was verified against its Go module checksum before extraction:
`h1:bXkhQWNHCs0KZEChF8hYS6FC+T2N9mUZLbQv9blditI=`.
The module metadata checksum is
`h1:syYCoFET8w9tvevxiXUtY8/ICrU+l26jHmhJDra3Vwo=`.
The upstream license and source notices remain in the module directory.

The portable command host uses the selected syntax parser, never the interpreter.
P04 adds bounded parser, brace-classification and static quote-removal operations:
allocation and recursive-entry reservations precede parser growth. Exact selected-tree node/depth admission stays
in the host before constructing its plan; transient parser wrappers are scratch.
`NewAdmittedAllocationBudget` charges ledger growth to the host aggregate in
64 KiB chunks before the ledger admits it; an aggregate refusal is a
`BudgetError` whose `Cause` is the host's typed refusal. An exhausted scratch
budget returns a typed refusal with no partial tree.
The modifications are recorded in [mvdan-sh.patch](mvdan-sh.patch). Only
`syntax.Parse` activates `WithBudget(Budget{MaxBytes: ...})` or the shared
`WithBudget(Budget{Pool: ...})`; other parser entry
points explicitly refuse that option. The host's per-unit ceiling is 64 MiB
from `evaluation_memory_bytes`; the aggregate holds only the ledger's admitted
high-water mark and is released after lowering. All active parse calls,
retained state and old/new host-plan overlap must fit the host aggregate; a
successful parse does not independently grant memory or effects.

The meter reserves payload/backing capacities before `new`, `make`, slice growth,
byte-to-string conversion and diagnostic formatting. It conservatively rounds
allocation payloads and retains old/new capacities to bound allocator churn as
well as live parser payload. Fixed parser buffers count too. Parser, lexer and
arithmetic methods reserve 4 KiB for each active call, including the next-call
prologue, argument spills and call bookkeeping, before recursive body work.
Their selected source uses fixed locals smaller than this envelope; variable
payloads are charged independently. Entry/exit guards use direct deferred calls,
not allocating closure objects per input byte. This is a byte reservation rather
than an extra node/frame-count or grammar-depth limit. Allocator/runtime global
metadata and process RSS are distinct measurements, not represented as exact
per-parser heap measurements.

The private budget abort is recovered by `Parse` and bounded brace classification;
unrelated panics propagate.
Scratch exhaustion returns `BudgetError` with the refused byte reservation and
no partial tree. `syntax/budget_test.go` covers exact reservation boundaries,
valid 8192-node/depth-64/1-MiB units, dense and malformed deep syntax, parser reuse,
unsupported entry points and unrelated panics. The exact selected-tree limits
remain host admission checks before host-plan allocation. These source-level
controls do not establish installed-platform qualification.


`syntax.NewAllocationBudget` creates one invocation-local logical ledger. Pass it
through `syntax.Budget.Pool`, `syntax.ClassifyBraces`, `expand.StaticLiteral` and
host lowering; caller allocations use `ReserveHeap` or `ReserveBytes` before
allocation. `UsedBytes` reports the shared ledger, while `Parser.ScratchBytes`
reports the parser's cumulative charged heap after active frames unwind. Old and
new backing storage remains charged across phases until the source unit is
discarded. The isolated `MaxBytes` parser API keeps independent reservations when
a parser is reused. These are conservative allocation reservations, distinct from
process RSS, allocator-global metadata and the host's retained-program ledger.

`ClassifyBraces` runs the same selected `SplitBraces` algorithm with guarded
allocation. It reports actual unquoted expansion without mutating the input;
malformed and quoted braces retain their literal semantics. `SplitBracesBounded`
returns that split copy for host lowering under the same charges, and refuses a
sequence whose endpoints mix an integer and a letter. Existing upstream
`SplitBraces` consumers remain for the general expansion API and its fixtures.
`StaticLiteral` admits only literal and ordinary single/double-quoted parts;
parameters, substitutions, dollar quotes and tilde/brace expansion are deferred.
It has no environment or filesystem callback. A single pre-sized output replaces
the general expander's fragment-per-escape storage. Both paths share the selected
escape-removal walker, including Unicode escapes and double-quote distinctions;
the host does not implement a second quote grammar. The new fixtures cover a
1 MiB escaped word, malformed brace amplification, detached output, parser reuse,
and a shared parse/quote/lowering allocation at its exact ceiling and one byte over.

`RemoveQuotes` exports that walker for unquoted, double-quoted and here-document
text, reporting which pieces a backslash quoted. The host's program expansion
uses it for quote removal over detached plan words, so escaped glob characters
stay literal; it has no environment, account, filesystem or substitution access.
The general `Config` expander and its pathname expansion remain unused by the host.

To reproduce or update this copy, verify the complete release archive against the
module checksum above, extract it into a clean directory, and apply
`mvdan-sh.patch` with `patch -p1`. The patch includes every modified upstream file
and all added budget/helper/test files; compare the resulting module tree byte for
byte with this copy. Regenerate the complete patch against that verified upstream
tree whenever owned module files change. Review the pinned commit/checksums,
`lycaon/go.mod` replacement and this record together. Run the selected syntax and
expand suites through root `./task test:digest -- mvdan.cc/sh/v3/syntax
mvdan.cc/sh/v3/expand`, followed by the affected host parser contracts. Remove the
local replacement only when upstream supplies all required bounds and semantics.

The ordinary selected-library run is a unit/seed-corpus check. Upstream short-mode
external-shell confirmation, quote seeds requiring the declared Bash version,
unquotable quote seeds, invalid-shell parse/print seeds and unsupported language
variant seeds have separate skip conditions. A passing ordinary run does not
establish reference-shell confirmation, sustained fuzzing, native runtime or
installed-platform qualification. No new helper fixture skips its acceptance.


## Secret detector enumeration

`gitleaks/` contains the selected runtime source subset for
`github.com/zricethezav/gitleaks/v8` v8.30.1, commit
`8d1f98c7967eb1e79cb44ac6241a124e145d2165`.
The release archive was verified against its Go module checksum before extraction:
`h1:PmEvCfVI7ti9dV3s5aMZUY7sS2GxRvG3yzih7E+cS3w=`.
The module metadata checksum is
`h1:rTDwxRjufMKAkhTI/Mijd07nday1yOhf9qywjwz5Irw=`.
The upstream license and source notices remain in the module directory.

The selection keeps the runtime packages, embedded default configuration, module
metadata and license.
The [zero-context patch](gitleaks.patch) records the local changes and additions.
To reconstruct the fork, extract the files that are present here and apply the
patch from that directory using `git apply --unidiff-zero`.

`DetectContext` and `DetectBounded` share the rule, decoding, allowlist and
keyword implementations. Each decode pass folds the fragment using the same
Unicode mapping as the configured keywords. The Aho-Corasick walk records
pattern presence in a bitset. Each rule probes its keyword pattern numbers
through the first hit. Rules without keywords always run.

The bounded entry charges each raw byte examined while sizing the fold. It
borrows canonical input. Changed input incurs a second raw-byte work charge
and one allocation reservation for the full folded byte length, including
replacement runes for malformed UTF-8. The walk charges each folded byte and
each callback. Dispatch charges each rule visit and each keyword probe. Rule
evaluation, decoding and filtering have separate work charges.

A finding carries the selected capture's half-open byte interval in the original
fragment for redaction. Its serialized report retains the full match's line
and column location. The decoder maps capture boundaries through every
replacement layer, protecting the entire encoded unit where the capture falls
inside one. A generic finding yields to a more specific finding only when the
specific finding covers that source occurrence and satisfies the filter's
existing content and rule checks.

`sources.Files` yields every file and folder it cannot read with its error,
where upstream only logs it, and returns the error of a context that ended
inside the last file. The secret scan names those files as gaps.

Complete command-stream projection uses the bounded entry. Its invocation-local
meter reserves storage before index enumeration, decoding, finding growth,
required-rule joins and filter copies. A reserved sentinel distinguishes complete
enumeration from truncation. Enumeration returns unused sentinel reservations
after determining the candidate arrays actually allocated. Refusal returns an
error and zero findings. The bounded location adapter iterates newline positions
to avoid materializing a newline array per rule.

These are cumulative logical payload, allocation and work budgets. Static
catalog storage, regexp engine scratch, runtime metadata, logging infrastructure
and preexisting caller-owned input are outside the meter. The stream caller
reserves its own buffers and the selected detector allowance. The selected
catalog permits two decode passes.

## Native predicate ERE execution

`regexp2/` is the runtime source subset of the already selected
`github.com/dlclark/regexp2/v2` v2.5.1, commit
`0ec61737c1e8483bb16083a916fa9a3bd21f91bb`.
The complete release archive was verified before extraction against
`h1:E5Ug7Dh264W1ymdySmiHNcDG7fmsR307APCE5R07a20=`; its module metadata is
`h1:avUrQvPaLz2DrFNHJF0taWAFFX2C1GMSSoeiqFjcBmU=`.
The upstream license remains included. The subset keeps
root runtime Go sources, `syntax/`, `helpers/`, module metadata and license;
upstream tests, test data, code generation, benchmarks, CI and documentation are
omitted. Synthetic host fixtures exercise the selected bounded entry point.

The P08 patch adds bounded boolean execution of a host-validated POSIX ERE tree.
It does not select the P13 PCRE grammar or expose additional regex syntax.
Existing upstream text parser/matcher entry points retain their behavior.
The patch and exact metering contract are recorded alongside the selected source.

P13 extends the same bounded entry for the command search dialects without
selecting any wider grammar. `CompileMarkedBounded` compiles a host-validated
standard tree once, with numbered captures, Unicode simple case folding for
`FoldCase` literals and host markers: private-use scalars from U+10FF00 that
lower to back references and ASCII-class word assertions (GNU `\<`, `\>`,
`\b`, `\B` and grep `-w` edges) the standard tree cannot spell. Without the
marked lowering every scalar stays literal, so predicate matching is
unchanged. `CompilePatternTextBounded` compiles text the host has already
validated against its declared grammar (pcre-common-v1 for `-P`); it is not a
qualification of the engine's own syntax. A `BoundedSession` meters one
record's steps and allocation across every search of that record, and
`Find` returns leftmost-first spans or, in longest mode, the POSIX
leftmost-longest match with POSIX subexpression offsets: `Stop` keeps the
preferred capture vector (farthest group-0 end, then per group in order a set
group, the earliest start and the farthest end) and keeps backtracking, so
each start explores every path. The metered writer emits no
prefix or atomicity optimizations, which keeps that exploration exhaustive.

P21 routes BRE, ERE and RE2 validated trees through the same metered VM.
`CompileSyntaxBounded` preserves standard-tree captures, flags and literal
private-use scalars; `CompileWordSyntaxBounded` adds ASCII word exclusions
without interpreting pattern scalars as host markers. Record decoding is
admitted before allocating rune/byte-offset arrays. Caller cancellation,
operation steps and allocation bound the selected parser, lowering, writer and
VM. The former `regex_cpu_ms` wall-clock deadline is retired in favor of
`regex_work_steps`; these entry points make no CPU-time guarantee.

The predicate grammar adapter also retains the selected Go1.26.4
`regexp/syntax/parse.go` and generated `perl_groups.go`, with the Go BSD license,
under `regexp2/syntax/posix/`. [provenance.yaml](provenance.yaml) names
the tag and commit. Parser nodes use the standard exported AST types; the grammar algorithm
is unchanged. The narrow patch threads the operation meter through the existing
parser/helper loops, class sort comparisons and growth sites, and reserves
source-bounded recursive scratch before parser entry. This closes the otherwise
uncancelable/unmetered validation step. It does not change standard-library
consumers elsewhere in the host.

The selected POSIX parser eagerly initializes its immutable Unicode alias map
before operation admission. A canceled operation therefore cannot consume the
original `sync.Once` while retaining a partially initialized static map. This
module-static storage is separate from per-operation scratch reservations.

The POSIX source subset also retains the selected `Regexp.Equal` routine from
that same Go release. The parser's existing alternation factoring invokes its
metered form, including scalar and recursive comparisons; it does not escape to
an uncancelable standard-library tree walk. It is the excerpt `Regexp.Equal` of
`src/regexp/syntax/regexp.go`. The equality algorithm is unchanged.

P08 also adds opt-in `ScalarCollation` to the existing shell glob translator and
selected POSIX parser. A collating/equivalence atom names exactly one Unicode
scalar, with identity equivalence and scalar range ordering. Unknown or
multiscalar names are invalid; no ambient locale is consulted. Existing glob
consumers retain their prior behavior unless they select this mode. The
translator's range checks use the actual normalized endpoints. The opt-in change
is recorded in `mvdan-sh.patch`; POSIX parser instrumentation and this profile
are recorded in `go-posix.patch`.

## AWK interpreter

`goawk/` contains the runtime source subset of `github.com/benhoyt/goawk`
v1.32.0, commit `f59bf0db58a7dd3bebcdd64c9bd75ae2ea10932e`, the version the
command language catalog pins for `awk`. The release archive was verified
against its Go module checksum before extraction:
`h1:CK/mnBxGsNqX8hdghPIctl2aGIcwfnhT6sv+9M/bY7w=`. The module metadata
checksum is `h1:jXTQxBxtQ0VsjFqc8dw7tIJj3SDzQN8kcdMq7r83/ZA=`. The upstream
license remains in the module directory. The snapshot omits the command-line
entry point (`goawk.go`), upstream tests, `testdata/`, `docs/` and `scripts/`;
the runtime packages `interp`, `parser`, `lexer` and `internal/...` are complete.

The host embeds the interpreter through `interp.New` and `ExecuteContext` with
no environment, no command execution, no file writes and a file system that
serves only pinned operand captures. [goawk.patch](goawk.patch) adds two
host-facing entry points:

- `parser.(*Program).Constructs` lists `system()` calls, command pipes in either
  direction, `getline` from a file, output redirection and regex literals with
  their statement positions, so the host refuses them before execution.
- `interp.Config.Budget` meters work and allocation. `Step` runs before every
  backward jump, `for`-`in` iteration and user function call, which bounds every
  unbounded execution path; loops test their condition at the bottom, so `n`
  iterations take `n-1` steps. `Allocate` runs before concatenation,
  `sprintf`/`printf` (bounded by literal bytes, widths, precisions and argument
  sizes before formatting), `sub`/`gsub` results, `toupper`/`tolower`, `split`
  and new array elements. `Retain` reconciles the same allocation ledger between
  completed input records against reachable globals, array keys and values,
  active stack values and fields. Fields and substrings keep their actual full
  backing string in the existing value owner; assignments, calls and returns
  preserve it. New map keys are detached before insertion. Concatenation owns
  its new bytes. Dead stack slots are cleared before reconciliation, and map
  entry high-water storage remains charged after deletes. Shared backing strings
  can be conservatively counted more than once. Temporaries within one record
  still share the allocation ceiling; there is no cumulative input-byte ceiling.
  The host reserves fixed interpreter/scanner capacity before execution and
  admits variable storage through the same program working-memory account.
  These logical reservations are distinct from a process heap/RSS ceiling.

GoAWK regexes use Go's RE2 syntax with leftmost-longest matching (`Longest()`
on every compiled regex, upstream). That is not POSIX ERE: the host refuses
regex literals that use RE2-only syntax (Perl classes and assertions, `(?`
groups and flags, lazy quantifiers, `\Q`/`\E`, `\C`, `\x`), and dynamic regex
strings follow the same RE2 grammar. Submatch choice within a leftmost-longest
match follows Go, not POSIX subexpression rules; `awk` exposes only `RSTART`
and `RLENGTH`, which are whole-match facts.

To update this copy, verify the release archive against the module checksum,
extract the same runtime subset into a clean directory and apply `goawk.patch`
with `patch -p1`. The patch carries every modified file and the added budget,
inspection and test files; regenerate it against the verified subset whenever
owned files change. Review the pin, `lycaon/go.mod` replacement and this record
together, then run `./task test:digest -- github.com/benhoyt/goawk/interp
github.com/benhoyt/goawk/parser ./internal/tools/native/textutil/`.

## jq engine

`gojq/` contains the library source of `github.com/itchyny/gojq` v0.12.19,
commit `b7ebffbfc038677520df0bae4c8c2d877f88ffea`, the engine behind the structured `jq` and `jq_edit` tools and the `jq`
command. Upstream module checksum:
`h1:ttXA0XCLEMoaLOz5lSeFOZ6u6Q3QxmG46vfgI4O0DEs=`; module metadata checksum:
`h1:5galtVPDywX8SPSOrqjGxkBeDhSxEW1gSxoy7tn1iZY=`. The upstream license
remains in the module directory. The snapshot omits the command-line
packages (`cli/`, `cmd/`), `_gojq`, `_tools`, the Docker and Make files,
`go.dev.mod`/`go.dev.sum`, hidden files, and the upstream tests that build
query inputs from Go maps (`compare`, `compiler`, `encoder`, `option`,
`option_module_loader`, `preview`, `query` and `type` tests); the remaining
upstream tests run unchanged. `go.mod` lists only the library's dependency.

Upstream gojq sorts object keys, normalizes numbers and words errors its own
way. The command language promises jq's results, so
[gojq.patch](gojq.patch) makes the library behave as jq 1.8 does:

- Objects are `*OrderedObject` values that keep insertion order. Parsing,
  construction, `+`, `*`, assignment and `to_entries` follow it; `keys`,
  comparison, `unique` and `-S` output still order keys by codepoint.
  `keys_unsorted` is added. `FromGo` and `ToGo` convert Go JSON values at the
  host boundary (sorted keys for Go maps, whose order is unstated).
- `Decoder` reads JSON input keeping key order and each number's literal in
  decNumber's canonical form, so an unmodified `2.0` prints as `2.0` and `1e3`
  as `1E+3`. Program literals whose text is not their integer's stay literals
  too. Arithmetic is jq's double arithmetic: integer results past 2^53 and
  large literals become doubles, and doubles print in jq's shortest form
  (`1e-05`, `1e+17`, `12345678901234567000`).
- Runtime error messages use jq's wording and its 11-byte value previews
  (`Cannot index number with string "a"`, `Cannot iterate over null (null)`,
  `number (1) and string ("a") cannot be added`). Indexing a string with a
  number is an error, as in jq.
- `MarshalWith` adds jq's output options: pretty layout with any indent
  (including `--indent 0`), `--sort-keys` and `--ascii-output`.

The host adds `debug`, `stderr`, `input_filename` and `input_line_number`
through `gojq.WithFunction` and never configures a module or file loader.
Neither `gojq` nor `github.com/mikefarah/yq/v4/pkg/yqlib` exposes a VM
instruction/step counter hook (`gojq` checks `ctx.Done()` at the top of each
bytecode instruction in `execute.go`), so the host meters host-observable input
and output value transitions against `query_work_steps` and bounds internal VM
evaluation within a single value with the `query_cpu_ms` context deadline.

To update this copy, verify the release against the module checksum, extract
the same library subset into a clean directory and apply `gojq.patch` with
`patch -p1`; regenerate the patch against that subset whenever owned files
change. Review the pin, the `lycaon/go.mod` replacement and this record
together, then run `./task test:digest -- github.com/itchyny/gojq
./internal/tools/native/jq/ ./internal/tools/native/query/`. The query
package's jq goldens were recorded from jq 1.8.1 and its differential test
re-runs them through any installed jq.
## MLX build inputs

`mlx/` holds the checksummed MLX 0.32.4 archives and Metal patch. Bialy
uses the complete `mlx-sys` 0.7.0 crate in
`lycaon/internal/decide/native/vendor/mlx-sys-0.7`. Native generation uses
`mlx-sys` 0.6.0 in the adjacent `mlx-sys` directory. The source commits and
crates.io archive hashes are recorded in `mlx/pin.json`. Upstream notices
and both Rust crate licenses remain beside each fork.

`mlx/mlx-sys.patch` records the native generation fork's changes against the
published crate. The
Bialy fork keeps its corresponding changes in `paintedwolf.patch`.
Cargo tracks the repository inputs and stages the CMake source and
toolchain in the crate's persistent output directory. The shared
CMake toolchain checks the selected crate version and the pinned archives
before FetchContent can run. Both gather bindings supply an absent optional
global scale to MLX 0.32.4. Update the affected crate copy, patch, pin,
notices and its Cargo lockfile together. Verify the offline build and
mismatched-pin refusal for the affected crate through the existing checks.

## NFSv3 protocol dependency

`go-nfs/` contains the Go module source, without `.github/`, for
`github.com/willscott/go-nfs` v0.0.4, commit
`209a01f82ba9283bb36ec312d3908210b0b1cc89` (Apache-2.0).

Upstream module checksum: `h1:1vpOPAdECmoT2KmZ8u+ukO/jfvDjMEUNYhA2F1jGJtI=`.
The upstream `LICENSE` and source notices remain in the module directory.
`lycaon/internal/layeredfs/nfsserver` translates NFSv3 and MOUNTv3 RPCs against
`lycaon/internal/layeredfs` using this pinned module.

[go-nfs.patch](go-nfs.patch) makes RPC errors big-endian, names the missing
program-mismatch reply code so that later codes have their RFC 5531 values, reads
the arguments of `LINK` in the order of RFC 1813 and answers as it describes, and
supports exclusive `CREATE`: the client's verifier is kept in the file times, so
a repeated request succeeds and a second creator is refused.

## Language detection

`go-enry/` contains the library source of `github.com/go-enry/go-enry/v2`
v2.9.6, commit `71719e4bdde528496011d030354a97b7f3ed4ff6` (Apache-2.0).
Upstream module checksum: `h1:np63eOtMV56zfYDHnFVgpEVOk8fr2kmylcMnAZUDbSs=`.
The snapshot omits tests, the command, the bindings, the generators and the
flex tokenizer.

The engine starts itself several times for each confined command. Upstream
builds its word table and compiles every expression before `main`, which was
the largest part of each start. [go-enry.patch](go-enry.patch) does both at the
first use: `data.TokensLogProbabilities` is a function, and `regex.EnryRegexp`
is an expression that compiles itself. Results stay the same.

To update this copy, copy the same files of the verified release, apply the
patch and write it again, then run
`./task test:digest -- ./internal/repoinfo ./internal/confine`.

## fzf fuzzy finder

`fzf/` contains the runtime Go module subset of `github.com/junegunn/fzf`
v0.73.1, annotated tag `d3be1c9bfd547be77995536f0d374dcdfe9929dd`, commit
`ce4bef75954bebd87e0886435bcf8c6904328ab0` (MIT).

Upstream module checksum: `h1:Ni9jaVMxsehcx9IwJ4ZAL/sr2c4dOEg1DHIAwPUVlyo=`.
The upstream `LICENSE`, `src/LICENSE`, and source notices remain in the module
directory.
Module dependencies pinned in `lycaon/go.mod` for this runtime are
`github.com/junegunn/go-shellwords` (MIT, splits option files and
`FZF_DEFAULT_OPTS`), `github.com/rivo/uniseg` v0.4.7 (MIT, Unicode
grapheme/width data), `github.com/charlievieth/fastwalk` v1.0.14 (MIT), and
the Windows terminal packages `github.com/gdamore/tcell/v2` v2.9.0 and
`github.com/gdamore/encoding` v1.0.1 (Apache-2.0).

[fzf.patch](fzf.patch) holds every change to the copied files:

- `src/algo/algo.go` replaces mutable package-global scoring tables with
  immutable `*Scheme` values initialized once per scheme (`default`, `path`,
  `history`) from pristine defaults. `algo.SchemeByName` returns one of them
  without mutating package state. `algo.Init` only selects the one that the
  package-level functions and upstream's own `Run` use.
- `src/result.go` and `src/pattern.go` pass per-invocation sort criteria and
  `*algo.Scheme` through pattern compilation and scoring instead of reading
  package-global `sortCriteria` or package-level `algo` functions.
- `src/options.go` adds `defaultOptionsWithEnv` and `parseOptionsWithHost` so
  host option parsing never consults ambient `os.Getenv`, `os.Stdin`,
  `os.ReadFile`, `os.Stat`, or history file I/O. It records each option the
  parser reads, with its place in argv.
- `src/hostadapter.go` exports `ParseHostOptions` and `HostMatcher` for
  isolated option parsing, extended query matching, delimiter/field transforms
  (`--delimiter`, `--nth`, `--with-nth`, `--accept-nth`), ANSI handling,
  tiebreak criteria, and per-worker `HostSlab` scratch. A refused argv names
  the option it is refused for.
- `hostassets.go` embeds the shell integration scripts.

To update this copy, verify the release commit and module checksum above,
extract the same runtime subset, and apply `fzf.patch` with `git apply`. Then
run `./task test:digest -- -race ./internal/tools/native/search/...
./internal/commandmode/... ./internal/commandprogram/...`.

## SQLite driver

`sqlite/` is the production source of [modernc.org/sqlite v1.63.0](https://gitlab.com/cznic/sqlite/-/tree/v1.63.0),
commit `65d59984f4cd1416aad39e11a0d25c20e7f190b5`. The complete upstream
module was verified before applying [sqlite.patch](sqlite.patch).

* Module checksum `h1:ClxazqRFNfr7XPHTVLbyzTVz2PjWPz+BfJNu2e8JDMs=`
* Module metadata checksum `h1:Jzjh1mt4s0HuQ0KvtB1LIuHiGRmU2D5pgj8dUhW7/SE=`

The replacement in `lycaon/go.mod` keeps one driver for application storage
and workspace SQL. The patch exposes SQLite's tokenizer and single-statement
prepare metadata, autocommit state, and statement effects. A connection can
report where the columns of the running statement come from. It keeps a scoped
work limit active through prepare, stepping and finalization alongside normal
context cancellation. Workspace connections opt into raw text and a row byte
limit before copying variable-width results. Their private virtual table
registrations must be released after closing all statements and connections.
A staged connection records its row changes with SQLite's session extension
(`session.go`), with rowid recording so tables without a declared primary key
are included, and combines changesets recorded in order.

Connecting a virtual table presents no reads to the authorizer: SQLite reports
the key columns of its declaration as reads of `main`, which the statement never
made.
Ordinary application connections retain their conversions and module namespace.

To refresh, verify the selected release with `go mod download -json` outside
the replaced module. Record its commit, Sum and GoModSum above. In a writable
copy of the verified source, review and apply the patch with `git apply`
from the module root, removing changes already absorbed upstream. After any
change here, write the patch again: upstream plus the patch must equal every
retained file. Retain
`go.mod`, `go.sum`, `AUTHORS`, `CONTRIBUTORS`, `LICENSE*`, `vendor.json` and
all non-test Go files in the root, `internal/`, `lib/`, `pcache/`, `vec/`,
`vfs/` and `vtab/` except the port generator `addport.go`. Include every
platform. Review new packages and embedded files before replacing the
directory. [vendor.json](sqlite/vendor.json) records the upstream generated
library inputs and digest before the local patch adds `lib/lex.go`.

Update the require version and dependency inventory together. Exercise
workspace query admission, cancellation, bounded reads and private registration
teardown, and run the ordinary storage lifecycle and stress suites through
`./task`. Remove the copy and local replacement once upstream supplies the
required controls and both connection modes pass qualification.
