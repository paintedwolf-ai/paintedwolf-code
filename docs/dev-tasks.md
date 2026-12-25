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

Credential values live in one age-encrypted vault in the configuration
directory. Development builds keep its identity in a `0600` file beside it, so
tests and development never touch the Keychain or ask for a password. Release
builds keep the identity in the macOS data protection Keychain or the Linux
`pw-vault-identity` service ([secrets](secrets.md#credential-vault)).
`lycaon-dev credentials where` reports the vault and identity, and
`credentials purge --yes` removes both; purge refuses while an engine holds them.

Development executables are signed with the same hardened runtime releases use
(`scripts/sign-dev-binary.sh`), so code that would be killed in a release is
killed here too. Development entitlements additionally allow debuggers and load
the pinned Python engine library without a matching team ID.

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

- **One engine per store.** `den:sidecar` refuses when a live engine already
  answers on its address; `den:sidecar:stop` selects engines only through the
  development store locks or the configured listener, never by executable name.
- **Fresh pair.** Every fresh variant stops the engine first, because an engine
  takes its store lock at startup, too late to protect a store the wipe already
  deleted. `db:wipe` clears the store and every store-keyed tree but keeps
  device configuration, credentials, app preferences and recovery archives.
  Quit any open Den window before `den:dev` so it reads the cleared state.
- **Attach mode.** In-app "restart backend" spawns a new engine with stderr
  discarded; restart terminal 1 instead. Managed-secret reveal is unavailable,
  because the shell did not start the engine with its ephemeral proof key. For
  reveal testing, build `./task den:app -- --debug` and launch it with a scratch
  `LYCAON_CONFIG_DIR`; it starts its own engine without disturbing the shared one.

`./task den:app` builds a release-profile app outside the verification queue.
It is the build to profile, since `tauri dev` adds hot-reload wrappers to
everything being measured; `--debug` needs no signing provisioning.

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

`den:harness` boots a native stack with no Docker: a mock-LLM engine on an
isolated store and the Vite frontend, with a fixture project named "Harness"
registered through the API. The browser reaches the engine same-origin through
the Vite proxy, so there are no cross-origin preflights. Ports are derived per
process, so concurrent stacks never collide; the banner prints the URL, token
and project id.

- **Preparation queues, the session does not.** Startup builds the engine and
  stages its resources through normal queue admission, then releases it before
  the stack starts, so an interactive session holds no queue slot. Run it
  separately from other targets.
- **The stack owns its processes.** A supervisor runs the engine, Vite and tests
  in their own process group and stops that group when the run ends or is
  interrupted, never selecting processes by port or name. A lifetime limit
  (`LYCAON_HARNESS_TIMEOUT_SECONDS`) is a backstop for a forgotten run, not a
  completion signal. `HARNESS_KEEP_STATE=1` keeps the state directory, and
  `-- --reuse-built` restarts it without compiling.
- **A semantic driver.** In harness mode `window.__harness` drives the whole UI
  with real DOM actions and JSON results (`help()` lists them), so an agent never
  hunts selectors or polls screenshots. It is compiled out of production builds.
  Assert on its structured `state` and the console, then keep one screenshot as
  evidence.
- **Model modes.** The mock is the default. `LYCAON_HARNESS_REAL=1` copies the
  development provider settings and credentials into the throwaway config for
  real completions. `LYCAON_LLM_MANUAL=1` lets a test or a person author the
  assistant's turns through `__harness.llm`, and `scripts/harness/manual.py`
  sends typed programs as real `command` calls through the ordinary model
  boundary.

A change to a Den surface or an observable session flow is driven through the
harness before it is called done; unit and contract tests are necessary but not
sufficient. A check worth keeping becomes a spec in `lycaon-den/e2e/`. The
macOS accessibility checklist is in [accessibility](accessibility.md).
`den:harness:canary` runs the journeys every product change must keep working;
`den:webkit:scroll` and `den:webkit:atspi` hold WebKit-specific invariants that
Chromium cannot observe (see their `--summary`).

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

`./task den:sidecar:full-debug` starts an engine that writes a session
directory under `debug/sessions/` in the configuration root, with `debug/latest`
pointing at it: the engine log, HTTP, SSE, provider payload, Den stall and
performance captures. **Settings → Advanced → Diagnostics → Full debug
logging** writes the same tree, and `./task logs:tui` (`pw logs` in a release)
reads it. Start with `sessions.jsonl`, which maps coordinator and worker
sessions before you open the large provider log.

- **Captures are redacted, not to zero.** Bodies are bounded, and one name list
  redacts bearer tokens, PEM blocks, secret-named fields and credential
  assignments in every capture. A bare opaque value in prose survives, so read a
  capture before sharing it ([outbound screening](secrets.md#outbound-screening-and-approval)).
- **One layout source.** Every file name, switch and redirect is declared in
  [`lycaon/internal/debugpaths`](../lycaon/internal/debugpaths/debugpaths.go);
  the writer, the viewer and the shell helpers resolve through it, so adding a
  capture means naming it once.
- **Capture never slows product work.** Performance records and console output
  go through bounded asynchronous sinks that drop and count instead of blocking.
- **Timeline captures.** Compositing and repaint cost are visible only in a Web
  Inspector timeline of a `den:app` build. Pair each recording with
  `den-perf.jsonl`, which names what was running during each stall, and record
  one interaction per capture.

## Scanner and engine pins

Application builds use a pinned prebuilt Opengrep release from its own
repository; `./task scan:opengrep:stage` fetches or reuses it and verifies the
whole payload, and `scan:opengrep:select` adopts a new release only after
authenticating it against the reviewed producer commit. Ordinary builds never
select a moving latest version, and a download failure never starts a source
build. A consumer that changes scanner bytes, such as the Nix ELF relocation,
needs its own finalization identity and qualification, produced only after the
product cases pass under confinement. `pw scan engines verify-installed` checks
an installed payload against the executable's embedded identity and never
repairs it. The Git toolchain, OCR engine and browser follow the same
bundled-or-absent rule ([dependencies](dependencies.md)).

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

`./task openapi:diff` compares the bundled `docs/openapi.yaml` with
`docs/openapi/baseline-bundle.yaml` and changes neither. Breaking changes are
informational, because Den and the host ship together; release CI runs the same
report against the published Stable baseline, and versioning is enforced by the
release compatibility gate. After review, advance or establish the baseline by
copying the bundle over it and commit it with the candidate:

```bash
cp docs/openapi.yaml docs/openapi/baseline-bundle.yaml
```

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
changed, `2` unverified. Any changed captured tree, missing comparison, or
uncertain provenance requires fresh execution for claimed verification; an
explicit risk-based decision to omit a test is recorded as untested. Hosted CI,
coverage, queue, and release checks never consume comparison status. Process health flags are `supervision_lost`,
`supervisor_stopped` and `suspected_stall`, the last from unchanged CPU,
process trees and output over a sustained window. Queue advisories describe
waiting rather than processes: `holding_queue`, `queue_backlog`,
`paused_backlog`, `runtime_exceeds_history` and `source_superseded`. Running
Go verification batches also surface `long_lived_wait` advisories carrying
bounded observed samples of registered waits (stage, package, test, fixed
phase identifier, and observation time) before the terminal timeout fires;
they report observed samples only and remain separate from failure
attribution. None of
them kills work, releases a lease or changes a result; they are evidence for a
person or agent deciding whether a run is stuck. `./task test:cancel` withdraws
one request, writes a `cancelled` receipt through the ordinary lease path, and
reclaims only processes that still hold that run's lease. When a run's cleanup
cannot be verified, it reports `cleanup_blocked` and stays unverified.
