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

A test belongs in the cheapest layer that can prove its promise. The OpenAPI
tree under `docs/openapi/**` is the hand-edited wire source, checked against
generated Go and TypeScript in both directions; every spec definition must be
reachable from `root.yaml`.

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
  with a reason, in the plan's `not_run` set (`scripts/ci_policy/tier_reach`).
- **A missing dependency fails, never skips.** Provisioned-host suites derive
  their gated inventory from source; hosted lanes set `*_REQUIRED` flags so an
  unconfined runner fails rather than silently skipping.
- **Invoke the production transition.** Do not test a test-local copy of
  settlement or retention logic.
- **No tests on markdown prose** (except `docs/openapi/**`, the wire source).
- **Assert behavior and typed results, never product wording.**
- **No time-based waits.** Wait on events (`testutil.WaitFor`, `Receive`,
  `AwaitClosed`), `synctest`, or fake timers. Enforced by
  `test:fail-messages:check` (Go) and `scripts/testclock/check.py` (Python,
  TypeScript, Rust).
- **Scale sweeps are separate from boundary proofs.** Routine tests cover first
  and late pages at small sizes without shrinking below real page, spill or
  byte-limit boundaries; `./task test:stress` repeats at large sizes.
- **Fixtures are committed and offline.** Never key tests to host-local paths.
- **Races are product failures.** See [concurrency and type floors](#concurrency-and-type-floors).
- **Fix causes.** Never park, retry or label deterministic failures flaky.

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

Repository-wide source assertions read one shared corpus snapshot
(`lycaon/pkg/testcorpus`, and `lycaon-den/src/test/source-corpus.ts` for Den).
The invariants contract,
`lycaon/test/contract/invariants/`, loads the Go tree, its type-checked program,
`schema.sql` and the catalogs once. Each invariant states one repository
property, names its anchors and reports violations at source. Exemptions have a
key and a reason. A missing anchor or path, stale exemption, unresolved
reference, empty selection or unreadable input fails the contract. Each rule
needs an example that violates it beside one that passes; a full run fails
without them. No other test may have tests as its subject;
[snib](https://github.com/paintedwolf-ai/snib) tests the engine.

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

Command conformance compares the command language against real userlands.
`lycaon/test/referenceuserland` defines GNU, BSD (FreeBSD utilities on Linux)
and busybox images pinned by `userlands.json` (each tagged only when its file
tree reproduces the recorded per-architecture digest). Programs run in a fresh,
offline container with fixed environment and user, capturing status, exact
output bytes and tracked paths. macOS-only spellings use golden tests.

### Command conformance

Each case in `lycaon/test/commandconformance` specifies a program, workspace,
tracked paths and compatible userlands, passing when status, output and tracked
files match one of them. Only deliberate differences are normalized (`pipefail`
and `globstar` on, project path for `/workspace`, shell error prefixes);
SIGPIPE under `pipefail` is checked exactly, with no refusals or host fallbacks.
Command-language contracts live in `lycaon/test/wiring/conformance`.

Ordinary suites compare against digest-verified snapshots without Docker; the
live lane reruns the corpus and generated programs in images and reduces
mismatches into permanent regressions.

## Size budgets and changed coverage

Size budgets and changed coverage provide early feedback on touched artifacts
(see [AGENTS.md](../AGENTS.md#testing)).

### Size budgets

`./task budgets` measures code (file, directory, Go type receiver totals across
files/platforms, and local TypeScript imports) and docs (words) against
[`maintainability-budgets.yaml`](../lycaon/test/contract/maintainability-budgets.yaml),
and rendered prompts against
[`prompt-budgets.yaml`](../lycaon/config/packs/painted-wolf/platform/host/prompt-budgets.yaml),
sharing the [category catalog](../lycaon/test/contract/maintainability/categories.json).

- **Warnings** trigger post-merge architectural review and never block
  admission; test files only warn.
- **Hard limits** block new or growing excess; unchanged legacy excess is
  tracked, not failed.
- **Exceptions** under
  [`maintainability-exceptions/`](../lycaon/test/contract/maintainability-exceptions/)
  set an explicit cap and reason; exceeding the cap always fails.
- **Prompt limits are absolute**, protecting the model window for each
  instruction unit and each turn kind's widest static prompt.

Changes touch edited files, directories with membership changes, and Go types
whose declarations or methods change. Run `PW_BUDGETS_INSPECT="<path>" ./task budgets`
before editing large artifacts. Fix failures by splitting along a real seam or
trimming copy; nightly `scripts/ci_policy/budget_*.py` drives post-merge tracking.

#### Architectural review decisions

Warnings measure concentration without prescribing a split. Review cohesion,
dependencies, contracts and state lifetimes, then record a JSON decision under
`lycaon/test/contract/maintainability-reviews/` (validated by
`lycaon/test/contract/maintainability/reviews.go`). Retained warnings record
rationale, measured ceiling, structural shape and contract fingerprints; growth
past the ceiling or a changed contract renews review. Removed artifacts fail
validation, renames need explicit decisions, and reviews never relax hard
limits. Large `lycaon/internal` directories declare their character in
[`structure/declarations.yaml`](../lycaon/test/contract/structure/declarations.yaml).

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
code no shipped program reaches, context keys read but never set, tables and
columns no reachable query reads, forwarders and aliases, struct copies that drop a shared
field, and production imports of test support. Findings are keyed by symbol and
compared with the change base, so deleting a function's last caller fails like
adding a dead function. A Linux host cannot type-check the macOS cgo files;
there, a function that macOS-only files name counts as reached.
`den:knip:changes` does the same for unused Den files
and exports. Policy is in `scripts/arch-lint-policy.json`.

### Invariant evidence reporting

`./task report:invariants` (local equivalent of the CI `invariant-evidence`
artifact and step summary) reconciles live family and rule registrations across
both invariant test binaries (`lycaon/test/contract/invariants` and
`lycaon/test/contract/invariants/promptrender`) and all scheduled shards via
`scripts/verification_lifecycle/invariant_evidence.py`.

- **Informational only:** structural invariant evidence is reported separately
  from runtime Go statement coverage and adds no new structural percentage gate.
  Existing failures for rule violations or missing enrollment remain unchanged.
- **Granularity and limits:** an unfiltered, passing `snibtest.Run` establishes
  rule-level fixture enrollment under the verified dependency contract; a
  filtered run, repository evaluation alone, or fixture file presence does not.
  Multi-check rules carry no inferred per-check proof. Changed files without
  explicit invariant scope or direct evidence are labeled `unknown`.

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
  (>= 2) to cap its grant on larger hosts. The plan refuses to load while a
  queued target has no declaration, so only a target that declares it holds the
  whole host. Child locks survive a parent crash.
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
measured packages longest-first from the frozen nightly timing map, counting the
load each shard already carries from the lane's earlier phases, distribute
unmeasured packages evenly across shards by count without inventing durations,
and place unmeasured packages first in planned order within each shard
(compilation can change actual launch order). Step summaries report
bounded selection counts alongside the largest actual package's planned rank,
observed launch rank, monotonic stage start offset, and duration.

## Release verification

Release-only proofs (exact-source qualification, the signed desktop self-upgrade
gate and rehearsals with disposable keys) are described in
[Release](operations/release.md) and [Updates](operations/updates.md).
