# Test strategy

What proof each test layer supplies, and how the verification queue and the
hosted tiers decide what runs. Gate composition, lanes, capacity and scheduler
limits live in [`scripts/verification-plan.json`](../scripts/verification-plan.json)
and the scripts it names; this page explains why they are shaped that way.

**See also:** [Dev tasks](dev-tasks.md) · [Architecture](architecture.md) · [Docs map](README.md)

---

## Layers

| Layer | Location | Proves |
|-------|----------|--------|
| Unit and component | `lycaon/internal/<pkg>/*_test.go` | One domain boundary with in-process collaborators |
| Integration | `integration` build tag, `lycaon/test/wiring/` | SQLite, assembled managers and the real application graph |
| Contract | `lycaon/test/contract/<domain>/` | Durable cross-tree invariants: wire, generated artifacts, catalogs, package boundaries |
| HTTP journey | `lycaon/test/security/` | Authenticated user-visible journeys through the API |
| Den | `lycaon-den/src/**/*.test.*` | Stores, components, projections, accessibility and client behavior |
| Browser and desktop | `lycaon-den/e2e/` | Complete journeys through the web harness and the Tauri shell |
| Reference userlands and conformance | `lycaon/test/referenceuserland/`, `lycaon/test/commandconformance/` | The command language against real userlands |
| Verification runner | `scripts/verification_tests/` | The `./task` queue, CI planning and release scripts, through bounded subprocess fixtures |
| Performance | `cmd/lycaon-perf`, Go benchmarks | Resource stability, recovery and bounded work at scale; latency is reported, not gated |
| Coordinator benchmark | `scripts/coordinator-benchmark/` | Opt-in paid runs of candidate models, graded on environment outcomes ([coordinator benchmark](coordinator-benchmark.md)) |

A test belongs in the cheapest layer that can prove its promise. A repository
scan passes while behavior is broken; an end-to-end journey proving a parser
branch makes every edit wait on a slow tier and fails far from the cause.

The OpenAPI tree under `docs/openapi/**` is the hand-edited wire source,
checked against generated Go and TypeScript in both directions as drawn below.
Every spec definition must be reachable from `root.yaml`: unreferenced source
never enters the bundle, so every generated-output check would be blind to it.

```mermaid
flowchart LR
    src["docs/openapi/** sources"] -->|"openapi:bundle"| bundle["docs/openapi.yaml"]
    bundle -->|"codegen:den-types"| ts["lycaon-den/src/api/types.ts"]
    bundle -->|"codegen:den-types"| goapi["pkg/api structs"]
    goapi -.->|"tri-sync or reasoned exemption"| bundle
    goapi -.->|"tri-sync"| ts
```

## Test rules

- **No real model calls.** Tests use fixtures, stub providers, fake MCP servers
  and `LYCAON_LLM_MOCK=1`. Live runs belong to the coordinator benchmark and
  need separate authorization.
- **Every test is reached.** Each test runs in a scheduled tier or is named,
  with a reason, in the plan's `not_run` set. `scripts/ci_policy/tier_reach`
  fails on a test whose build tags, platform, `-short` skip, environment gate or
  name filter no run satisfies, and on a not-run entry that some run reaches. A
  test no run reaches proves nothing while looking like coverage.
- **A missing dependency fails, it does not skip.** A suite that needs a
  provisioned host (applied Seatbelt, a staged scanner engine) derives its gated
  inventory from source; hosted lanes set the `*_REQUIRED` flags, so an
  unconfined runner fails rather than passing by covering nothing.
- **Invoke the production transition.** A test-local copy of settlement or
  retention logic is not lifecycle coverage.
- **No tests on markdown prose.** A `docs/**.md` page is written for a reader;
  parsing it turns an editorial choice into a build break. `docs/openapi/**` is
  the exception because it is the wire source.
- **Assert behavior and typed results, never product wording.**
- **No time-based waits.** Tests wait on events (`testutil.WaitFor`, `Receive`,
  `AwaitClosed`), run in a `synctest` bubble, or use fake timers. A fixed sleep
  or a real-clock assertion fails on a loaded host and passes on a fast one.
  `test:fail-messages:check` enforces this for Go and `scripts/testclock/check.py`
  for Python, TypeScript and Rust.
- **Scale sweeps are separate from boundary proofs.** Routine tests cover first
  and late pages at small sizes; `./task test:stress` repeats the assertions at
  large sizes. Never shrink a fixture below a real page, spill or byte-limit
  boundary to save time.
