# Dev tasks

Setting up a checkout, running the development stacks, capturing diagnostics,
and the model behind the shared verification queue. `./task --list` is the
catalog; `./task --summary <target>` gives a target's inputs and non-obvious
behavior; gate composition is
[`scripts/verification-plan.json`](../scripts/verification-plan.json). Releases
and updates are in [Release](operations/release.md) and
[Updates](operations/updates.md).

**See also:** [Docs map](README.md) · [Test strategy](test-strategy.md) · root [AGENTS.md](../AGENTS.md)

---

## Prerequisites

- macOS on Apple silicon (`>= lycaon/internal/platformfloor/macos_floor.txt`)
  with Xcode Command Line Tools, or Linux (x86_64/aarch64) with C/C++, CMake,
  pkg-config, OpenSSL, Vulkan dev libs, `.github/actions/setup-linux-native/packages.txt`
  (plus `glslc` on Linux aarch64).
- Go (`lycaon/go.mod`), Bun (`.bun-version`), Node (`.node-version`), and Rust
  via rustup (`rust-toolchain.toml`).

Full setup verifies pinned [decision heads](dependencies.md#decision-model) in
the shared artifact bin and downloads them if missing; set `BIALY_HEADS_DIR` to
verify a local bundle without downloading or modifying it. Native Python
selection is in [`scripts/portable-python/README.md`](../scripts/portable-python/README.md).
The Nix flake provides Linux shells (`nix develop`); Nix builds and admitted
release rehearsal children receive only the
[release build allowlist](../scripts/linux_release/build_environment.py).

## First-time setup

```bash
./task setup-dev         # validate toolchains, install dependencies and managed runtimes
./task gitengine:fetch   # in each fresh worktree, before tests that use Git
```

Verification copies staged inputs into its captured tree without fetching missing
ones, so prepare each fresh worktree first. Hosted and offline hosts use
`./task setup-dev -- --ci-inputs` (`./task --summary setup-dev` lists modes).
Run `./task` from the repository root; with direnv, setup allows `.envrc`.

### Apple silicon hosts

With Xcode licensed, run `scripts/provision-host.sh` on the Mac for a persistent
checkout (`REPO_DIR`, default `~/git/github/paintedwolf-code`; needs passwordless
sudo for Homebrew and `gh auth login` to clone).

For an ephemeral Mac runner, run `scripts/toolchain/provision-mac-runner.sh
user@host` from a trusted workstation with SSH key access and a verified host
key. It stages `HEAD` and verified decision heads (`BIALY_HEADS_DIR` overrides
the local bin cache) without agent forwarding or remote GitHub login, runs
`provision-host.sh --runner`, and removes the temporary checkout, build tree,
and direnv approval on exit while keeping shared caches and toolchains. Move
differing remote decision heads aside only when idle.

### Build outputs, caches, and locks

Tooling writes outside the checkout. [`scripts/artifact_paths.py`](../scripts/artifact_paths.py)
resolves four roots (exported by `scripts/artifact-paths.sh`):

- **artifact root**: receipts, logs, captures, background jobs, and perf reports;
- **build directory**: executables compiled from this checkout;
- **tool directory**: pinned third-party tools shared across checkouts;
- **lock root**: snapshot and capture locks.

`pw-document-core` builds are shared by source digest. Per-checkout roots key on
checkout name and path hash so scratch worktrees never overwrite main builds.
Print any root with `python3 scripts/artifact_paths.py artifacts|build|bin|locks`
(`--help` lists overrides).

### Credentials in development

Development builds keep the age vault identity in a `0600` file beside the vault
instead of the OS Keychain ([secrets](secrets.md#credential-vault)).
`lycaon-dev credentials where` prints both paths, and `credentials purge --yes`
removes them when no engine holds them.

`scripts/sign-dev-binary.sh` signs development executables with the release
hardened runtime plus debug and pinned-Python entitlements.

## Den local dev

Development builds use `~/.config/paintedwolf-dev/`; release installs use
`~/.config/paintedwolf/`, and the two never read each other
([naming](naming.md)). These commands operate the shared development app;
agents verifying their own work use the
[isolated sidecar](#isolated-sidecar-verification) instead.

```bash
./task den:sidecar        # terminal 1: engine in the foreground, logs on stderr
./task den:dev            # terminal 2: Tauri shell attached to that engine
./task den:sidecar:fresh  # wipe development session state first
```

- **One engine per store.** `den:sidecar` refuses if a live engine answers on
  its address; `den:sidecar:stop` targets engines only via store locks or the
  configured listener, never executable name.
- **Fresh pair.** Fresh variants stop the engine before wiping so the store lock
  is released first. `db:wipe` clears the store and store-keyed trees while
  keeping device config, credentials, preferences, and recovery archives. Quit
  any open Den window before `den:dev`.
- **Attach mode.** Restart terminal 1 instead of in-app "restart backend" (which
  discards stderr). Managed-secret reveal requires a shell-owned engine: build
  `./task den:app -- --debug` and launch with a scratch `LYCAON_CONFIG_DIR`.

`./task den:app` builds a release-profile app outside the queue for profiling
(without `tauri dev` hot-reload wrappers); `--debug` skips signing provisioning.

### Isolated sidecar verification

Build through the queue, then run the binary on a scratch configuration and an
unused port. Probe the port first; never kill an existing listener to free it.
The shared `:8787` engine and `paintedwolf-dev` store are not scratch, and
harness ports are allocated dynamically.

```bash
./task build:lycaon-dev
BUILD_DIR="$(python3 scripts/artifact_paths.py build)"
SCRATCH=$(mktemp -d)
PORT=8850  # choose another if lsof reports a listener
lsof -nP -iTCP:"${PORT}" -sTCP:LISTEN
# Continue only after confirming the port is unused.
LYCAON_ADDR="127.0.0.1:${PORT}" LYCAON_CONFIG_DIR="${SCRATCH}/cfg" LYCAON_LLM_MOCK=1 \
  "$BUILD_DIR/lycaon-dev" serve & SIDECAR_PID=$!
```

The token is minted at `${SCRATCH}/cfg/api.token`; health is at
`http://127.0.0.1:${PORT}/health`. Stop only the captured PID with
`kill "${SIDECAR_PID}"`. A listener PID found later is not proof of ownership;
check its parent, start time and arguments. Never use `den:sidecar:stop` here:
its default address is still `:8787`.

## Den harness (LLM-drivable stack)

```bash
./task den:harness                      # boot the stack; Ctrl-C tears it down
./task den:harness:test -- --grep name  # Playwright web specs against it
```

`den:harness` boots a native mock-LLM engine on an isolated store behind the
Vite same-origin proxy, with a fixture project named "Harness" and per-process
ports; the banner prints the URL, token, and project id.

- **Preparation queues, the session does not.** Startup builds and stages
  resources through normal admission, then releases the slot before starting the
  stack; run it separately from other targets.
- **The stack owns its processes.** A supervisor tears down its process group on
  exit or interrupt (never by port or name). `LYCAON_HARNESS_TIMEOUT_SECONDS` is
  a backstop, not a completion signal; `HARNESS_KEEP_STATE=1` keeps state, and
  `-- --reuse-built` skips recompiling.
- **A semantic driver.** `window.__harness` drives real DOM actions with JSON
  results (`help()` lists commands; stripped from production builds). Assert on
  its structured `state` and console, keeping one screenshot as evidence.
- **Model modes.** Default is mock. `LYCAON_HARNESS_REAL=1` copies dev provider
  settings and credentials into the throwaway config; `LYCAON_LLM_MANUAL=1`
  drives assistant turns via `__harness.llm`, and `scripts/harness/manual.py`
  sends typed `command` calls through the model boundary.

Drive Den UI or session-flow changes through the harness before calling them
done, adding lasting specs under `lycaon-den/e2e/` (see
[accessibility](accessibility.md) for macOS). `den:harness:canary` guards core
journeys; `den:webkit:scroll` and `den:webkit:atspi` cover WebKit-only
invariants (`--summary`).

## Performance and diagnostics

`./task perf:sidecar` runs an optimized engine as a real process on a generated
project and fails on resource limits, correctness and unmeasured scenarios;
latency is reported, never judged. `perf:soak` adds a restart, replay recovery
and scale fixtures whose bounds are counts of statements, rows and pages, never
times. `perf:bench` gates allocations and bytes per operation. Profiling through
`LYCAON_PPROF_ADDR` is served on a separate loopback listener behind the API
token.

`./task debug:queue-replay -- TRACE BEFORE AFTER` compares per-request waits across checkouts.

### Debug capture

`./task den:sidecar:full-debug` (or **Settings → Advanced → Diagnostics → Full
debug logging**) writes engine, HTTP, SSE, provider, stall, and perf captures
under `debug/sessions/` (linked by `debug/latest`), read by `./task logs:tui`
(`pw logs` in release). Start with `sessions.jsonl` before opening the provider
log.

- **Captures are redacted, not to zero.** Bounded bodies redact bearer tokens,
  PEM blocks, and secret-named fields, but opaque prose values can
  survive—review before sharing ([outbound screening](secrets.md#outbound-screening-and-approval)).
- **One layout source.** [`lycaon/internal/debugpaths`](../lycaon/internal/debugpaths/debugpaths.go)
  declares all capture file names, switches, and redirects.
- **Capture never slows product work.** Perf and console output use bounded
  async sinks that drop and count instead of blocking.
- **Timeline captures.** Profile compositing/repaint in a `den:app` Web
  Inspector timeline paired with `den-perf.jsonl`, recording one interaction per
  capture.

## Scanner and engine pins

Builds use pinned prebuilt Opengrep releases: `./task scan:opengrep:stage`
fetches and verifies the payload, `scan:opengrep:select` adopts a release
authenticated against the producer commit, and `pw scan engines
verify-installed` checks installed bytes without repairing them. Builds never
pick moving versions or fall back to source builds; consumers altering scanner
bytes (such as Nix ELF relocation) require their own qualification under
confinement. Git, OCR, and browser engines follow the same bundled-or-absent
rule ([dependencies](dependencies.md)).

## Generated-surface write paths

- **Wire types and operations:** edit `docs/openapi/**` → `./task openapi:bundle`
  → `./task codegen:den-types`, which generates Den and Go wire types and
  operation bindings for clients and handlers. Register each `/v1` handler
  through its generated operation, so authorization, rate limits and
  person-action recording share the declared route. Never edit generated files.
- **Go representation:** mark an object schema `x-go-generate: true`. Optional
  properties use `omitempty`; `x-go-pointer: true` distinguishes absence from
  zero, and nullable scalars are pointers. `x-go-name` sets a field or type
  name, `x-go-type` supplies an explicit representation, and `x-go-field-order`
  is needed only when Go order differs from schema order. Unsupported shapes
  fail generation rather than inventing a representation.
- **Person actions:** every non-read operation declares `x-person-action:
  record` or `none` ([who acted](authorization.md#who-acted)).
- **Closed wire enums:** edit `docs/openapi/vocab/<Enum>.yaml` →
  `./task codegen:wire-enums`, then bundle and generate as above. Never hand-write
  an `enum:` list or a constant block for a generated enum.
- **Browser page driver:** edit `lycaon-den/src/platform/semantic-driver/` →
  `./task codegen:browser-driver`, and commit the generated bundle the host injects.

Each `codegen:*` target lists its `sources:` and `generates:` in the Taskfile,
which is the inventory of where a generator reads and writes. Closed identifier
sets have one write path each ([machine SSOT](architecture.md#facts-projections-and-caches)).

### OpenAPI release review

`./task openapi:diff` compares `docs/openapi.yaml` against
`docs/openapi/baseline-bundle.yaml` read-only. Breaking diffs are informational
during dev; release CI enforces versioning against the Stable baseline. After
review, update the baseline and commit it:

```bash
cp docs/openapi.yaml docs/openapi/baseline-bundle.yaml
```

## Manual review of thin tests

From the repository root, run [thin-tests.py](../tools/thin-tests.py) with
`uv`. It resolves Python and the pinned Tree-sitter dependencies on first use.

```bash
uv run tools/thin-tests.py --single --kind echo --kind source
uv run tools/thin-tests.py --kind wording lycaon-den/src
uv run tools/thin-tests.py --help
```

The utility reads tracked files without running tests. Findings never fail a
build. A single recognized check can contain several conditions or rely on
helpers the script cannot follow. Review the surrounding tests before acting.
If removing a check leaves a gap, exercise the underlying rule across cases
and verify observable outcomes. A past incident alone does not justify a
one-off assertion.

## Verification queue

Every managed check enters through `./task`, which shares one queue across
checkouts and agents. The policy for agents is in
[AGENTS.md](../AGENTS.md#verification-batches), and why the scheduler is shaped
this way is in [test strategy](test-strategy.md#verification-scheduling).

### Selection arguments

Arguments after `--` reach a target only when the catalog's `selection` section
declares a grammar for it, and they are checked against the tree before
admission: Go packages and files must exist inside the target's declared scope,
and Vitest and Playwright filters must match real files. Anything else, including
`--help`, is refused with `No verification was queued`, because Task drops
arguments a recipe does not use and would run the whole target instead. Use
`test:digest` for packages no declared target owns. A scoped Go digest should
include the `./test/contract/...` packages the change can affect.

The catalog's `passthrough_arguments` section lists exact argument sequences.
For `den:test:rust` and `decide:test`, `--compile-only` builds the normal test
targets with their pinned features and resources. Runtime verification requires
executing the tests.

Both Go lint modes accept repeatable `--scope <package-pattern>` arguments. Fast lint runs the golangci-lint vet analyzer before its other linters so both modes honor the same `nolint` directives.

### Receipts, retention, and background jobs

A request's result is its receipt under `verification/<batch-id>/` in the artifact
root: source identity, stage evidence and anything left unverified. Normal
completion summaries, failure digests, and `--wait` results display the tested
source tree, commit, target, and selection, and present prior results as
historical by default. Shared logs
can hold unrelated failures, so judge a request only by its own receipt. A
failing request ends its output with a bounded failure digest built from that
receipt. Exit status is the runner's verdict: `0` passed, `1` failed, `2`
unverified (cancelled, interrupted or unsupervised). The underlying tool's code
is reported separately as `task_exit_code`.

`./task --background <target>` returns a job ID and starts normal admission;
`./task --wait <job-id>` blocks once until the result, and interrupting a waiter
does not cancel the job. `--on-complete` delivers the result to a notifier
instead; delivery is best effort and never changes the result. Retention keeps
recent batches within a byte budget and protects the newest batch and active
readers. Go failures also retain a replay manifest for `./task test:failed`.

### Digest captures and locking

Gates run on a captured source: tracked and untracked files are read twice,
and matching trees become an immutable synthetic commit in a scratch worktree,
so editors and generators keep working while every stage sees one tree.
Anything a run writes there is discarded. Tests that refresh their own fixtures
therefore declare their variables in `FIXTURE_REFRESHES` in
[`scripts/test-source-snapshot.sh`](../scripts/test-source-snapshot.sh), which
copies changed files back; a refresh variable missing from that list is a false
green. Rerun without the variable to prove the new fixture.

Each operation runs under a leased directory with its own home, config and
temporary directories, reclaimed once no descendant holds the lease, including
processes stuck on their own FUSE mounts. Publishing evidence takes only a short
lock. Repository generators take an exclusive writer slot and publish changed
files under an epoch, while compiles and tests hold nothing and rerun if a real
publish landed mid-run, so a slow suite never starves code generation
(`bash scripts/repo-snapshot-lock.sh status` shows the writer and queue). Git
runs without detached maintenance under a lease, so no daemon inherits it.

### Health and queue advisories

`./task test:status` shows active and waiting work, resource locks, worker slots
and advisories. For local development on the same host and account,
`./task test:status -- --compare <batch-id>/<ticket> <target> [-- <selection>]`
compares an owned completed receipt against the current worktree's complete
captured inputs without queuing or executing verification: `0` equivalent, `1`
changed, `2` unverified. Today, ordinary unbundled Go verification targets
(such as `test:digest`) whose environment and staged inputs are representable
can return `equivalent`; unsupported targets, tools, environment keys, or staged
inputs report `unverified` (`2`). Any changed captured tree, missing comparison,
or uncertain provenance requires fresh execution for claimed verification; an
explicit risk-based decision to omit a test is recorded as untested. Hosted CI,
coverage, queue, and release checks never consume comparison status. Process
health flags are `supervision_lost`,
`supervisor_stopped` and `suspected_stall`, the last from unchanged CPU,
process trees and output over a sustained window. Queue advisories describe
waiting rather than processes: `holding_queue`, `queue_backlog`,
`paused_backlog`, `runtime_exceeds_history` and `source_superseded`. Running
Go verification batches also surface `long_lived_wait` advisories carrying
bounded observed samples of registered waits (stage, package, test, fixed
phase identifier, and observation time) before the terminal timeout fires;
they remain advisory and separate from failure attribution. None of
them kills work, releases a lease or changes a result; they are evidence for a
person or agent deciding whether a run is stuck. `./task test:cancel` withdraws
one request, writes a `cancelled` receipt through the ordinary lease path, and
reclaims only processes that still hold that run's lease. When a run's cleanup
cannot be verified, it reports `cleanup_blocked` and stays unverified.