- **Fixtures are committed and offline.** A test keyed to a path outside the
  repository runs on one machine and skips everywhere else.
- **Races are product failures.** See [concurrency and type floors](#concurrency-and-type-floors).
- **Fix causes.** No test is parked, retried or labelled flaky; a deterministic
  failure is fixed in the product or the test.

### Prompt-cache qualification

Host workloads check budget fit, recall and marker placement against durable
state and serialized provider requests. The offline simulator compares reuse
and modeled input cost against frozen captures. Missing rates stay unpriced.
Run `./task test:prompt-cache:qualify -- -base DIR -candidate DIR [-negative DIR]`
to check each step's reusable tokens, the per-cell cost limit
([`CellCostLimit`](../lycaon/test/wiring/promptcache/qualify/qualify.go)), the
suite cost ceiling and rejection of each negative control.

### Engine work counts

Performance cases judge countable work, not elapsed time or rates. The engine counts started work in named monotonic [families](../lycaon/internal/workcount/) at `GET /v1/diagnostics/work`; with `diagnostics.work_snapshot: true` it also writes an owner-only `engine-work.json` per batch. Fixed-period loops declare their period and statements per wake, so idle store work equals wakes times declared statements and nothing else counts.

`blocking_waits` (anything that blocked the caller) and `poll_iterations` (each recheck after a sleep) count against the operation, startup or turn that waits; detached refreshes and model discovery count their own. `declared_waits` bounds designed waits per operation, and performance cases require zero polls.

## Shared test infrastructure

Repository-wide source assertions read one corpus snapshot
(`lycaon/pkg/testcorpus`, and `lycaon-den/src/test/source-corpus.ts` for Den)
instead of each test walking and parsing the tree. The invariants contract,
`lycaon/test/contract/invariants/`, loads the Go tree, its type-checked program,
`schema.sql` and the catalogs once. Each invariant is a row in its family's
table, naming anchors that must exist, exemptions that must each match and
selections that must not be empty. Exercise each rule against the production source or catalog it governs.
A violation, missing anchor, stale exemption, empty required selection or
unreadable input fails the contract. Do not add fixture suites that test the
invariant tests themselves.

### Contract organization

Contract suites live in domain packages under `lycaon/test/contract/`; keep a
scanner with the contract it proves and put cross-domain mechanics under
`internal/`. The `hosted`, `release` and `runner` packages execute verification
and release scripts against stub tools, so they run where their imports change
and in every full profile rather than in `test:contract`. Laws about workflows,
the Taskfile and the verification plan are Python tests in
`scripts/verification_tests/ci` that parse the YAML and JSON and run scripts on
stub hosts; none asserts on workflow text.

## Reference userlands

Command conformance compares the command language with real userlands, not
with expectations written by hand. `lycaon/test/referenceuserland` defines GNU,
BSD (FreeBSD utilities ported to Linux) and busybox images and the one runner
every consumer uses. `userlands.json` pins every base image, package and source
archive, and records a digest of each image's file tree per architecture; an
image is tagged only when it reproduces that digest, so a tagged image is the
reproduced one. Programs run in a fresh, offline container with a fixed
environment and user, and a result is the status, both output streams as exact
bytes, and the final state of tracked paths. The BSD image carries glibc's
regular expressions and locale, so a spelling only macOS implements is covered
by golden tests instead.

### Command conformance

Each case in `lycaon/test/commandconformance` is a program, its starting
workspace, the paths that count and the userlands that implement every spelling
it uses. The command entry passes when status, output and tracked files equal
one of those userlands. Only deliberate differences are normalized (`pipefail`
and `globstar` always on, the project path standing for `/workspace`, shell
error prefixes); the pipefail treatment of a producer ended by SIGPIPE is
checked exactly instead. A differential case must finish with no refusal and no
fallback to an installed program. Results the command language defines itself
are contract cases in `lycaon/test/wiring/conformance`.

Stored snapshots carry the digest of each case and its images, so editing a
case means capturing it again. Ordinary suites compare with snapshots and need
no Docker; the live lane reruns the corpus and seeded generated programs in the
images, reduces any mismatch to a minimal program, and adds the fix's
regression to the permanent corpus.

## Size budgets and changed coverage

Agents write code and prompt copy fast. These checks shape it through feedback
an agent meets while it works: a warning as an artifact approaches its limit,
then a stop for a change that leaves a touched artifact past it.

### Size budgets

`./task budgets` measures code (file, directory and Go type sizes, and local
TypeScript imports) and handwritten documentation (words) against
[`maintainability-budgets.yaml`](../lycaon/test/contract/maintainability-budgets.yaml),
and rendered prompts against
[`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml).
Go type measures sum receiver methods across files and platform variants, so
splitting a file cannot hide concentration. The Go contract and issue tracker share
the [category catalog](../lycaon/test/contract/maintainability/categories.json).

- A **warning** line asks for architectural review after merge and never blocks
  admission. Test files only warn, so a scenario is written for its reader
  rather than compressed to fit.
- A **hard limit** rejects a new or growing artifact past it. Unchanged legacy
  excess is tracked, not failed.
- An **exception** under
  [`maintainability-exceptions/`](../lycaon/test/contract/maintainability-exceptions/)
  gives one artifact an explicit cap and reason; exceeding the cap always fails.
- **Prompt limits are absolute**, because they protect the model window.
  Instruction units are measured individually because each rides wherever its
  tools go, and each turn kind's widest static prompt is checked against the
  window.

A change touches a file it edits, a directory whose membership it changes, and
a Go type whose declaration or methods it edits; editing a helper beside a large
type does not make the change answer for the type. `PW_BUDGETS_INSPECT="<path>"
./task budgets` reports an artifact as if touched, so look before editing
something large. Fix a failure by splitting along a real seam or trimming the
copy it names; raise a category limit only when the whole category should
change. Post-merge cleanup tracking is driven by the nightly report
(`scripts/ci_policy/budget_*.py`).

#### Architectural review decisions

A warning measures concentration; it does not prescribe a package boundary.
Review cohesion, dependencies, operation contracts and state lifetimes, then
record the decision as a JSON file under
`lycaon/test/contract/maintainability-reviews/`; the format and its validation
are in `lycaon/test/contract/internal/sizebudget/review.go`.

- A retained warning records its rationale, a measured ceiling, a structural
  shape where applicable, and fingerprints of the focused contracts that
  support it.
- Growth past the ceiling or a changed contract renews review; reconsider the
  decision and verify those contracts rather than raising the ceiling or
  refreshing fingerprints.
- Records for removed artifacts fail validation, and a rename needs an explicit
  decision. A review never relaxes a hard limit.

Directories under `lycaon/internal` with many member packages also declare
their character (subsystem, family or container) in
[`structure/declarations.yaml`](../lycaon/test/contract/structure/declarations.yaml),
so an accreting boundary states what it is instead of growing silently.

### Changed coverage

`coverage:changes` (Go), `den:coverage:changes` (Den) and
`scripts:coverage:changes` (Python) measure only the statements a change adds or
modifies, against floors in [`coverage-policy.json`](../scripts/coverage-policy.json).
Code a change does not touch never fails it. Go credits coverage from the
packages that import a changed package and from child processes built with
coverage; Python measures every interpreter its suites launch. Aggregate floors
are local reports; changed coverage is the gate.

### Structural defects

`arch-lint:changes` fails on defects a change adds that compile and pass tests:
code no shipped program reaches, context keys read but never set, tables no
reachable query reads, forwarders and aliases, struct copies that drop a shared
field, and production imports of test support. Findings are keyed by symbol and
compared with the change base, so deleting a function's last caller fails like
adding a dead function. `den:knip:changes` does the same for unused Den files
and exports. Policy is in `scripts/arch-lint-policy.json`.

### The change base

Budgets, coverage and structural checks measure against the merge base with
`main`, or `PW_CHANGE_BASE`. The base decides which lines a change touched,
never how large an artifact may be. Without a reachable base, nothing is
established rather than guessed.

## Concurrency and type floors

- **Races are product failures.** `test:race` blocks release. Fix the
  synchronization boundary; never skip, retry or sleep around a race, and never
  restructure an algorithm to dodge the detector.
- **One discipline per structure.** A mutex around every read and mutation, or
  single-mutator confinement. A half-locked structure reads as safe and is not.
- **Test doubles honour the real concurrency contract**, or they hide real bugs.
- **Bundled-config staging is process-wide**, so a test that stages config runs
  sequentially, and `t.Parallel()` there panics.
- **Den compiles under `noUncheckedIndexedAccess`.** Narrow at the access site;
  `!`, `as T` and `@ts-expect-error` are not fixes, because each hides a gap the
  compiler just proved. Test files are not exempt.

Every fix here is a capacity, a delete, a `select`, a lock or a type narrowing,
never a heuristic ([No heuristics](../AGENTS.md#no-heuristics)).

## Verification scheduling

Local verification shares one queue across checkouts and agents
([`scripts/verification_batch.py`](../scripts/verification_batch.py),
`scripts/test-execution.py`). Its rules follow from a few invariants:

- **Verify captured source.** A gate runs from a synthetic commit of the whole
  tracked and untracked tree in a scratch worktree, so concurrent edits cannot
  produce a mixed build and a receipt names exactly what it verified
  ([digest captures and locking](dev-tasks.md#digest-captures-and-locking)).
- **Share only identical work.** Compatible requests from one checkout and one
  declared environment join a batch and share stage results. Only variables the
  catalog's `environment` section declares reach shared execution, and each must
  be a function of the checkout: a per-invocation value would give every request
  its own digest and silently end sharing. Nothing is reused across batches, and
  Go runs with `-count=1`, because Go's result cache cannot see what a test's
  child processes read.
- **First in, first out per conflict.** Later work passes an earlier waiter only
  when its estimated completion falls before that waiter could start. Work
  without a history of completed runs backfills nothing.
- **Declared resources, not guesses.** Every stage declares its locks and
  worker reservation; a `"shared"` resource may declare an integer `ceiling`
  (>= 2) to cap its grant on larger hosts. Undeclared operations hold the host,
  and child locks survive a parent crash.
- **Refuse before admission.** Unsupported selection arguments are rejected
  before queuing ([selection arguments](dev-tasks.md#selection-arguments)).
- **A receipt is the result.** Each requester gets its own receipt and exit
  status; missing evidence or interruption is unverified, never passed
  ([receipts](dev-tasks.md#receipts-retention-and-background-jobs)).
- **Offline, no time limits on correctness.** Dialing is denied. One hang limit
  governs each run: Go binaries share the remaining `-test.timeout`,
  `testutil.WaitDeadline` reports before Go stacks, and the watchdog stops
  leftovers. While a supervised Go binary is running, its process-level wait
  reporter samples long-lived registered waits on the existing health cadence
  and publishes bounded structured `long_lived_wait` advisories through live
  progress and `./task test:status` without altering timeout handling or failure
  attribution. Advisories never kill work
  ([health and queue advisories](dev-tasks.md#health-and-queue-advisories)).

## Hosted admission and qualification

Each hosted tier proves something the others cannot. Lanes, change areas and
capacity are declared once in the plan, and
[`hosted_plan.py`](../scripts/ci_policy/hosted_plan.py) maps changed paths to
lanes. The plan's `impact` section declares area inputs and qualification tooling.
Admission lanes declare early checks in `admission_checks`: each runs when a
change matches its input globs or, for a check that names a Go `package`, when
the change reaches that package through Go's resolved imports. `provisions`
declares the setup each selected target needs.

- **Ready pull request (`fast`)** judges the change against its base: rules,
  budgets, changed coverage and affected tests. It also runs every `ready_drift`
  generator check the change reaches, so stale generated output or a stale
  upgrade corpus fails before batching. Drafts run nothing.
- **Merge queue (`integration`)** runs the affected integration selection on the
  exact landing commit, because two changes that each pass can fail together;
  for the same reason it keeps size budgets. Unknown paths and policy changes
  widen to the full `check` profile.
- **Nightly** qualifies main daily with every lane, platform and long-running
  suite.
- **Qualification** runs that set on an exact release candidate and is the only
  tier that admits a release ([tag gate](operations/release.md#tag-gate)).

Every lane enters through `./task`, captures source, runs offline after
provisioning, and runs to the end so one round trip reports every failure. A
cache hit never substitutes for an executed test. Sharded Go lanes place
measured packages longest-first from the frozen nightly timing map, distribute
unmeasured packages evenly across shards by count without inventing durations,
and place unmeasured packages first in planned order within each shard
(compilation can change actual launch order). Step summaries report
bounded selection counts alongside the largest actual package's planned rank,
observed launch rank, monotonic stage start offset, and duration.

## Release verification

Release-only proofs (exact-source qualification, the signed desktop self-upgrade
gate and rehearsals with disposable keys) are described in
[Release](operations/release.md) and [Updates](operations/updates.md).
