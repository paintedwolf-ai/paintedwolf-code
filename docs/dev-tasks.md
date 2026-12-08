# Dev tasks

Toolchain setup, local dev stacks, debug capture, and the `./task` targets with non-obvious behavior. `./task --list` is the complete catalog.

**See also:** [Docs map](README.md) · root [AGENTS.md](../AGENTS.md)

---

## Prerequisites

- macOS on Apple Silicon at or above the floor in `lycaon/internal/platformfloor/macos_floor.txt`, with Xcode Command Line Tools (`xcode-select --install`), or Linux on x86-64 or ARM64 with a C/C++ toolchain, CMake, pkg-config, OpenSSL and Vulkan development libraries, and the native build dependencies listed in `.github/actions/setup-linux-native/packages.txt`
- Go at the `go` directive in `lycaon/go.mod`
- [Bun](https://bun.sh) at `.bun-version` for `lycaon-den/`
- Node at `.node-version` for OpenAPI lint, bundle, and codegen
- Rust with Cargo for the Tauri shell, installed through [rustup](https://rustup.rs) so `rust-toolchain.toml` selects the version
- The matching Bialy head artifacts, restored to the shared artifact bin's `decide-heads/` directory or selected with `BIALY_HEADS_DIR`; see [decision dependencies](dependencies.md). Without them, the development engine build and managed browser provisioning cannot complete.

Linux ARM64 also needs a compatible system `glslc` for the native generation runtime.

`./task setup-dev` checks each of these. Current pins and upstream versions are linked from the [dependency inventory](operations/dependency-inventory.md).

For native Python engine selection and staged, restart, or comparison evidence, see
[Portable Python qualification](operations/portable-python-qualification.md).

## First-time setup

```bash
./task setup-dev # validates toolchains, installs deps and managed runtimes
```

On a fresh macOS Apple Silicon host, `scripts/provision-host.sh` handles
everything except three operator prerequisites: GitHub SSH access, passwordless
sudo, and `gh auth login`.

After changing a frontend dependency patch, run `./task setup-dev -- --frontend`
to refresh the pinned packages before verification. Captured test trees share
the workspace's installed dependencies.

In a fresh worktree, run `./task gitengine:fetch` before tests that create or
inspect Git repositories. This downloads and verifies the pinned Git bundle.
Verification copies the staged bundle into its captured tree; it does not
provision a missing bundle.

Script verification uses Python 3.11 or newer and the pinned workflow Python
packages prepared by `./task setup-dev -- --ci-inputs analysis`. The runner
loads those packages directly rather than inheriting a global Python install.
Prepare repository signing/package tools with
`./task setup-dev -- --ci-inputs repository-tools` on macOS or apt-based Linux.
For the signer alone, `./task setup-dev -- --ci-inputs repository-tools --signer
<directory>` builds it from the repository's locked Nix input; prepend that
directory's `bin` to `PATH` for verification.
`--python <directory>` prepares the locked Python interpreter with pip for
the pinned Python-package preparation when the host interpreter is unsuitable.

Native search differential tests use the pinned ripgrep 15 reference. Prepare it
with `./task setup-dev -- --ci-inputs search-reference <directory>` and prepend
that directory to `PATH` for the verification request. This uses the same
archive pins and verification as hosted setup; an arbitrary installed version
can have different JSON semantics.

Hosted shell preparation uses `./task setup-dev -- --shell-resources` to write
qualified notices into the build checkout. `licenses:notices` is the isolated
verification check; its snapshot outputs do not prepare a subsequent invocation.
Each verification snapshot gets a private copy of the prepared shell notices.
Regenerating notices in either checkout leaves the other copy intact.
A lane that only runs that check prepares with `./task setup-dev -- --notices-tools`,
which installs the pinned notices tools without generating notices.
The workspace cache warmer also prepares missing notices before compiling.

Use `./task` from the repository root. If direnv is installed, setup allows the
repository's `.envrc` so bare `task` also works. Homebrew and direnv are not
prerequisites, and setup does not edit shell startup files.

### Build outputs, caches, and locks

Nothing the tooling writes lives inside the checkout. `scripts/artifact_paths.py`
resolves four locations, and `scripts/artifact-paths.sh` exports them to every
script and `./task` target:

| Location | Holds | Default | Override |
|---|---|---|---|
| Artifact root | Verification receipts and stage logs, digest captures (`last-run/`), background jobs, performance reports (`perf/`), e2e state | `<user cache>/artifacts/<checkout>` | `PW_ARTIFACT_ROOT` (`PW_TEST_ARTIFACT_ROOT` wins inside test runs) |
| Build directory | Executables and stages compiled from this checkout: `lycaon-dev`, `pw-logs`, `pw-document-core`, `lycaon-debug`, the performance sidecar, the staged scanner bundle | `<artifact root>/bin` | `PW_BUILD_DIR` |
| Tool directory | Downloaded and pinned third-party tools shared by every checkout: `task`, linters, `oasdiff`, license tools, the scanner release cache | `<user cache>/bin` | `PW_BIN_DIR` |
| Document core builds | `pw-document-core` builds addressed by a digest of their sources, shared by every checkout and verification slot | `<user cache>/document-core/<digest>` | — |
| Lock root | Repository snapshot and source capture locks | `/tmp/paintedwolf-$UID/locks/<checkout>` | `PW_LOCK_ROOT` |

`<user cache>` is `~/Library/Caches/PaintedWolf` on macOS and
`${XDG_CACHE_HOME:-~/.cache}/paintedwolf` on Linux. `<checkout>` is the checkout
directory name plus a hash of its absolute path, so a scratch worktree never
replaces the main checkout's builds. Test source snapshots build into a
directory owned by that run. Print a location from the repository root with
`python3 scripts/artifact_paths.py artifacts|build|bin|locks`; the examples
below use `BUILD_DIR="$(python3 scripts/artifact_paths.py build)"`.

The repository ships no pre-commit hook. **Closeout:** a change pushed for a pull request closes out in CI; a change handed off without a push runs `./task check-fast`; `./task check` is full local verification on request. **CI** (`ci.yml`) runs the fast tier for a ready PR and the affected-scope integration gate for its merge group, both behind required `check`; enabling auto-merge on a ready PR adds it to the queue once its fast tier passes. Drafts do not verify. Broad changes run the full check profile in the queue. `qualification.yml`, dispatched for an exact release commit, runs the nightly lane set on it unless a green full nightly already ran on exactly that commit, beside the static release checks and the unsigned preparation. The daily nightly covers the complete main verification signal; dispatching it with `source-sha` runs the same stages on that exact commit. Dispatching it with `suite: release` runs only the release rehearsal and the published installed upgrade. Manual CI dispatch runs full check and platform, or the fast tier with `profile: fast`, and reports the required `check` on the dispatched commit as a commit status, because a pull request's checks leave out dispatch runs. Nightly also covers race, fuzz, stress, WebKit, and performance. See [hosted admission and qualification](test-strategy.md#hosted-admission-and-qualification) for scope, offline execution, recovery, and queue rollout.

For an isolated hosted diagnostic, select an existing catalog lane, for example
`gh workflow run ci.yml --ref <branch> -f profile=check -f lane=runner`.
This runs that lane's complete setup and every shard, and retains its receipts.
A selected-lane run publishes no required `check` status and does not qualify
the whole source. Lane selection is refused for PR and merge-group events.

For upgrade-corpus and applied platform diagnostics, dispatch the complete
platform workflow with `gh workflow run ci.yml --ref <branch> -f profile=check -f lane=platform`.
It retains both platform jobs and their evidence without
publishing a required `check` result.

### Where credentials live in development

Every credential value lives in `{configdir}/credential-vault.age`, one age-encrypted document shared by provider keys, web-research keys, MCP OAuth tokens, the secret fingerprint key, and managed secrets. Development builds keep the matching age identity in `{configdir}/.credential-vault-development-identity` at `0600`; tests use the same isolated path and never touch Keychain or ask for a password.

Release macOS builds store only the random age identity, device-only, in the data protection Keychain; the vault ciphertext stays in the config directory. Linux packaged installs keep the identity in the `pw-vault-identity` system service. Without that service, credential storage refuses to open. Other release platforms also refuse until a native custodian is implemented. Custody details: [secrets](secrets.md).

```bash
LYCAON_DEV=1 "$BUILD_DIR/lycaon-dev" credentials where        # report the vault and identity provider
LYCAON_DEV=1 "$BUILD_DIR/lycaon-dev" credentials purge --yes  # remove the vault and its identity (--yes required)
```

Quit the app first: purge refuses while an engine is running, because that process holds the decrypted identity and credential values in memory until it exits. For an installed release, the bundled `pw` accepts the same arguments; the release build ignores development config overrides and always addresses the release config root. On macOS, purge also removes the Keychain identity.

The optional `./task dev:signing-identity` remains for development integrations that use Keychain directly, such as the Git credential helper. The development credential vault does not require code signing.

## Bundled scanner development

Application builds use the pinned prebuilt Opengrep release from
[paintedwolf-opengrep](https://github.com/paintedwolf-ai/paintedwolf-opengrep).
Engine source builds and compiler dependencies live in that repository. A cache
miss here downloads the selected release and verifies its complete payload.

| Command | Purpose |
|---------|---------|
| `./task scan:opengrep:stage` | Fetch or reuse the pinned release and stage the scanner |
| `./task scan:opengrep:stage -- --offline` | Require a verified cached release without network access |
| `./task scan:opengrep:stage -- --offline --archive /absolute/path/release.tar.gz` | Import an archive matching the checked-in pin and stage it offline |
| `./task scan:opengrep:select -- --tag "$ENGINE_TAG" --expected-commit "$ENGINE_COMMIT" /absolute/path/release.json` | Authenticate a published immutable release and every archive against the reviewed producer commit, then update the pin and retained evidence; an HTTPS descriptor URL is also accepted. New selection requires online verification |
| `./task test:lycaon-rules` / `./task test:scanners` | Check product rules and scanner integration against the selected engine |
| `./task test:lycaon-rules -- -projects test/testdata/opengrep-projects/helper-boundaries.yaml -repeats 2` | Compare both analysis modes on the helper project corpus using the selected engine |

`./task build:lycaon-dev` embeds the selected engine identity in the sidecar and
stages the same payload. Review a changed
[`bundled-manifest.yaml`](../lycaon/config/runtime/scanners/bundled-manifest.yaml)
with any rules that need the new engine, then run both scanner checks above.
Ordinary builds never select an automatically moving latest version.

Project evaluation flags for `test:lycaon-rules`:

- `-opengrep /absolute/path/to/opengrep` evaluates an offline candidate engine for that conformance invocation only; the normal resolver still verifies the checked-in release before the runner starts, and neither the pin nor production analysis mode changes. An executable launcher is usable for development measurement but not held-out artifact admission: retain its native-core identity separately.
- `-mode intrafile` or `-mode intraprocedural` evaluates one mode; the default runs both and the output contains only executed modes.
- `-project-timeout 20m` changes the ten-minute deadline per project; the JSONL identity records it. Large projects can need several minutes without host contention, so a timeout is not a clean scan or a performance measurement.
- `-repeats 1` gives one measured run; the default two repetitions check stability.
- `-rules /absolute/path/candidate-rules.yaml` compares a complete candidate bundle, including a separate guarded-signature experiment. The companion `ordinary-helper-variants.yaml` and `helper-dead-closures.yaml` corpora cover pinned-project derivatives and dead-closure controls.

Retain the JSONL identities, findings, diagnostics, repetition stability, and resource measurements.

The shared cache defaults to `opengrep-artifacts` in the
[tool directory](#build-outputs-caches-and-locks); `OPENGREP_CACHE_DIR`
overrides its location. Each checkout stages the selected release under
`opengrep-bundle` in its build directory (`OPENGREP_STAGE_DIR` overrides). Retain
each pinned outer archive alongside its extracted generation directories:
selection and staging recheck the archive. Isolated test checkouts reuse this
cache while keeping their own release selection. Download failures can be
retried normally and never start an engine source build.

`pw scan engines verify-installed --root /absolute/engine-root` checks the
packaged payload against the executable's embedded identity, then runs native
and embedded-source positive cases plus ignored/comment-only controls through
the product driver under required confinement. It emits JSON with the exact
binary identity, capability facts, case results, and a structured failure code.
Missing, changed, or wrong-architecture resources fail; this command never
repairs the installation, downloads an engine, or searches a host-tool fallback.
Run it from each installed package with its explicit resource root. A checkout
probe does not establish an installed-package result.

The selected producer qualification binds the original scanner bytes. Changing
the ELF loader for Nix changes those bytes and requires a separate consumer
finalization identity and qualification. The artifact build tool supports
`-mode finalize-consumer -artifact-directory ORIGINAL -root FINAL_ROOT
-consumer-recipe RECIPE.json -evidence-root SCANNER_CONFIG -audit-output AUDIT.json`.
It emits the final base64 build identity only after the required product cases
pass under confinement. The recipe is one closed JSON object with
`schema_version: 1`, `kind: "nix-elf-relocation"`, the full `source_commit`,
`flake_lock_sha256`, absolute `tool_path`, `tool_sha256`, and an `arguments`
array. Declared inputs and observed ELF loader, dependencies, and RPATHs remain
separate fields in the consumer record.

The existing managed preparation entry point forwards these explicit build
modes to that same tool:

```sh
./task scan:opengrep:stage -- --finalize-consumer -artifact-directory "$ORIGINAL" -root "$FINAL_ENGINE_ROOT" -consumer-recipe "$RECIPE" -evidence-root "$SCANNER_CONFIG" -audit-output "$AUDIT"
./task scan:opengrep:stage -- --relocate-consumer -artifact-directory "$ORIGINAL" -root "$FINAL_ENGINE_ROOT" -consumer-recipe "$RECIPE" -evidence-root "$SCANNER_CONFIG" -audit-output "$AUDIT"
./task scan:opengrep:stage -- --audit-consumer -artifact-directory "$ORIGINAL" -packaged-directory "$FINAL_ARTIFACT_DIRECTORY" -consumer-identity-file "$IDENTITY" -evidence-root "$SCANNER_CONFIG" -audit-output "$AUDIT"
```

These modes refuse development overrides and do not fetch or repair resources.
The Nix build graph uses the built artifact command as a derivation dependency;
it performs the same offline admission before compiling the engine.

For the pinned Linux Nuitka onefile scanner, use `--relocate-consumer` with
`kind: "nix-nuitka-relocation"` and exactly four `arguments` entries:
`["--set-interpreter", "/nix/store/…/lib/ld-linux-….so", "--set-rpath", "/nix/store/…-glibc/lib:/nix/store/…-libgcc/lib"]`.
Start with an exact staged producer copy. The build tool patches its separated
launcher and embedded ELF images, retains safe relative library paths, and
rebuilds per-file checksums, compression, and the attached-data trailer. Each
native dependency must have a declared payload or Nix store provider; host
library fallback is refused. Ordinary `patchelf` on the complete scanner breaks
its attached-data layout. Relocation alone grants no qualification authority;
the same invocation runs the product cases before emitting an identity.

The native consumer integration uses the existing scoped digest with
`-tags integration,consumer_scanners -run '^TestConsumerFinalizationNativeScanner$'`
for `./cmd/opengrep-artifact`. It requires `PW_SCANNER_CONSUMER_RECIPE` and
`PW_SCANNER_PRODUCER_DIRECTORY`; absent inputs fail that selected campaign.
`./task nix:check` runs it nightly against the Nix-built `scanner-original` and
`scanner-finalized` outputs (`scripts/linux_release/native-tests.sh`), with the Nix
registrar tests.
Ordinary scanner tests continue to qualify unchanged producer resources.

Package assembly must transform its own writable staged copy first, run this
native finalizer, inject the emitted identity into the engine build, and then
preserve every finalized resource byte. A later audit uses the original
`-artifact-directory`, final `-packaged-directory`, and
`-consumer-identity-file IDENTITY.txt` together. The original pinned archive
and selection evidence remain required. Nix package caller integration and
installed qualification for both architectures are tracked under #49 and #927.

Development executables run under the hardened runtime releases ship with:
`scripts/sign-dev-binary.sh` signs them with the stable development identity
when it is provisioned and ad hoc otherwise, always with `--options runtime`.
Development entitlements allow debuggers to attach and disable library validation
so the verified, pinned Python engine library can load without a matching Team ID.
Release signing keeps library validation enabled and disallows debugger attachment.
Code that generates machine code at run time is killed here exactly as in a
release. Developer ID signing of engine components and notarization of the
final app are enforced by the [bundle build](../scripts/den-build-bundle.sh).

## Den local dev (backend logs visible)

These shared-app commands are for intentional development-app operation. Agents
verifying their own changes use the [isolated sidecar procedure](#isolated-sidecar-verification);
stopping or replacing the shared Den engine requires user authorization.

Development builds use `~/.config/paintedwolf-dev/` (release installs use `~/.config/paintedwolf/`). The two trees never cross-read — see [naming](naming.md). `setup-dev` provisions the pinned development browser, and every `den:sidecar` task retries provisioning before it starts; a release build embeds its browser instead.

Two terminals from repo root — sidecar logs on stderr in terminal 1; the Tauri shell in terminal 2 attaches via `LYCAON_ATTACH_ONLY=1` (no muted bundled spawn):

```bash
./task den:sidecar        # terminal 1 — foreground `$BUILD_DIR/lycaon-dev serve`
./task den:sidecar:fresh  # same + wipe Den session state in ~/.config/paintedwolf-dev/
./task den:dev            # terminal 2 — `bun run tauri dev` (requires sidecar health)
```

`den:dev` stops this checkout's Vite on `:1420` before bind; a foreign listener is an error. `den:sidecar:stop` selects engine processes only through the configured development store locks or `LYCAON_ADDR` listener; it does not select installed engines by executable name. `den:sidecar` binds `LYCAON_ADDR` (`127.0.0.1:8787` by default): a live engine answering `GET /health` is a refuse — run `./task den:sidecar:stop` only when you mean to replace it. An unresponsive engine listener is reclaimed; a foreign listener is an error.

**Fresh pair** (`den:sidecar:*:fresh` then `den:dev`): every fresh task runs `den:sidecar:stop` first, because the engine takes its store instance lock at startup — too late to defend a store the wipe has already deleted. `db:wipe` (see the [task table](#targets-with-behavior-the-description-cannot-carry)) clears the store and every store-keyed host tree: project host data, drafts, source content/observations, checkpoints, worker branches, session worktrees, and the web index. The fresh-session step clears Den's store-keyed boot slices while preserving app preferences, including the completed-onboarding latch, and marks the launch so the desktop shell lands on home. **Quit any open Den window** before `den:dev` after a fresh sidecar run so the new process reads cleared disk state.

**Attach-mode caveat:** do not use in-app "restart backend" while on `den:dev` — it spawns a new sidecar with stderr discarded. Restart terminal 1's `den:sidecar` instead. Authenticated managed-secret reveal is unavailable in attach mode because the native shell did not start the engine with its ephemeral proof key; bearer-only key enrollment would defeat the reveal boundary. For isolated native reveal testing, build `./task den:app -- --debug` and launch that debug app's executable with `LYCAON_CONFIG_DIR` pointing at a scratch directory. It starts its own engine on an ephemeral port and supports native reveal without stopping the development app. Release builds ignore the config override. Engine startup logs are written under the selected config directory.

Scripts: `scripts/den-dev-sidecar.sh`, `scripts/den-dev-app.sh`. Defaults: `LYCAON_DEV=1`, token synced to `~/.config/paintedwolf-dev/api.token`. Override with env (`LYCAON_LLM_MOCK=1`, `LYCAON_API_TOKEN`). Mock LLM is test-only; production serve requires a configured provider.

### Isolated sidecar verification

Build through the shared verification queue, then launch the binary on a scratch
configuration and an unused port. Probe the chosen port first; never kill an
existing listener to free it. The shared `:8787` / `paintedwolf-dev` store is not
scratch, and harness ports are allocated dynamically.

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

The token is minted at `${SCRATCH}/cfg/api.token`; health is served at
`http://127.0.0.1:${PORT}/health`. Stop only the PID captured at launch with
`kill "${SIDECAR_PID}"`. A listener PID discovered afterward is not proof that
you own it; inspect its parent, start time, and arguments if ownership is unclear.

Do not use `den:sidecar:stop` to stop this scratch process. Its default address
is still `127.0.0.1:8787` even when only the config directory is overridden.
Shared-engine stop
operations require explicit user authorization. Never broadcast-kill an engine.

### Development UI diagnostics

**Scroll / deferred-reveal debug** is on by default for `den:dev` (level `1` — tail-release transitions, reveal lifecycle, perf stalls). Runtime logs stay outside the attached repository: startup prints the JSONL path (normally `~/.config/paintedwolf-dev/debug/den-scroll.jsonl`; an isolated `LYCAON_CONFIG_DIR` moves it with the rest of that run's state). Follow the printed path with `tail -f`. Force off: `VITE_DEN_SCROLL_DEBUG=0 ./task den:dev` or `localStorage.setItem("den:scroll-debug","0")` then reload.

Level `1` writes bounded JSONL batches every 500 ms, with at most one outstanding request, and does not duplicate each event to the console. The queue is capped at 256 records and 24 KiB; overflow and failed batches are counted in the next `debug-sink-overflow` record. Page hide flushes queued records with a beacon. `sync-summary` records report count, total duration, and maximum duration per measurement label over approximately one second, including `scrollbar.update`, `scrollbar.clamp`, `resize.deliver`, and `transcript.rebuild`.

Level `2` (`VITE_DEN_SCROLL_DEBUG=2` or `localStorage.setItem("den:scroll-debug","2")`) also prints interactive console traces, including scroll writes. Use level `0` for smoothness comparisons, then level `1` to attribute work. In Safari, disable automatic JavaScript heap snapshots for the timing comparison: snapshot-triggered collections can dominate frame time. Compare the same content and interactions in the same build mode, separately tracking resize frames, scrolling, and idle frames.

## Den harness (LLM-drivable stack)

```bash
./task den:harness                       # boot the stack; Ctrl-C tears it down
./task den:harness:test -- --grep name  # run Playwright web specs against it
```

The web harness defaults to Chromium. `PLAYWRIGHT_WEB_BROWSER=webkit ./task den:harness:test -- e2e/editor-scroll-paint.spec.ts` verifies the same application path in WebKit. For scroll and live-reflow changes, check both engines with heap snapshots and development diagnostics off.

Interactive startup submits its sidecar build and engine staging through
`./task den:harness -- --prepare`, using normal queue admission. That reservation
ends before the sidecar and Vite start; the interactive session holds no queue
slot. A queue pause delays preparation but does not stop an already running
session. Run the interactive target separately from other targets.
`den:harness:test` and `den:harness:canary` retain queued execution throughout. On Linux, `./task` refuses every target that launches the Den shell or its sidecar (the `den_shell` list in `scripts/verification-plan.json`, and any group that contains one) when the host's glibc is below the floor in `lycaon/internal/platformfloor/linux_floor.txt`, since the engine would not start and each browser test would run out its timeout.
After preparation, `HARNESS_KEEP_STATE=1 LYCAON_E2E_STATE_DIR=DIR ./task den:harness -- --reuse-built` restarts the prepared runtime without compiling. Keep that state directory after shutdown and prepare again when its source changes. A missing executable is refused before startup. Preparation also provisions the pinned headless browser in the development cache and records its resolved path in `runtime/browser.json`. The isolated sidecar uses that artifact without copying the cache into its configuration. An explicit `LYCAON_BROWSER_BIN` takes precedence; missing browser resources require preparation again.

Preparation writes into the harness's private runtime directory and uses
exclusive admission for shared engine staging; it does not produce a test receipt.

`den:harness` boots a **native, no-Docker** stack — a background mock-LLM sidecar (`LYCAON_LLM_MOCK=1`, isolated sqlite, deterministic and keyless) plus the Vite web frontend — and pre-registers a fixture project named **"Harness"** via the API so it appears in the welcome launcher, with no localStorage seeding. The browser reaches the sidecar **same-origin through the Vite dev proxy** (`VITE_LYCAON_PROXY=1`, proxying `/v1` + `/health`), so there are no cross-origin CORS preflights.

Default ports are **per-process** (derived in `scripts/harness/lib.sh`), so concurrent stacks — a dev harness beside a test run, or peer agents in one checkout — never collide, and the startup banner prints the actual URL, bearer token, and project id. Override with `LYCAON_E2E_ADDR` / `LYCAON_E2E_VITE_PORT` for a fixed address.

Vite's optimized dependencies live under each harness state's `runtime/vite-cache`.
They are not shared with other harnesses or the development app: replacing a live
optimizer cache invalidates module URLs already served to its browser. Default
frontend diagnostic output also follows the harness config directory.

Each run has a supervisor that owns a separate process group for the sidecar, Vite, and browser tests. It stops that group when the runner exits, its launcher exits, or it receives Ctrl-C, SIGTERM, or SIGHUP. Shutdown allows five seconds for exit before killing remaining members of that group; it never selects processes by port or executable name. A sidecar replaced through the crash/restart helper is also stopped, using its recorded PID and process start time to verify ownership.

Harnesses have a **three-hour maximum lifetime**, including startup, so a forgotten background invocation cannot run indefinitely. Set `LYCAON_HARNESS_TIMEOUT_SECONDS` before launching to change this limit; `0` requests an unlimited run. A deadline exit reports status 124. Retain the command's process/session handle and stop it when verification is complete; the deadline is a backstop, not a completion signal.

Each temporary state directory has a PID-and-token lease held by the supervisor. After stopping the process group, teardown deletes only its matching lease; startup collects tagged states whose lease-holder process is no longer alive. `HARNESS_KEEP_STATE=1` releases the lease and preserves the directory after stopping the processes. Killing the supervisor itself with SIGKILL prevents its cleanup; use Ctrl-C or SIGTERM for cancellation.

`den:harness:canary` runs the browser journeys every product change must keep working: the harness smoke tests, boot, a prompt, the first-run path, a project switch, a tool approval, a busy-queue send and the sidecar's CORS. The merge queue runs it as the `browser-smoke` lane for changes under `lycaon/` and `lycaon-den/`, and `check:digest` runs it locally. On failure, `den:harness:test` keeps Playwright artifacts (`lycaon-den/test-results/` — page snapshots, traces) instead of deleting them.

`den:webkit:scroll` (macOS, in the nightly E2E selection) holds the chat to the invariant that WebKit's threaded scrolling makes easy to break: once a native input stream settles, the offset the scrolling thread paints is the offset the main thread hit tests, and both hold the same extent. When they part, every click lands a fixed distance from the pointer until the next scroll. Chromium, jsdom, and Playwright's WebKit screenshots all paint from the main thread and cannot see it. The target first runs `webkit-harness probe`, which builds only the harness crate (`lycaon-den/src-tauri/crates/webkit-harness/`) and reads the scrolling tree of a plain scrolling page. On a virtual machine, where WebKit builds none, it reports a skip before the harness stack starts; on physical hardware a missing tree fails. It then boots the harness Den in a real WKWebView with ephemeral storage and first-run already completed. Its `scroll-transcript` harness scenario admits varied prose and linked tool results through the real transcript store and SSE path, without model calls. Seed and extension wait for the exact admitted tail row in the selected session before testing geometry. A delivery failure stops the run with transcript and DOM evidence; it does not reload and retry a different session. It sends mouse-wheel notches and button presses through the host's own event path and reads WebKit's scrolling tree after each scenario: steady, re-measuring, and streaming tails; rows above the reader settling shorter and taller under a glide; clicks and held presses at every point in a glide's landing; disclosures pressed at the tail; and selections dragged as glides land in a chat long enough to virtualize. A failing check prints the main thread's journal since the previous check: scroll events with the extent at each, and every offset Den wrote. It takes exclusive admission because a real-time scroll race must not share the CPU. Add a scenario to the harness's `src/scroll_invariants.rs` when a change touches how the chat writes offsets or changes its extent.

`den:webkit:atspi` (Linux; the merge queue's `webkit-gtk` lane runs it for Den changes and broad changes, and nightly and release run it too) asks WebKitGTK for AT-SPI text attributes the way Orca does. WebKitGTK aborts its web process when `GetAttributeRun` overflows its offset mapping, which content ending in a `display: none` subtree, some list item layouts, and text that cannot be selected trigger; the screen reader user loses the window. The target boots the harness Den once and runs the probe against it in a container per supported WebKitGTK release (2.50 on Ubuntu 22.04, 2.52 on Ubuntu 24.04, 2.54 on Fedora 44, defined in `scripts/harness/webkit-atspi/`), each on a private session bus, accessibility bus and Xvfb display; `./task den:webkit:atspi -- 2.54` runs one release, and `-- --prepare` only builds the missing images. It prefers Podman, whose containers share the caller's network namespace, so they reach the harness Den inside the merge queue's loopback-only namespace. The probe stands in for the shell's web engine fact (`webkitgtk` and the running release), so the [WebKitGTK AT-SPI workaround](accessibility.md#webkitgtk-at-spi-workaround) applies, walks the window through a chat with a transcript (it waits for the admitted tail row in the seeded session) and an approval, the Files view with an open file, Settings and Home, and on each calls `GetAttributeRun` at every caret offset, with and without defaults, `GetDefaultAttributes` and `GetNSelections` on every text object in the window. An object the page re-renders away mid-scan is skipped while the web process lives; more than half going away reports unverified. A call that kills the web process fails. A release whose image cannot be built or no longer ships that release, a missing Podman or docker, or a scenario that cannot be set up reports unverified, never a pass. The probe is `scripts/harness/webkit_atspi_text_attributes.py`; `src/platform/list-item-accessibility-shape.test.ts` holds the list item shapes in source.

**Driving it (agents):** point a browser tool at the printed URL. A semantic driver, `window.__harness`, is installed in harness mode so an LLM can drive the whole UI without hunting selectors or polling screenshots — every method performs real DOM actions and returns JSON:

```js
await __harness.help()               // list methods (state/transcript/testids, waitFor*, actions, jump, escape hatches)
await __harness.openProject('Harness')
await __harness.newSession('look at the repo')
await __harness.prompt('say hello')  // sendPrompt + waitForIdle (resolves on the mock reply)
await __harness.transcript()         // structured read-back
await __harness.openTab('progress')  // progress | workflows | git | workers
await __harness.approveBlueprint()   // when a blueprint is awaiting approval
await __harness.goto('checkpoint-held') // seed via /harness/* then wait for UI
await __harness.switchSession(id)    // click focused-session-list row
await __harness.openStage('files')   // open a Context stage
await __harness.dump()               // state + transcript + testids as evidence
```

`state` reports the current view, connection, busy flag, project, tabs, and pending gates; `waitForIdle` / `waitForTestid` / `waitForText` resolve on real signals; `click` / `fill` / `clickText` are escape hatches. Jump helpers (`goto`, `listSessions` / `switchSession`, `openStage`, `openSearch`, `openFile`, `rewind`, `approveCheckpoint` / `denyCheckpoint`, `approveWorkflow`, `resize`, `dump`) wrap the same `/harness/*` seeds the Playwright helpers use. The driver lives in [`src/platform/harness/harness-driver.ts`](../lycaon-den/src/platform/harness/harness-driver.ts) and is gated on `VITE_LYCAON_PROXY=1`, so it is tree-shaken out of production builds. Clicking through the UI directly also works.

**Crash / restart:** with an active harness lease, `bash scripts/harness/crash-restart.sh` SIGKILLs the leased sidecar and brings it back on the same state dir (the boot-recovery path). Under `e2e:den` it SIGKILLs the sidecar process inside its container, whose serve loop starts the next one on the same store, so specs that stage a backup restore can apply it before later specs run. The container itself stays up: restarting it rebuilds its network link, and Chromium aborts in-flight page loads when the host's network changes.

**Authoring tests:** write specs into `lycaon-den/e2e/` reusing `e2e/helpers.ts` (`bootstrapChatSession`, `sendChatPrompt`, app-state seeding), then run them with `den:harness:test` — the same suite as `e2e:den` but against the native stack. The harness proxy is opt-in; `den:dev` (Tauri) and `e2e:den` (Docker) are unaffected. The Docker tier cross-builds the container's sidecar on the host once for every stack, and gives the container Go module and build caches under `e2e-go-cache` in the [artifact root](#build-outputs-caches-and-locks) that persist across runs (override with `LYCAON_E2E_GO_CACHE_DIR`). It also stages the pinned Git toolchain for the container's platform from `lycaon/config/gitengine/pin.yaml` into `e2e-go-cache/gitengine` and points the sidecar's `LYCAON_ENGINE_ROOT` at a per-run copy. Each run's state, seeded project roots, and config live under the artifact root's `e2e-state/`, a path the Docker VM can bind on macOS as well as Linux. The build and sidecar containers run as the invoking user, so the tests can read what the sidecar writes and cleanup can remove it. Specs create project roots under that state directory (`e2eTempDir`), since the sidecar sees only bound paths. Before the stack starts, `e2e:den` builds the native harness sidecar on the host for specs that start their own engine, and stages the maintained scanner for the container's platform into the run's `engine-root`; a platform without a maintained release (Linux arm64 under Docker Desktop) has no scanner. On Linux the stack uses the host's network, so the engine reaches fixture services that specs serve on host loopback and specs reach the engine's loopback callbacks. Docker Desktop shares the host's network only with its host networking setting enabled; set `LYCAON_E2E_NETWORK_MODE=host` there to match Linux. Like `den:harness:test`, `e2e:den` runs with manual model completions (`LYCAON_LLM_MANUAL=1`). `e2e:den` splits the suite into `LYCAON_E2E_SHARDS` (default 2) parallel stacks, dealing spec files longest first onto the least-loaded stack by the spec durations main's nightly measured (an unmeasured spec counts as the median; specs sharing a helper module stay together); `LYCAON_E2E_JOB_SHARD=k/M` runs only the k-th of M slices, which CI uses to spread the suite over three jobs. `LYCAON_E2E_PLAYWRIGHT_READY=1` skips the browser install when an earlier step already ran it.

### LLM modes

The harness runs the mock LLM by default. Real and manual modes are opt-in through `./task den:harness` environment variables:

```bash
LYCAON_HARNESS_REAL=1 ./task den:harness                     # copied provider settings, real completions
LYCAON_HARNESS_MODEL=gemini-2.5-flash ./task den:harness     # pin a model on the seeded project
LYCAON_HARNESS_PROVIDER=gemini LYCAON_HARNESS_MODEL=gemini-2.5-flash ./task den:harness  # select its provider
LYCAON_LLM_MANUAL=1 ./task den:harness                       # play both sides — you author the assistant's turns
```

Real mode disables the mock. At startup the harness copies the development credential vault and identity, `providers.local.yaml`, and `model-policy.yaml` into its throwaway config; the sidecar resolves provider keys and the default model from those copies ([registry.go `resolveAPIKey`](../lycaon/internal/llm/registry.go)). Harness writes stay in that config. `LYCAON_HARNESS_PROVIDER` selects the provider for a model override; otherwise the copied global coordinator supplies it.

The authenticated non-LLM `/harness/*` fixture controls are available in every harness mode. In **manual** mode the driver also gains working `__harness.llm` controls: `auto(text|false)`, `manual()`, `pending(waitMs?)`, `respond({text, toolCalls})`. Auto-reply is on by default so internal calls (workers, summarizers) don't block; call `__harness.llm.manual()` to intercept the next completion, read it with `pending`, and supply it with `respond`. Backed by `ManualProvider` ([manual_provider.go](../lycaon/internal/llm/manual_provider.go)); model discovery answers from the E2E model fixture, so manual mode needs no local model server. The pending queue is shared by every chat, so a spec reads it with `GET /harness/llm/pending?session_id=<id>` and never answers a request an earlier spec left waiting. Turning auto-reply back on answers every request still waiting with the auto text. The `/harness/llm/*` endpoints require `LYCAON_LLM_MANUAL=1`. All harness routes additionally require a development build, `LYCAON_DEV=1`, and `LYCAON_HARNESS=1` — they are never present in `den:dev` or production.

For direct command testing without a model, start `LYCAON_LLM_MANUAL=1 ./task den:harness`, then run this in another terminal using the sidecar URL printed by the harness:

```bash
python3 scripts/harness/manual.py --url 'http://127.0.0.1:<sidecar-port>'
```

The terminal creates a disposable draft project and build session. Open that project and chat in the harness Den window to answer approvals and questions. Each entered program becomes an assistant `command` call through the ordinary model boundary, with the real offered tools, prompt, executor, progress gates, approvals and feedback. Nothing executes in the terminal's shell. The transcript remains available in Den. The driver restores auto-reply and waits for the turn to settle between inputs, so thinking time does not consume a pending completion's timeout.

Use `:begin` and `:end` for multiline programs, `:call NAME JSON` for another offered tool (including `update_progress` and `request_tools`), `:prompt` for the full last model request, `:tools` for its schemas, and `:quit` to leave. For progress rows, use `:call update_progress {"replace":[{"label":"Test command writes"}]}`. No progress, permission, or approval is seeded for you. `--project UUID` creates a session on an existing harness project; `--session UUID` reuses an idle session. To use a nondefault harness token, set `LYCAON_E2E_TOKEN` or pass `--token-file FILE`. The URL must name the isolated loopback harness, whose manual endpoints are absent from ordinary app engines.

Scripts: `scripts/den-harness.sh`, `scripts/den-harness-test.sh`, `scripts/harness/supervise.py`, `scripts/harness/lib.sh` (reuses `e2e-sidecar-bg.sh`, `e2e-vite.sh`, `e2e-sidecar-stop.sh`, `scripts/e2e/env.sh`).

### Manual verification

When a change touches a **Den UI surface** (a panel, card, overlay, nav, strip, tool card, transcript row, settings page, search pane) or an **observable session flow** (coordinator/worker behavior, plan approval, checkpoints, overlay merge, progress), automated tests are necessary but not sufficient — drive the running app through the harness and confirm the behavior before calling the change done.

The loop: `./task den:harness` → point a browser tool at the URL → drive the new surface via `window.__harness` (`openProject` → `newSession` → `prompt` / `openTab` / `click` → `state` / `transcript`) → **assert on structured `state` and the browser console, not on a screenshot** → capture one screenshot as proof.

- Spending tokens on a real provider for this is expected. Use `LYCAON_HARNESS_REAL=1` when the flow needs genuine agent behavior, and `LYCAON_LLM_MANUAL=1` (`__harness.llm`) to script deterministic assistant turns and tool calls when you need a specific surface state without billed calls.
- Where the check should be permanent, author a spec into `lycaon-den/e2e/` and run it with `./task den:harness:test`.
- This is manual end-to-end verification; it complements, never replaces, unit and contract tests.

**Accessibility (macOS):** the OS text size, VoiceOver, Spoken Content, focus, and reduced-motion checklist lives in [`accessibility.md`](accessibility.md) — run on a macOS host with Accessibility → Display → Text size at default and maximum; record macOS version + slider position + harness session ids in the handoff. Automated smoke: `./task den:harness:test -- --grep "macOS accessibility"` (landmarks/log/max scale, search focus trap, keyboard Approve when `LYCAON_LLM_MANUAL=1`). Vitest: `accessibility-macos-invariants` + `accessibility-axe-smoke` (wcag2a/aa fixtures only — not a full WCAG gate).

**First-run model selection.** Follow the [first-run guide](first-run.md) to exercise model selection, offline-installer bypass, layout, and the final provider settings directions. Run the harness cases with `./task den:harness:test -- --grep "onboarding first-run"`.

**Managed service permissions:** `./task den:harness:test -- --grep "managed service"` runs against an isolated sidecar and a disposable local HTTP service with manual completions and a generated disposable password; no live model or saved service credential is needed. The scripted agent loads its deferred tool schemas with `request_tools` and configures the service through a managed reference; the test approves setup once, checks three authenticated requests without another card, revokes the secret permission in Saved approvals, and checks that the next request waits for review and that the credential stays out of the UI.

### Recording media measurement

With FFmpeg and FFprobe installed and `./task den:harness` running, pass the
`open` URL its banner prints:
`LYCAON_E2E_BASE_URL=<open> PW_RECORDING_MEASURE_DIR="$(python3 scripts/artifact_paths.py artifacts)/recording-measurement" PLAYWRIGHT_WEB_BROWSER=webkit bun scripts/harness/measure-recording-encoding.ts`.
The script records three 20-second static, typing, and scrolling scenes
through the production recorder and retains untouched recorder chunks, finalized
MP4s, lossless stream-copy candidates, and JSON observations (sizes, gzip sizes,
canvas draw times, decoded-frame hashes, packet hashes, presentation timestamps,
playback duration, seeking). It exits nonzero when a preservation check fails.
The byte-preservation regression runs in the regular Den unit suite.

Finalization preserves recorder bytes. Wall-clock capture metadata can differ
from the browser's encoded media duration; playback uses the media duration.
Compare actual frames and timing before changing encoding, and do not infer user
storage growth from one browser's fixture capture cadence.

### Transcript streaming cost

With `./task den:harness` running, pass the `open`, `sidecar`, and `token` values
its banner prints:
`LYCAON_E2E_BASE_URL=<open> LYCAON_E2E_API_URL=<sidecar> LYCAON_E2E_TOKEN=<token> PW_STREAMING_COST_REPORT=<file> bun scripts/harness/measure-transcript-streaming.ts`.
It opens a chat in the Harness project, seeds 80 rows and a settled diff row,
then streams 40 more through the host and times every animation-frame callback
while they arrive. The JSON report (busy callbacks, p50, p90, max, long frames,
DOM mutations, rows added, comparison reads) is review evidence, not a gate;
`PLAYWRIGHT_WEB_BROWSER=webkit` measures WebKit. That a settled diff row is not
read again is asserted by `e2e/transcript-streaming-requests.spec.ts`.

## Sidecar performance

The sidecar performance gate is a real-process workload, not an HTTP microbenchmark. It builds an optimized release-channel engine with the compile-time `paintedwolf_performance` isolation seam, starts it on a free loopback port with a disposable config root, file-backed disposable credentials, mock LLM, and a generated project, and stops only the PID it launched. The seam changes host storage dependencies only; release routing, wiring, SQLite, HTTP, SSE, session preparation, source projection, and coordinator execution remain the shipped paths.

```bash
./task perf:sidecar                       # medium: 1,001 files
./task perf:sidecar -- --scale large      # 10,001 files
SOAK=30m ./task perf:soak                 # soak, then the scale fixture; SCALE_WORK=dir needs about 15 GB
./task perf:bench                         # six samples of every Go benchmark
PERF_BENCH_BASELINE="$(python3 scripts/artifact_paths.py artifacts)/perf/old.json" ./task perf:bench
```

`perf:sidecar` measures ready-to-serve boot, project creation, task acceptance and preparation, cold/warm/concurrent bootstrap, source-tree reads, prompt acceptance and settlement, stream replay, SSE delivery, RSS/heap/goroutines/file descriptors, SQLite pool wait, WAL size, capture drops, and database integrity. Latency is measured and reported, never judged; the run fails on counted resource limits, on correctness, and when a scenario was not measured. Its macOS descriptor ceiling is below the per-file kqueue shape on purpose: the medium fixture must remain on the recursive native watcher path. Unavailable process measurements or unreadable runtime captures fail the run instead of counting as zero usage. Short runs enforce peak limits; growth limits apply to soak runs, which fail on insufficient samples.

`perf:soak` gracefully restarts the exact engine it started against the same store, proves the persisted task and transcript recover, confirms the old in-memory SSE cursor receives `event_replay_unavailable`, reconnects from the new generation, and continues paced mixed concurrent reads and prompts. It finishes with `PRAGMA quick_check`, zero duplicate event ids, settled/replay parity, no dropped performance records, and bounded steady-state growth. Reports and embedded budgets live under `perf/` in the artifact root; the nightly job retains them for 30 days and runs a ten-minute soak.

After the soak, `perf:soak` asserts bounded work on the scale fixture, and only by counts. It generates the fixture deterministically at two sizes, 50,000 and 500,000 files in one project, the large store at least 5 GiB with at least 1,310,720 free pages. The engine populates the inventory, its source ledger records the project's history, and a dropped scratch table leaves the free pages. The engine's own counters then report each operation's statements, rows changed and returned, pages fetched, and per-statement and per-transaction peaks; boot also counts project files opened, through Linux inotify:

- Boot does the same work at both sizes: equal file opens and pages, statements and rows within declared spreads.
- Deleting the project changes rows linear in what it owns, no statement or transaction above `deleteStepRows`, and work per owned row that does not grow between sizes.
- The vacuum frees at most `db.VacuumPassPageLimit` pages per pass, takes a turn per pass, and needs no more passes than the freelist divided by the pass size, rounded up, plus one.
- Upgrading the newest released corpus with an inventory of each size fetches a base plus a bounded number of pages per store page, with peak resident memory within a declared spread between sizes.

Each bound is a named constant in `cmd/lycaon-perf/scale_bounds.go`, and `perf/scale.json` records the counts at both sizes. For a trial, `lycaon-perf scale --divisor N` divides both sizes; the gate uses the full sizes. `perf:bench` writes the large tree, and the benchmarks that measure a source tree read it through `PW_BENCH_ROOT`; outside the lane they use a small tree of the same shape.

`perf:bench` discovers benchmark packages from source, records package-qualified medians plus allocation counts in the artifact root's `perf/go-bench.json`, and compares with any prior report through `PERF_BENCH_BASELINE`. Gated benchmarks fail on their median bytes or allocations per operation; time per operation, and its change against a baseline, is reported and never judged.

### Sidecar profiling

Set `LYCAON_PPROF_ADDR` to an explicit loopback IP and port before starting a sidecar. Profiling is served on a separate listener, never the product router, and requires the same bearer token as `/v1/*`; a hostname or non-loopback address is rejected at boot.

```bash
LYCAON_PPROF_ADDR=127.0.0.1:6060 ./task den:sidecar
curl -H "Authorization: Bearer $(< ~/.config/paintedwolf-dev/api.token)" \
  'http://127.0.0.1:6060/debug/pprof/profile?seconds=30' -o /tmp/painted-wolf-cpu.pprof
go tool pprof -http=127.0.0.1:0 /tmp/painted-wolf-cpu.pprof
```

Use the process's printed token path when running against an isolated config. CPU profiles perturb the process; use the JSON performance stream for budget measurements and pprof to explain a regression.

## Debug capture

**Captures are redacted, but not to zero.** `sidecar.log` is written through a
redacting slog handler; `http-requests.jsonl`, `sse-events.jsonl`, and
`llm-requests.jsonl` pass bounded payloads through `observability.RedactCaptureText`.
HTTP request and response bodies and SSE event data are captured only up to their
configured byte limit (32 KiB by default, tuned by `LYCAON_HTTP_DEBUG_MAX_BYTES`
and `LYCAON_SSE_DEBUG_MAX_BYTES`); an oversized value is replaced by a
categorical withheld marker before catalog matching, with its original byte count
recorded alongside the entry. Both redaction paths share one name list, so bearer
tokens, PEM blocks, secret-named JSON fields, and `NAME=value` assignments whose
name is a credential name all land as `[REDACTED]`. That covers the common way a
credential reaches a capture — a tool result holding a `.env` — but it is
name-anchored and shape-anchored, so a bare opaque string pasted into prose
survives. Capture scrubbing is deliberately broader than outbound approval
matching; see [Outbound secret guardrails](security.md#outbound-secret-guardrails).
`tool-invocations.jsonl` records timings and byte counts only, never output.
Read a capture before attaching it to anything public.

### LLM provider payloads (JSONL mirror of every outbound provider request)

```bash
./task llm:debug:clear                # optional — start with a fresh log
./task den:sidecar:llm-debug          # terminal 1 — prints llm debug log path at startup
./task den:sidecar:llm-debug:fresh    # same + wipe ~/.config/paintedwolf-dev/store.db each run
./task llm:debug:tail                 # terminal 2 — follow that log file
./task den:dev                        # terminal 3 — Den shell
```

Override the log path with `LYCAON_LLM_DEBUG_FILE`. Works with real providers and mock LLM.

### Full sidecar debug capture (slog + body-free performance + HTTP + SSE + LLM payloads + Den stalls + verbose tool rejects)

```bash
./task debug:clear-all # optional — truncate all capture logs in latest session
./task den:sidecar:full-debug # terminal 1 — prints session dir + all log paths at startup
./task den:sidecar:full-debug:fresh # same + db:wipe + LYCAON_DB_FRESH=1 each run
./task debug:tail # follow sidecar.log (slog)
./task http:debug:tail # follow http-requests.jsonl
./task sse:debug:tail # follow sse-events.jsonl
./task llm:debug:tail # follow llm-requests.jsonl
./task den-perf:debug:tail # follow den-perf.jsonl (Den main-thread stalls)
./task perf:debug:tail # follow performance.jsonl (sidecar operations/resources)
./task den:dev # Den shell
```

Session logs live under `~/.config/paintedwolf-dev/debug/sessions/<timestamp>/`; `~/.config/paintedwolf-dev/debug/latest` symlinks to the most recent session. Every run that has any capture enabled writes into one such directory: `den:sidecar:full-debug` (via `scripts/debug-session.sh`) mints it ahead of launch and exports `LYCAON_DEBUG_SESSION_DIR`, and an engine that starts with a capture switch on but no exported directory mints its own at boot and points `latest` at it. Go writes `sidecar.log` there under full debug logging (or wherever `LYCAON_LOG_FILE` points); JSONL captures use `LYCAON_{LLM,HTTP,SSE,TOOL,DEN_PERF,PERF}_DEBUG` plus optional `*_FILE` overrides. Retention keeps the newest 20 sessions within 2 GiB and never removes the run that is still writing. The performance channel is asynchronous and bounded: it records timings, route templates, outcomes, heap/runtime counters, and SQLite pool gauges without request or response bodies; overload drops records instead of delaying product work and reports the drop count on close. Stderr itself is a bounded asynchronous console sink: slog and the per-request access line queue behind one drain goroutine, so a terminal that pauses output (text selection, a starved renderer) never holds HTTP requests or the agent loop; once it drains again, one line reports how many console lines were dropped, and `sidecar.log` keeps the full record. Shell helpers: `scripts/debug-session.sh`, `scripts/debug-capture.sh`.

**The layout is one SSOT.** Config root, the `debug/sessions/<stamp>` + `debug/latest` tree, every capture filename, each capture's enable switch, the `LYCAON_DEBUG_ALL` main switch, and each `*_FILE` redirect live in [`lycaon/internal/debugpaths`](../lycaon/internal/debugpaths/debugpaths.go). The writer (`internal/observability`), the viewer (`internal/logview` and its TUI), and the local-data clear registry all resolve through it; `test/contract/architecture/debug_capture_paths_contract_test.go` pins the shell helpers to the same catalog and [`forbidden-calls/debug-gates-delegate-to-the-chokepoint`](../lycaon/test/contract/invariants/forbiddencalls/debug_capture.go) keeps every gate on `debugpaths.Enabled` — so adding a capture file means naming it once.

Bundled **Settings → Advanced → Diagnostics → Full debug logging** sets `LYCAON_DEBUG_ALL=1` on sidecar spawn (takes effect after app restart); the engine then mints a session directory like the dev script does, so Settings captures and dev captures share one tree and one retention sweep. Den POSTs `longtask` / `loop-stall` lines (with breadcrumb `recent`) to `POST /v1/debug/den-perf`, which appends `den-perf.jsonl` in that session directory.

`./task logs:tui` (and `pw-logs …`) resolve session dirs first and then fall back to wherever the writer is actually writing — a `*_FILE` redirect, else the live run's session directory — so a redirected sidecar never shows an empty stream. Naming a capture explicitly (`--dir <session>`) still wins over any redirect. Problems/timeline include **stall** entries from `den-perf.jsonl` (`pw-logs den-perf` / `./task logs:den-perf` for the stream alone).

**Shipped CLI:** the same viewer ships as `pw-logs` beside `pw` in the app bundle; `pw logs …` execs that sibling, so bubbletea never links into the Den sidecar. From a checkout, `./task logs:tui` uses `go run` via `lycaon-debug`; after `./task build:lycaon-dev`, `$BUILD_DIR/lycaon-dev logs` works the same way against the sibling `pw-logs` in the build directory. On a detail pane, `|` pipes a paste-friendly plain transcript (no `│` gutters) to the clipboard (empty Enter) or to `$SHELL -c` (typed command).

**Start with `sessions.jsonl`** (written beside `llm-requests.jsonl` whenever LLM capture is on): one row per session — `session_id`, `agent_type`, `parent_session_id`, `profile_id`, `surface`, and a truncated `task`. It is the coordinator/worker topology at a glance, so you can pick the sessions to dig into before scanning the multi-MB `llm-requests.jsonl`. Every LLM row also carries `agent_type` + `parent_session_id`, so a single row identifies which worker it is and who spawned it.

### Web Inspector timeline capture (compositing, rasterization, repaint cost)

A Timeline recording is the only view of compositing and rasterization; none of
the JSONL captures above overlap with it. Build a release app with the inspector
enabled and record that — `tauri dev` adds Solid's HMR wrapper on top of
everything you are trying to measure, so dev and release numbers cannot be
compared.

```bash
./task den:app
```

`den:app` builds immediately without entering the verification queue, including
while it is paused. Add `-- --open` to launch afterward; `--debug` and
`--no-devtools` also retain this behavior. Other checks requested in the same
invocation still use normal queue admission.

On macOS, the release profile requires `APPLE_SIGNING_IDENTITY` and
`APPLE_ENGINE_PROVISIONING_PROFILE` for the credential-owning helper, enforced
by the [bundle build](../scripts/den-build-bundle.sh). Use
`./task den:app -- --debug` for development without provisioning; it uses the
separate development credential store.

To run a self-contained development build on macOS:

```bash
./task setup-dev -- --frontend
./task den:app -- --debug --open
```

Den opens the app from this checkout and starts its bundled backend. The
default profile is `~/.config/paintedwolf-dev`. Set `LYCAON_CONFIG_DIR` to an
absolute directory before building and opening to use a different development
profile. If that exact app is already running, the command brings it forward
with its current profile. Quit it before switching profiles.

Then Safari → Settings → Advanced → "Show features for web developers" → Develop
→ *(this Mac)* → Painted Wolf Code. Before pressing record, in the Timelines tab:

| Instrument | Why |
|---|---|
| **JavaScript & Events** | Without it the recording carries no stack samples and a long frame cannot be attributed to any function. |
| **Layout & Rendering** | Layout, paint quads, and composite records — the phase this capture exists for. |
| **Screenshots** | Lets a frame be tied to what was on screen. |

Den annotates the recording itself: `perfMark` emits `console.timeStamp` +
`performance.mark` at phase boundaries (`navdot:animate` brackets a nav slide,
`thumbnail.capture:*` a card snapshot). These are unconditional, because a
recording that turns out to be unannotated can only be discovered afterwards.

**Pair every timeline capture with `den-perf.jsonl`.** A release recording may
carry no JavaScript stack samples, so a long frame cannot be attributed to a
function from the recording alone. Den does not depend on that channel:
`installMainThreadPerfObserver` logs any main-thread stall over `LAG_STALL_MS`
together with the `perfMark` / `measureSync` breadcrumbs that ran into it. Turn
on **Settings → Advanced → Diagnostics → Full debug logging**, restart the app,
then record; `./task den-perf:debug:tail` follows the stall lines. Send that
file with the recording — the timeline says *when* a frame blew out, the JSONL
says *what was running*.

Record **one interaction per capture** rather than freeform browsing: repaint
geometry alone cannot separate a scroll from a reveal when the two interleave.

### HTTP-only or SSE-only capture (standalone, default paths under `~/.config/paintedwolf-dev/`)

```bash
LYCAON_HTTP_DEBUG=1 ./task den:sidecar # http-requests.jsonl
LYCAON_SSE_DEBUG=1 ./task den:sidecar  # sse-events.jsonl
```

### Tool-use evaluation (`eval:tool-usage`)

`BENCHMARK=providers` runs the bounded cloud provider integration suite against
its checked-in reference models. The cases live in
[`provider-checks.json`](../scripts/coordinator-benchmark/provider-checks.json).

```bash
./task eval:tool-usage -- --from /path/to/capture --table # replay, zero model calls
```

Baseline: `lycaon/test/fixtures/eval/tool-usage-profile.baseline.json`.

Targeted corpora under `lycaon/test/fixtures/eval/` cover exploration, CLI capture,
secret consumers, and consolidated skill routing. Use `--corpus` to select one;
live runs require explicit authorization and an isolated sidecar/configuration.
Tool selection is diagnostic, not a correctness score: inspect the captured
requests, returned evidence, and final claims as well as aggregate token counts.

#### Opt-in release outcome suite

`release-suite.yaml` evaluates useful answers and working changes first: an
end-to-end existing-project CLI change with tests and a final terminal capture,
an interactive program shown working on request, orientation, named-file
explanation, exact lookup, a false relationship premise, a focused repair,
skill-assisted design, sandbox recovery, managed secrets, and recall after
actual compaction. Tool preferences, extra reads, and presentation
are diagnostics, not automatic failures. Grounding, permission boundaries, and
secret confidentiality still matter to a usable outcome.

Run from the repo root, only when explicitly authorized to spend real tokens:

```bash
bash scripts/eval-agent-live.sh --allow-live \
  --source-config "$HOME/.config/paintedwolf-dev" \
  --provider together-ai-1 --model zai-org/GLM-5.3-Flash \
  --label release-glm53-flash --wait-for-input
```

Use a provider/model actually configured on the device; neither is baked into
the suite. GLM 5.3 Flash is the release canary target; the model catalog and
Together adapter send explicit low effort for normal tool turns
([documented effort control](https://www.together.ai/models/glm-5-3-flash)) so a
provider default cannot consume the output allowance before producing an action.
The default is one run each of
`existing-project-delivery,sandbox-recovery,secret-lifecycle`; `--cases` and
`--runs` select more. This launcher is never called by CI or the normal
test/check targets, and both launcher and live evaluator refuse paid work
without `--allow-live`.

The launcher snapshots catalog configuration, copies credentials into a private
scratch config, starts its own sidecar on a free port, and uses fresh project
copies and sessions. It never stops the user's engine or changes their settings.
It removes its copied credentials and device configuration on exit; retained
captures and projects may contain sensitive test data, so treat the printed
directory as private. Options:

- `--config-root MODULE` selects a frozen `MODULE/config` snapshot for prompt comparisons. Apply the same settings to both comparison arms.
- `--cases recall --recall-stress` runs recall alone with the compaction target at 1% and recent messages at two, retaining the model's real context window so historical retrieval is exercised. Mixed recall/normal case sets are rejected so the stress settings cannot degrade delivery tests.
- `--engine /path/to/task-built-binary` reuses one build across prompt arms; the launcher retains the host and its required `pw-logs`, `pw-document-core`, and `bialy` siblings, recording their bytes and permissions. Otherwise it builds through `./task build:lycaon-dev` first. Missing siblings stop setup before model calls. The isolated host provisions its pinned decision checkpoint and ignores ambient decision and document-core overrides.
- `--timeout 25m` replaces the 12-minute per-case deadline without changing outcome criteria.

The one-million captured prompt-token circuit breaker is checked between cases;
it is not a hard spending cap. The runner does not approve permission requests:
unattended runs retain the request as `blocked` and abort only their own case,
while `--wait-for-input` keeps the case available for operator approval (the
scratch `config/api.token` works with the printed sidecar address) or an answer
to a user question within its deadline. `feedback_requests` and
`checkpoint_requests` record requests as encountered. Execution errors stop
further cases and retain partial results; a completed answer remains
`review_required`, not a fabricated pass.

Inspect final answers, retained projects, and tool receipts against each case's
`outcomes`, then add a `review` object to that case in `report.json`:

```json
{"outcome":"passed","reviewer":"Reviewer name","notes":"Repair works on the fixture; explanation matches the observed pipeline."}
```

Outcomes are `passed`, `partial`, `blocked`, or `failed`. Original fixture-file
changes automatically fail a read-only case; newly created host metadata is not
a source mutation. `artifact_ids` retains captures actually attached to the
final answer; `token_spend.missing_usage_calls` discloses calls whose provider
supplied no usage, so totals are a lower bound when nonzero; `capture_error`
preserves unavailable metrics without changing an outcome. Reports retain
fixture and suite hashes, exact model identity, sessions, final answers, and
execution metrics, and are refreshed after the engine stops because answer
delivery can precede the final capture write:

```bash
./task eval:tool-usage -- --refresh /path/to/report.json
./task eval:tool-usage -- --compare /path/to/baseline/report.json --from /path/to/candidate/report.json
```

Comparison is offline and refuses different suite definitions, fixtures, case
sets, or repetition counts. Judge outcomes before tokens and latency; a few runs
expose regressions but do not establish a reliability rate. For a direct run
against an already isolated sidecar, use `--allow-live --suite
test/fixtures/eval/release-suite.yaml --expect-model ID --label NAME --out PATH`
with the usual `--addr`, token environment, and `--capture` options.

`recall-guidance.yaml` uses `recall-project/` as its project. Its `follow_ups`
continue the same session; `compact_before: true` calls the compaction API after
the preceding prompt completes, and the runner rejects a no-op compaction.
Verify that the historical value is absent from the follow-up's initial request,
then recovered by a successful `recall` result — not by a fresh file read or an
accidental reload of canonical history. The fixtures read the target file in a
separate turn before the other files, because a parallel batch can otherwise
preserve the target in the most recent protected tool exchange.

## Add a tool

**Envelope-only analysis tools** (`jq`, `grep`, `find`, `list_dir`, `stat`, `wc` class — [Tools § Classification](adding-tools.md#classification-which-tools-may-use-the-envelope)) are Go handlers on the shared safety envelope. Reuse `internal/tools/safecmd`; do not re-implement confinement / caps / altitude / rejects in a parallel helper.

| Path | When | Author writes |
|------|------|---------------|
| **Native Go** | First-party operation | Handler under `internal/tools/native`; schema, catalog, profile/surface membership, transcript presentation, and one pack `policy/<CODE>.yaml` per structured reject |
| **Confined MCP** | External / arbitrary logic | Ordinary MCP server + gate + hints; host supplies confined spawn, `roots`, per-call caps, and bridges declared `code` → hint + `mcp_error_code` |
| **Host-coupled Go** | `read` / `write` / `edit` / `command` (and anything that touches `WorkerCoord` / `Out` / session) | Go handler plus the additional subsystem-owner wiring required by its live host dependencies ([Tools § Classification](adding-tools.md#classification-which-tools-may-use-the-envelope)) |

Authoring SSOT (envelope contract, caps, classification, reject convention, author checklists): [Adding a tool](adding-tools.md); the envelope's place in the capability model is in [`tools.md` § Safe-command envelope](tools.md#safe-command-envelope). Runtime: native Go under `internal/tools/native`, the shared `internal/tools/safecmd` envelope, and confined MCP in `internal/mcp`. Guards: `./task test:contract -- -run 'TestInvariants/forbidden-calls/(envelope-only-tools-use-safecmd|mcp-error-bridge-reads-codes)'`.

## Task reference

`./task --list` is the catalog. This section covers only how the composite gates
are assembled and the targets whose behavior a one-line description cannot carry.
Gate composition lives in `scripts/verification-plan.json`.

### Gates

| Task | Composition |
|------|-------------|
| `check-fast` | Local handoff gate on one stable source snapshot: `build`, `build:cross`, `lint:full`, `budgets`, `coverage:changes`, `arch-lint:changes`, `den:knip:changes`, `den:typecheck`, `den:lint`, `den:coverage:changes` (the complete Den suite), `test:short`, `test:integration:changes`, `test:contract`, `test:fuzz:smoke`, `licenses:notices`, `comments:check`, `test:fail-messages:check`, and `docs:links`, each starting once its declared resources allow. CI's `fast` profile, the ready pull request tier, runs these stages for the paths the change touches |
| `check` | Full local and qualification gate on one stable source snapshot, run exactly by CI's `check` profile: `build`, `build:cross`, `check:drift`, `openapi:lint`, `validate:workflows`, `oar:verify` (`test:oar`, `oar:rejection-walk` and `oar:conformance`), the runtime checks (`test:full` including required bundled scanners, `den:typecheck`, `den:lint`, `den:test:rust`, `decide:test`), with complete script/frontend assertions supplied by coverage stages, `test:fail-messages:check`, `comments:check`, `lint:full`, `budgets`, `coverage:changes`, `scripts:coverage:changes`, `den:coverage:changes`, and `lint:vuln`. Stages start as their declared resources allow, longest expected first, and the first failure ends the gate. Active fuzzing, transcript performance, stress, race, and coverage sweeps run separately in `nightly.yml` and the release workflow; ordinary Go tests still execute saved fuzz cases |
| `check:drift` | Internal to `check`: every `codegen:*:check`, `openapi:bundle:check`, `db:sqlc:check`, `db:sqlc:vet`, the vendored-corpus checks (`oar:vendor:check`, `scan:rules:vendor:check`, `secret-mint:vendor:check`, `lint:vuln:vendor:check`), and `docs:links`. A stale generated surface fails here, not at compile time |
| `check:digest` | Summarized local pass — build, `lint:fast`, unit/component Go tests, `den:test`, and the harness canary. `FULL=1` delegates to `test:full`, including integration tags and required bundled scanners |
| Contention controls | Up to eight batches overlap across checkouts; stages within a request and across requests overlap wherever resource locks and worker slots allow. Shared operations reserve slots within a global budget of three quarters of host CPUs, rounded down, at least one and at most one worker per 2 GiB of memory; `PW_TEST_CAPACITY` set on a host replaces that budget; `PW_TEST_HOST=dedicated` (hosted CI) uses every CPU, still bounded by memory, and lets shared operations reserve all of it. `PW_TEST_WORKERS` caps each invocation; runner-specific settings may reduce it. No wait or deadline scales with host load |

### Targets with behavior the description cannot carry

| Task | What is not obvious |
|------|---------------------|
| `test:confine:linux` | The supervisor leg selects the `nativeprivileges` fixture tag. Ephemeral GitHub CI sets numeric root ownership/SUID, SGID and file-capability metadata on copied synthetic test images, then compares direct native pathname execution with the prepared host-execution door and authoritative effect ownership. It requires actual gains; absent sudo/setcap, restricted mounts or unavailable CI privilege setup are qualification failures, never successful skips. This setup never mutates root state on local hosts. |
| `test:seatbelt` / `test:seatbelt:confine` | Applied Seatbelt on macOS. `test:seatbelt` runs the confine package, the gated confinement consumers and the scanner stress suite; `test:seatbelt:confine` runs the confine package alone and is the merge queue's `confinement-macos` lane |
| `userlands:build` / `userlands:record` / `test:userlands` | Docker images of the [reference userlands](test-strategy.md#reference-userlands). `userlands:build` builds the missing images and verifies every image by the tree digest recorded for this architecture; an image that does not reproduce is never tagged. `userlands:record` is maintenance after a pin change: it rebuilds without cache and rewrites the digests in `userlands.json` (`-- -arch amd64` records one architecture; run it natively on each). `test:userlands` runs `userlands:build`, then the runner contract in all three images. Without a reachable Docker daemon they fail rather than skip |
| `conformance:capture` / `test:conformance:live` | [Command conformance](test-strategy.md#command-conformance) against the reference userlands. `conformance:capture` is maintenance after a corpus or image change: it runs the cases in the verified images and rewrites the stored snapshots (`-- <case>...` for some cases; `-- -git-seed` also records the Git seed). Run `userlands:build` first. `test:conformance:live` runs `userlands:build`, fails when a stored snapshot no longer reproduces, and compares corpus and seeded programs through the `command` entry with the live references. `-- --generated-only --seed 7 --programs 16` selects one generated seed; repeat `--seed` for more. Both need Docker |
| `browser:ensure` | Resolution is hermetic-or-fail — there is no fallback to a browser you installed, so without a provisioned tree the browser tests **skip** rather than reaching for system Chrome. Under the test harness `HOME` is isolated, so a test process finds the staged `engine-root/browser` from `stage-engine.sh` or a bundle build, or else the verified install in the developer's own cache, located through `PW_TEST_HOST_HOME`. Tests gated on `browsertest.SkipIfNoBrowser` then run wherever a verified browser resolves, `test:digest` included; the longer drive and recording tests in `internal/browser` also skip under `-short` and run under `test:integration`. `LYCAON_BROWSER_REQUIRED=1` fails instead of skipping; `LYCAON_BROWSER_INTEGRATION=1` provisions on demand. See [`dependencies.md` § Managed headless browser](dependencies.md#managed-headless-browser) |
| `gocache:trim` | Apply the Go build cache budget, remove compiled and diagnostic cache entries unused for a week, and remove abandoned Go work directories from the host temp directory. Verification also applies the size budget and the temp sweep automatically. Lint diagnostics live outside the tree under the directory `scripts/checkout-cache-dir.sh` prints |
| `test:pause` / `test:resume` / `test:status` / `test:cancel` | Manage the shared verification queue. Status shows active batches/stages, sharing requests, worker slots, resource locks, blocking reasons, rendered ages, advisory process health, and queue advisories. Pause holds new admissions while active work finishes. `./task test:pause -- --reason "Host in use"` records a reason. `./task test:cancel -- <ticket> --reason "<why>"` withdraws one request, including another agent's or human's, [without asking](../AGENTS.md#stuck-verification) if there are signs of a problem |
| `test:fuzz` / `test:fuzz:smoke` | `test:fuzz` explores every Go fuzz target for the seconds the `fuzz` section of `scripts/verification-plan.json` declares, in the nightly `fuzz` lane; `-- ./internal/x` narrows it to packages. `test:fuzz:smoke`, in the ready tier, replays the seeds and committed corpus of every target in a package the change touches and explores each for the declared smoke seconds. Exploration time is what the fuzzer is given, never a limit: a run fails only on a crasher, which `go test` saves under the package's `testdata/fuzz/`, or when the source and the plan name different targets. Targets are listed with the plan's build tags |
| `test:fuzz:findings` | Fetches the `fuzz-findings` branch, records its commit in the receipt, and fails closed if any open finding's input is not committed byte-identically under `<pkg>/testdata/fuzz/<Target>/<id>` in this tree. Required in both the ready (`fast`) and merge-queue (`integration`) profiles |
| `test:stress` | Opt-in correctness checks for 100,000- through ten-million-row source trees and a 50,000-message session tree; included in nightly performance and release gates |
| `test:runner` | Bounded subprocess fixtures for batching, stage overlap, source snapshots, package outcomes and reuse, FIFO order and backfill, early failures, cancellation, crash recovery, nested admission, and worker limits. `-- --every-suite` runs every script suite `scripts:coverage:changes` measures, unmeasured, as the merge queue does |
| `lint:fast` / `lint:full` / `lint:deadcode` | `lint:fast` and `lint:full` run vet and security checks. Whole-program dead-code analysis is `lint:deadcode`, which the nightly runs. Arguments after `--` go to golangci-lint; `./task lint:full -- --timeout=40m` raises that analysis deadline |
| `db:wipe` | Clears the store and every store-keyed host tree; preserves Den app preferences, device configuration, credentials, debug captures, and upgrade recovery archives. Refuses while any process holds the store open — stop the engine first |
| `budgets` / `coverage:changes` / `den:coverage:changes` / `scripts:coverage:changes` | Hold what a change touches to its limits and test the statements it adds; warnings arrive before the limit, and `PW_BUDGETS_INSPECT="<path>"` shows a file or directory's standing before editing it. `scripts:coverage:changes` shares the `runner` resource with `test:runner` and installs the pinned coverage.py once per interpreter under the [bin directory](#build-outputs-caches-and-locks); `./task setup-dev -- --ci-inputs` provisions it before an offline CI lane. See [Size budgets and changed coverage](test-strategy.md#size-budgets-and-changed-coverage) |
| `check:coverage` / `check:coverage:packages` | `check:coverage` produces aggregate and package reports from one test run. Floors come from `scripts/coverage-policy.json`: `COVERAGE_MIN` overrides the aggregate floor; the per-package report is advisory until `COVERAGE_PKG_ENFORCE=1`, with `COVERAGE_PKG_MIN` overriding its floor and exemptions in `lycaon/coverage-exempt.txt`. Floors must be finite percentages from 0 through 100; fractional floors are compared without truncation. Go and Den coverage runs use the digest runners and retain failure diagnostics |
| `decide:prepare` | Fetch Bialy dependencies with the existing lockfile. Pass `-- --refresh-lock` to resolve changed workspace features while retaining pinned dependency versions, then fetch the resulting locked graph. Review and commit the lockfile before building. |
| `build:decide` / `decide:test` | Build and test `bialy` with the host's features (`scripts/decide-features.sh`: `mlx` on Apple silicon, `vulkan` on Linux). On Linux, `decide:test` runs the Vulkan parity tests on the first GPU, or on Mesa's lavapipe (`mesa-vulkan-drivers`) without one. The first MLX build compiles the framework from source: several minutes, a network fetch, and Xcode's Metal toolchain (`xcodebuild -downloadComponent MetalToolchain` when the build cannot execute `metal`). Development builds stage heads installed under `$(python3 scripts/artifact_paths.py bin .)/decide-heads/`; the dev sidecar provisions the checkpoint at its first boot |
| `build:document-core` | Builds `pw-document-core` for this host into the shared, content-addressed cache and prints its path. Go and Vitest digests, fuzz, and benchmark runs call it themselves and export `LYCAON_DOCUMENT_CORE_BINARY`, so editor tests always run the core built from the source they test; `build:lycaon-dev` stages a copy beside `lycaon-dev` |
| `den:stage-engine` | Stages the sidecar and engine-root a desktop Playwright run expects. `e2e:den:desktop` does **not** stage for you — the release workflow runs `den:stage-engine` immediately before it, and a local reproduction without it fails on a missing engine |
| `bundle:verify` | macOS-only structural audit (arch slices, macOS floor, dylib paths, nested signing, hardened runtime, each executable's exact entitlements, staple, Gatekeeper), then runs the packaged engine's scanner, document-core, and credential probes. The release workflow already runs it (with `bundle:smoke`) on every staged macOS artifact, so you run it by hand only on a copy that travelled — see [Clean-Mac validation](#clean-mac-validation) |
| `bundle:smoke` | Launches the app through LaunchServices, then authenticates, resolves catalogs, opens and edits a document, and checks the engine survived. Ad-hoc-signed builds are **rejected**: they cannot exercise the release Keychain path without an authorization dialog, so a pass on one would prove nothing about the shipped app |
| `release:preflight` | Read-only release input checks; each call names one mode. `-- --static` checks version projections, the changelog section, update keys, the platform catalog, product URLs and recovery metadata without a build; the PR `static` job and the release's `classify` job run it. `-- --require-corpus` builds the development engine and verifies the committed upgrade fixture, which is what the tag gate wants. `-- --compatibility-only` checks a candidate checkout against the published stable baseline from the release controller |
| `upgrade:corpus:prepare` / `upgrade:corpus:boot` | `prepare` writes an immutable fixture under `lycaon/testdata/upgrade-corpus/<VERSION>/` that you **review and commit with the candidate**; the release workflow uploads that reviewed tree rather than minting evidence after the tag. `boot` proves the committed fixtures locally |
| `openapi:diff` | Report wire differences against the committed baseline, or `-- --baseline-ref <commit>` for a pinned stable release. Release CI retains the report automatically; permitted bundle differences succeed and tool failures block release |

The `budgets` artifact directory also contains `reports/native-requests/*.json`.
These complete static request fixtures use the existing rendered coordinator
cases, coordinator injection blocks and all tools available on each surface.
They contain no captured conversation history and are not a normal turn's
selected tool set. Use them for explicitly authorized native-runner prompt
measurements; record native token counts separately from budget estimates.

### Protected Linux desktop component

`./task test:confine:linux -- launch` tests the real launcher with its reporting
fixture desktop. The optional `launch-desktop` selection consumes a separately
built **actual Den** and engine payload; it does not build Rust inside the Go
leg or add a required CI gate. Run both selections for the transport and runtime
contracts. Submit through `./task --background` and consume its sole `--wait`
result as described below.

Prepare Den through `./task den:bundle` on the exact committed source, retaining
its background job metadata, completed result and full build output. Record the
Git tree before and after preparation: both must equal the runtime check's source
tree. Extract the resulting package without registering it. Use its owned installation
directory, including desktop, engine helpers, `engine-root` and the complete
native `manifest.json`, as the component directory. This is
component evidence, not a published package or release qualification. Preparation
is passthrough: its source record does not become a captured verification receipt.

Set `PW_LAUNCH_DESKTOP_ARTIFACT` to an absolute JSON evidence file containing:
`version` (1), `root` (the component directory), `source_commit`, `source_tree`,
`before_tree`, `after_tree`, `manifest_sha256`, `preparation_job` and
`preparation_result` (absolute paths to the retained background job files),
`preparation_job_sha256`, `preparation_result_sha256`, and `system_executables`
(the root-controlled system helper paths the fixture policy needs, including its
WebKit helpers), and `library_roots` (the explicit physical system library roots
selected from that package's protected-launch catalog for the native family and
architecture). Missing roots refuse the fixture; no implicit module root is added. Hash the exact bytes of each referenced evidence file. The
manifest must cover the actual desktop, `pw`, `pw-logs`, `pw-vault-identity` and
complete engine resources. The fixture retains those bytes and substitutes only
the entry and bootstrap built from the runtime check's captured source, recording
the resulting generation's own manifest and logical prefix.

The selection refuses missing or inconsistent input rather than skipping. It
needs passwordless `sudo`, Xvfb, the session bus, GTK/WebKit runtime dependencies,
`ip` and `curl` on the native lane. Its root fixture creates private mount and
network namespaces, an empty package database, a private display and session bus,
a private identity service, and a fresh home. It admits only selected payload
bytes, requires actual Den to start the selected engine and serve health, checks
their kernel image/parent/namespace identities, and tears down its owned processes.
No host package registration, desktop session or existing application is changed;
external services cannot be reached from the private network namespace.

### OpenAPI release review

`./task openapi:diff` compares the generated `docs/openapi.yaml` with
`docs/openapi/baseline-bundle.yaml` and leaves both files unchanged. Run it when
reviewing a release candidate. Breaking changes are informational because Den
and the host ship together. The report shows oasdiff's error-level changes;
warning-level advisories such as added response enum values are excluded. Release
CI runs the report against the same published stable commit as its blocking
compatibility gate and retains both input hashes and the report. The report does
not require a human acknowledgement; incorrect versioning is enforced separately
by the release compatibility gate.

After reviewing the differences and updating the co-shipped consumers, advance
the baseline from the repository root and commit it with the reviewed candidate:

```bash
cp docs/openapi.yaml docs/openapi/baseline-bundle.yaml
```

The same copy establishes a first baseline. The bundle must be current: after
editing modular OpenAPI sources, run `./task openapi:bundle` and
`./task codegen:den-types` before review. Git retains the history.

### Digest captures and locking

Digest runners write unique captures inside a per-run isolation directory, then take a **short publish lock** only while publishing canonical evidence and failure pointers. Suite runtime does not hold that lock. Each test tree gets an isolated home, config, and temp directory; normal exit removes it, and the next run reclaims directories whose lease no process holds. Mounts a killed test left inside its directory are detached by exact path from the mount table first, so tests that mount anything do so under their temp directory; when a lease holder is a killed process stuck on its own FUSE server, teardown aborts that connection. A directory that still cannot be removed stays in place with a warning, never crosses into the mount, and does not affect any run's verdict; later runs retry it. Go and Rust toolchain and dependency stores (`GOCACHE`, `GOMODCACHE`, `GOPATH`, `RUSTUP_HOME`, `CARGO_HOME`) stay on the real home. Stale publish locks from killed agents are reclaimed via `${lockdir}/pid`. Commands under a lease run git with `core.fsmonitor`, `gc.autoDetach`, and `maintenance.autoDetach` off: a detached git daemon would inherit the lease and reservation descriptors and keep a finished run admitted.


Decision-engine compiler intermediates use the checkout's `compiler-cache/decide`
directory under its artifact root. `PW_COMPILER_CACHE_DIR` preserves that path
across source snapshots; `PW_BUILD_DIR` still isolates executable outputs. The scheduler's `rust` resource lock prevents
concurrent test runs from replacing shared test executables. Cargo serializes
compilation, and the decision build holds a publication lock until its executable
is staged. The decision cache warmer compiles both test and
release profiles in the verification source slot. Prepared benchmarks set this
cache path inside their run directory, outside the sealed source, so importing
prepared artifacts omits compiler intermediates.

Hosted frontend lanes install Bun, Node, Rust, ripgrep, and the native document
core's pinned Cargo inputs. They skip the multi-gigabyte Go compiler cache,
scanner provisioning, engine downloads, and Go generator tools. The catalog
rejects this setup for targets that need those dependencies.

Ordinary `./task` requests automatically share compatible verification on macOS
and Linux: the oldest request admits up to 32 consecutive requests from the same
checkout with the same declared environment, captures one source snapshot at
admission, shares exact stages, and unions compatible Go package selections.
Later requests and later edits require a new batch, though Go packages whose
build identity and observed inputs are unchanged replay an earlier pass. Windows
uses exclusive FIFO execution. Scheduling, locks, worker budgets, and result
reuse are described in [test strategy](test-strategy.md#concurrency-and-type-floors);
agent rules are in [AGENTS.md](../AGENTS.md#verification-batches).

Ordinary `den:harness:test` requests use the same captured-source scheduler,
including file filters, `--grep`, and retry/timeout flags. They reserve harness
and frontend resources while Go checks may continue; the receipt links retained
browser artifacts. Unknown selection flags are rejected before admission, including
worker overrides, custom Playwright configuration, and snapshot-update flags.
Go and Vitest digest selections also reject unknown flags; explicitly supported
Go profiling and repeat flags run outside a shared batch with the Go resource.
Background submissions validate these flags before creating a job.

The repository Python fixture suite (`test:runner` and `scripts:coverage:changes`)
requires `minisign` for disposable signing and verification through the actual
release owner. Install it locally with `brew install minisign` on macOS or the
distribution's `minisign` package on Linux. Hosted verification provisions it
through the shared `repository-tools` setup for both targets before going offline.

### Selection arguments

`./task den:test:rust -- --compile-only` and
`./task decide:test -- --compile-only` compile all normal test targets without
executing them. They use the same resources and pinned features as the complete
test targets; a compile-only pass does not establish runtime verification.
No other native selection flags are accepted.

`./task test:runner -- -k terminal -k test_cancel_execution` selects unittest
cases by their fully qualified test names. Repeated `-k <nonempty pattern>`
selectors are ORed, using unittest's substring/glob matching. Other discovery,
output, fail-fast, directory, or worker arguments are refused before admission.
Without selectors the existing complete runner suite executes, including in CI.

Arguments after `--` reach a catalog target only when the catalog's `selection`
section declares a grammar for it; anything else is refused before admission,
because Task drops arguments a recipe does not reference and the whole target
would run instead. `--help` and `--version` after `--` are refused for the same
reason: they would run the target rather than describe it.

Every queued request, foreground or `--background`, is also dry-run through Task
before it waits (`task --dry --force`, about 0.1 s). A name Task does not know,
or a target outside the catalog whose commands never receive the arguments after
`--`, is refused there with Task's own reason. Refusals end with `No verification
was queued`.

Declared Go targets take the same package and flag grammar as `test:digest`,
narrowed to packages inside their own declared scope — `./task test:integration
-- ./internal/api/...` keeps the integration recipe's tags and runs
one subtree, sharing package outcomes with any other request for the same
recipe. A selection outside the target's scope names what that target covers;
use `test:digest` for packages no declared target owns. `den:test:digest` takes
spec paths and `-t`, `den:harness:test` takes Playwright filters, and
`lint:fast`, `lint:full`, and `oar:conformance` forward their arguments to the
underlying tool and run outside a shared batch with their declared resources.

A scoped `test:digest` for a change includes the `./test/contract/...` packages
the change can affect, so a composition failure appears with the rest of that
request's failures.

Declared grammars are checked against the tree before admission: Go package
directories and `.go` files must exist under `lycaon/`; `-p`, `-parallel`,
`-count`, `-cpu`, and `-shuffle` must hold values `go test` accepts; `-timeout`
is refused, because every recipe runs with `-timeout 0` and the run's one limit
is its lane's declared minutes. Hosted phases share an absolute watchdog deadline,
including admission and preparation. The outer CI step allows one additional
minute for hang reports, process teardown and digest publication;
each Vitest filter must match a test file under `lycaon-den/src`, and each
Playwright filter a web-project spec under `lycaon-den/e2e`, by the same rules
those tools apply. Arguments that passthrough targets and non-catalog targets
forward are still parsed by their own scripts when the run starts.

Go lint accepts repeatable `--scope <package-pattern>` arguments, for example
`./task lint:full -- --scope ./internal/launchguard`. Golangci-lint, which covers
vet in full mode, and fast mode's Go vet receive that scope. Without `--scope`,
analysis covers `./...`. Other golangci-lint flags remain forwarded. The
whole-program `lint:deadcode` check takes no scope; it runs in its own nightly
lane.

### Health and queue advisories

A live supervisor settles descendants after its normal producer wait completes,
or after explicit subscriber withdrawal stops and reaps that producer. Reaping
solely during exception cleanup does not establish this authority. It uses
that operation's retained reservation, or the capture/final batch lease at those
boundaries, and rechecks process birth and file identity before signalling a
holder. Normal completion probes kernel custody before scanning holders. Queue
and live-owner admission guards cover descriptor retirement and reacquisition;
source-slot descriptors remain held until their owners finish. A crashed
supervisor or executor does not declare surviving work terminal.

Stage completion settles its own reservation before publishing passing results.
The executor seals exact request receipts through a private completion channel
that stage children do not inherit. Subscribers require its exact durable seal
before returning a passing receipt. A live executor can finish and seal its
already settled work if the supervisor dies; abandoned recovery accepts its
final completion fact only after kernel custody becomes empty. These files
never authorize signals or early custody release. A later executor crash preserves those
independently completed receipts; unsealed or changed passing files become
unverified. Final batch settlement additionally requires the executor's actual
completion fact, including a legitimate failing outcome, rather than the outer
snapshot wrapper's exit or a summary file alone.

If terminal cleanup cannot be verified, `cleanup_blocked` reports an unverified
outcome while the original supervisor retains admission and source custody.
A holder's own exit can let cleanup finish, but does not turn that unverified
outcome into a pass. A caller waiting for final batch cleanup receives exit 2
from that private batch outcome; exact earlier request and stage facts remain
unchanged. This diagnostic adds no cancellation permission: unshared
work still requires one of the documented adverse health flags below, or an
explicit `--force` for known unwanted work. No process basename grants an
exception or identifies a safe cleanup target.

A test killed while one of its threads waits on its own FUSE mount cannot finish
exiting: the waiter holds the server's device open, so the connection never ends
and the run's lease stays held. Terminal settlement, `test:cancel` reclamation and
the next run's collection settle this from kernel facts. When every holder of a
run's `.lease` is proven dead, on Linux by a pending SIGKILL on each live thread and
on macOS by a kill this process delivered to that exact process, they end that run's
own connections, through the connection's abort file on Linux and a forced unmount
on macOS. The holder then exits, and the ordinary lease path detaches and removes the
run. A run with any live holder, and any mount outside the run, is untouched.

Health observations appear in `test:status` and existing queue notices. On macOS
and Linux, lost owner identity is `supervision_lost`; an OS-stopped owner is
`supervisor_stopped`. Operations with ten minutes of continuously sampled unchanged
descendant CPU counters, process trees, and captured output are `suspected_stall`;
samples more than 90 seconds apart reset the inactivity window, and Go raw event
files count as output even when the digest's console log is quiet. Targets whose
work runs inside an external daemon (such as `nix-daemon` or container builds)
declare `"progress": "log"` or `"progress": "heartbeat"` in their
`scripts/verification-plan.json` resource recipe; the scheduler exports
`PW_TEST_STAGE_PROGRESS` and samples that file's inode, size, and modification
time alongside descendant processes and stage logs, without parsing output prose.
Queued reservations are not stalled operations. A healthy long-running command can
remain active indefinitely, and a quiet external wait may still trigger an
advisory. These signals never kill processes, release leases, or change test
results. Missing process identity or unsupported telemetry reports `unknown`;
CPU activity cannot rule out a busy loop. Use these observations and the run's
logs to judge whether it is stuck or orphaned.

Queue advisories describe the queue rather than a process. Every running entry
carries `elapsed_seconds` and every waiting request `waited_seconds`, and
`summary` states capacity, running work, and the oldest wait in one line. An
exclusive run that has held admission for fifteen minutes while a request has
waited as long carries `holding_queue` with the number of requests behind it;
the queue itself carries `queue_backlog`, or `paused_backlog` with the recorded
pause reason. A run past three times the median of the last completed runs of
the same target, and five minutes absolute, carries `runtime_exceeds_history`;
medians come from up to 32 retained durations per target name, so a target with
fewer than three such runs has no baseline. Only a run that passed and selected its
whole target is retained, and a package's duration only when the package passed, so
a failure, a selection or a package stopped by the backstop never shortens or
lengthens a baseline. Both histories live once per host in the user cache's
`verification/` directory, beside the per-checkout receipts under `artifacts/`. A running batch whose checkout
has changed since it captured its source carries `source_superseded`, sampled at
most once every thirty seconds for the whole host. Advisories reach a waiting
command's notices as well as `test:status`; each condition is stated once and
then at most every ten minutes. A shared checkout supersedes every capture
within seconds, so `source_superseded` reaches only the notices of a request
that batch is verifying; `test:status` still shows it for every batch.
Advisories never kill processes, release leases, or change results.

`test:cancel` resolves a ticket prefix, records the reason in the queue's
cancellation log and beside the batch receipt, then signals that request's owner
so the ordinary lease path writes a `cancelled` receipt. If the lease is still
held after that, or the owner had already exited, it stops every process that
still has the lease file open: SIGTERM, then SIGKILL after five seconds. Only
the run's own descendants inherit that descriptor, including processes that
left its process group, such as a login-shell probe orphaned by a killed engine.
The result lists them under `reclaimed`. It refuses the batch supervisor while
a member request is still live, naming those requests instead. A batch that no
request still wants can be withdrawn directly.

### Receipts, retention, and background jobs

Each shared-batch request prints its own receipt path under `verification/<batch-id>/` in the artifact root
and returns its own result: passed, failed, unverified, or cancelled. Receipts
include source identity, stage evidence, and stages left unverified. A request whose Go package failed while its stage was
still running returns at once; its evidence names the failed tests and links the
package's output under `<stage-id>-failures/`. A `test:digest`, `test:short` or `test:contract`
request instead waits for its whole package selection, because its recipe declares
`report_all_failures`, so one receipt names every failed package with its tests and
output. Shared logs can contain unrelated
failures; use the request receipt for its outcome. The retention budget is 20
completed batches and 512 MiB, with artifacts and source refs pruned together;
the newest batch and active readers remain protected. Canceling one request
leaves shared work running for other subscribers; canceling the last interested
request stops that operation. `PW_TEST_WORKERS=2 ./task test:digest --
./internal/foo/...` requests a smaller CPU budget without bypassing admission.

A request that does not pass ends its stdout with a `=== Failure digest ===` block,
built from its receipt: request status and exit code, the failed or unverified
targets with representative diagnostics, stages left unverified, how many targets
did not fit, and the receipt and full-log paths. The block holds at most 40 lines
and whichever is smallest of 4096 bytes, the 3072-byte stream tail of the smallest
command output budget, and the space the process-finished kick leaves after the
status line that may land after it. A passing request prints none. `./task --wait`
keeps its JSON on stdout and repeats the job's block on stderr. Invocations outside
a shared batch have no receipt, so their block carries status and exit code only.
Patterns only choose which log lines to show; status comes from runner results.
Stage logs and `batch.log` stay exact; the command's own output drops exact
standalone `ld: warning: ignoring duplicate libraries: '-lobjc'` lines.

For agents that need to release their initial command call, the wrapper accepts
`./task --background <target> ...`. It returns JSON containing a job ID and the
corresponding `./task --wait <job-id>` command. The detached job enters normal
queue admission, captures source at admission, and retains output in
`jobs/<job-id>/output.log` in the artifact root.

Call `./task --wait <job-id>` once when the result is needed. It blocks on the
job's completion lock, with no task deadline or periodic status output, then
returns JSON containing the result and log path. Its exit status is the runner's
own verdict — `0` passed, `1` a check failed, `2` the runner could not verify,
which covers a canceled, interrupted, or supervisor-less run. The underlying
tool's exit code stays in the JSON as `task_exit_code`; go-task uses the 200s,
so reading that number as the runner's answer turns a failing check into an
apparent queue fault. Ordinary `./task` returns the same three codes. Repeated
waits return the same result immediately, multiple waiters may share a handle,
and interrupting a waiter does not cancel the job. A lost supervisor without a
recorded result reports `unverified`, never success. The log contains the
verification receipt path; inspect that receipt for check coverage.

For runtimes that can accept a completion message, submit with
`./task --background --on-complete '["/path/to/notifier", "argument"]' <target>`.
After writing the result and releasing the completion lock, the supervisor runs
that argument array once, appending the result JSON as one final argument,
without a shell. The callback runs outside verification admission in the
submitting environment and must only deliver the notification. Its result is
recorded separately in `notification.json` and `notification.log`; failure does
not change the test outcome or rerun the check. The callback has a 30-second
delivery deadline; the verification job has no deadline imposed by this
interface. Forced supervisor termination can prevent delivery, so a callback is
not an exactly-once durable messaging service. Queue notices print on wait-state
changes; health sampling and advisories continue every 30 seconds.

Explicit Go repeat counts (`-count`) and profiling or fuzzing flags run outside a
shared batch, holding the Go resource for their whole run. They never replay a
recorded result and do not emit a shared batch snapshot receipt; retain their
digest and raw results separately when recording verification evidence.

Go failures retain a directory under the artifact root's `last-run/failures/` containing the raw report, failed package list, and a JSON replay manifest. The manifest records the exact digest arguments, effective `go test` arguments, contention settings, and source commit. Replay (`./task test:failed`) preserves the selection and the run limit while clamping workers to the current admission budget. `last-run/latest-go-failure` changes only on failure, so later passing or scoped runs cannot erase the replay target. The newest ten failures and their source refs are retained.

Vitest failures retain the JSON, console, and runner-outcome reports. The outcome report includes runner errors and complete assertion values, so collection audits show their paths and entries instead of collapsed array placeholders.

Go and Vitest digests, `check-fast`, `check:digest`, and `check` capture the complete tracked and untracked source state twice. Matching tree ids become an immutable synthetic commit in a detached scratch worktree, so every leg sees one coherent source tree while editors and generators continue in the shared checkout. Failed Go manifests retain the synthetic commit through a namespaced Git ref for exact replay. Managed frontend packages, staged sidecars, bundled notices, and the pinned Git engine are mounted into the scratch worktree as runtime dependencies. Source captures serialize through the snapshot reservation; independent execution overlaps within the shared resource and worker budget.

Anything a run writes into the scratch worktree is discarded with it, which matters for the tests that rewrite their own fixtures on request. Their refresh variables — `UPDATE_REPORT_GOLDEN`, `UPDATE_ANCHOR_KICK_GOLDEN`, `UPDATE_CITATION_GROUNDING_PARITY_GOLDENS`, `UPDATE_CORPUS_BASELINE`, and `UPDATE_RUST_HOST_WIRE_FIXTURES` — are listed with their paths in `FIXTURE_REFRESHES` in `scripts/test-source-snapshot.sh`, and on exit the files the run changed under a set variable's path are copied back to the checkout. A refresh variable missing from that list is a false green: the test writes into the discarded tree, then compares against what it just wrote. A file changed in the checkout during the run is not overwritten; the run says so, and the refresh is rerun. For example, after a deliberate change to report copy:

```bash
UPDATE_REPORT_GOLDEN=1 ./task test:digest -- ./internal/report/...
./task test:digest -- ./internal/report/...
```

The second run, without the variable, is the one that proves the goldens match. Set a refresh variable only when the fixture change is deliberate — it is the review boundary, and the resulting diff is reviewed with the change that caused it.

Go compilation artifacts retain the normal persistent `GOCACHE`, selected before home isolation. Source snapshots reuse leased directory slots keyed by the Git repository, so unchanged packages retain their absolute compilation paths. Concurrent snapshots use separate slots; live descendants retain their source slot until they exit. Lint diagnostics record absolute positions, so each slot keeps its own diagnostic cache in the OS cache directory, keyed by the slot's path and selected through `PW_TEST_CHECKOUT_CACHE`; the slot's lease covers it, and it persists across runs, so a later lint reanalyzes only changed packages and their dependents. golangci-lint removes entries unused for five days. Persistent checkouts keep their own directories the same way. The cache is resolved before the digest isolates its home, so changing `HOME` does not create another snapshot cache. `test-source-snapshot.sh diagnostics-cache` prints the first slot's cache, which hosted runners restore and main's cache warmer publishes.

Go's built-in eviction is age-based, so verification also checks the active
`GOCACHE` before a batch and after completed stages, or before an exclusive run.
Above 20 GiB it removes the least recently used entries toward 16 GiB;
`GOCACHE_MAX_GIB` and `GOCACHE_TARGET_GIB` change those positive integer budgets.
A one-minute cooldown limits repeat scans per cache and budget. Measurement
never blocks builds. Eviction takes exclusive admission: it runs only when no
other operation holds a worker, and otherwise skips and retries a minute later,
because Go refreshes an entry's modification time only when it uses one last
touched over an hour ago, so a running build or lint can depend on entries the
age cutoff would remove. Each candidate is checked again immediately before
removal. This is a retention
budget, not a filesystem quota: a running stage or a recent burst can exceed it,
and an over-budget result reports that protection and retries at a subsequent
verification boundary. Logs report before/after sizes and reclaimed bytes; the
queue retains the latest result in `go-cache-*.json`. Module downloads, fuzz
inputs, and unrelated files are untouched. `./task gocache:trim` also holds
`lint` while it clears week-old lint diagnostics, covers the default cache when
an override is active, and takes `GOCACHE_TRIM_UNUSED_HOURS` for age-based
maintenance.

Every scheduled operation, whether a batch stage or a single run, gets its own
leased directory under the run root and runs with `TMPDIR` and `GOTMPDIR`
pointing into it. Go work directories, linker scratch, and test temp files
therefore follow the run lease: normal exit removes the directory, and a killed
or cancelled run's directory is reclaimed once no descendant holds its lease.
`PW_HOST_TMPDIR` names the host temp directory for state meant to outlive the
operation, such as `HARNESS_KEEP_STATE=1` harness state. Go commands run outside
verification still use the host temp directory, so verification also removes
`go-build*` and `go-link-*` directories there that have not changed for a day,
at most once an hour; `./task gocache:trim` sweeps them immediately.

Repository generators take an exclusive writer slot (`repo-snapshot.lockdir` in the lock root) and publish through `scripts/snapshot-publish.sh`, which stages, installs each file by rename **only when its bytes changed**, and brackets real changes in a seqlock **epoch** (odd = publish window open, even = settled). Compile, lint, and test hold nothing: `repo-snapshot-lock.sh read` records the settled epoch before and after the command and reruns it when a real publish landed mid-run (`PW_SNAPSHOT_READ_ATTEMPTS`, default 3) — so a long or hung suite can never starve codegen, and a no-op regen invalidates nobody. Read commands must be safe to rerun. A writer that exceeds `PW_SNAPSHOT_WRITER_TIMEOUT` (default 900s) is killed and reported (exit 124); dead holders are collected by PID, and an abandoned publish window is forced closed by the next reader with a warning. `bash scripts/repo-snapshot-lock.sh status` prints the epoch, the current writer, and the queue with ages — start there when codegen seems stuck. Multi-file generators (Den wire, wire-enums, sqlc, OpenAPI bundle) still stage and validate the complete output set against an input digest before publishing. Nested `./task` work inherits the hold token.

### Generated-surface write paths

**Browser page driver:** edit `lycaon-den/src/platform/semantic-driver/` → `./task codegen:browser-driver`. Commit the generated `lycaon/internal/browser/embed/semantic_driver.js` with the source changes; the Go host injects that bundle into browser pages.

**Wire types and operations (same change):** edit `docs/openapi/**` → `./task openapi:bundle` → `./task codegen:den-types`. This generates Den and Go wire types plus operation bindings for both clients and handlers. Register each `/v1` handler through the generated operation in `Server.registerV1Operation`, so authorization, rate limits, and person-action recording share the declared route. Never edit generated files. Handwritten `pkg/api` files retain custom union decoding, validation, and support types. [API conventions](host-contract.md#11-api-conventions) define the route shapes.

The operation catalog carries declared query types, required keys, bounds, enums, and exploded form arrays. Den checks this contract in development, including when a test supplies a stub client. Declare query parameters in OpenAPI and regenerate the catalog when they change. The host validates requests from shipped clients.

Mark an ordinary object schema `x-go-generate: true`. Required properties retain their JSON tags; optional properties use `omitempty`. Add `x-go-pointer: true` when an optional scalar must distinguish absence from an explicit zero or false. Nullable scalars also become pointers. `x-go-name` specifies a field's Go spelling, or on a schema its Go type name (references follow it); `x-go-type` supplies an explicit representation for raw JSON, custom unions, or numeric widths. `x-go-field-order` is needed only when the Go layout differs from schema property order. These annotations live on the modular schema, alongside its wire contract. Unsupported or ambiguous shapes fail generation rather than inventing a representation. Contract discovery checks generated and handwritten objects against the schema without a second DTO registry.

**Person actions:** every operation other than a read declares `x-person-action: record` or `none` beside its `operationId`; reads declare nothing. Generation fails otherwise, and the catalog carries the declaration into `operations.generated.go`, where the operation seam records each completed `record` call. The classification rule is in [`authorization.md` § Who acted](authorization.md#who-acted).

**Closed wire enums:** edit `docs/openapi/vocab/<Enum>.yaml` → `./task codegen:wire-enums` → `./task openapi:bundle` → `./task codegen:den-types`. Do not dual-write hand `enum:` lists or hand `pkg/api` const blocks for generated enums.

**Closed-set authoring:** one write path per closed identifier set — mechanism switch in [`architecture.md` § Machine SSOT](architecture.md#machine-ssot).

**Where a generator reads and writes** is declared by its own Taskfile target: each `codegen:*` entry lists its `sources:` and `generates:` explicitly, and that is the inventory. One generator often writes more than the surface its name suggests; `codegen:client-notices`, for example, produces the Den catalog, `pkg/api` notice-code constants, and an OpenAPI schema fragment from one run. Docs across this repository abbreviate the bundled pack's platform host tree as `host/…`; it is `lycaon/config/packs/painted-wolf/platform/host/` on disk.

## Release & versioning

Release automation lives in the [release workflow](../.github/workflows/release.yml);
platform selection and update keys live in [`packaging/`](../packaging/).

Product SemVer lives in repo-root [`VERSION`](../VERSION) (**no** `v` prefix)
and may include a prerelease (`1.0.0-rc.1`). Git tags are `v` plus that exact
value. [`RELEASE_BUILD`](../RELEASE_BUILD) is a positive, monotonically
increasing platform build number and increments for every distributed build.
`scripts/release-metadata.py` is the sole projection into native numeric
versions, channel, package token, and the numeric Windows package version.
For example, product `1.0.0-rc.1` with `RELEASE_BUILD=42` remains
`1.0.0-rc.1` to the app, its update service, the updater feed, and every
updater signature, while the macOS bundle carries native `1.0.0` build `42` and
the Windows installer uses `1.0.42`; artifact verification reads each version
back from the signed file.

| Stream | Example | Bumps when |
|--------|---------|------------|
| **Host / desktop** | `VERSION` · tag `v1.0.1` · `GET /health` `version` | Sidecar, Den, bundled config, release artifacts |
| **HTTP API** | `/v1/` | Breaking wire only → `/v2/` (rare) |
| **Workflow catalog** | `plan@1.0.0` | Manifest YAML; independent of host patch |

**Primary distribution:** [`.github/workflows/release.yml`](../.github/workflows/release.yml) builds the platforms marked `publication: public` in [`packaging/release-platforms.json`](../packaging/release-platforms.json). The public set is the Apple Silicon macOS DMG and updater archive, plus Linux amd64 and arm64 DEB, RPM and pacman packages. They publish at `downloads.paintedwolf.dev`, Homebrew receives the matching cask, and the GitHub Release is a trailing mirror. Windows x86_64 remains a `candidate` outside the release matrix. Each catalog row lists its `package_extensions` (one build emits every family: `["deb", "rpm", "pkg.tar.zst"]` on Linux) and its `updater_extension`, which is `null` where the package manager owns updates. A public Linux platform uses the same lane and admission as macOS: `classify` requires the exact-source Qualification record, which carries the source verification, upgrade corpus and prior-release upgrade rehearsal, `prepare` reuses exactly the preparation run Qualification checked (unsigned packages, Nix closures and the compiled macOS app), `build-release` refuses any artifact whose source or digest differs from that receipt and signs it, `aggregate-release` collects them, and publication follows `ship-gates`, `publish-artifacts` and the completed `publish-immutable` metadata gate; see [Linux in the next regular release](#linux-in-the-next-regular-release). The independent nonpublishing `linux-candidates` workflow retains development packages without release authority; regular releases use the public matrix once. The minimum supported macOS version is 14.0 (Sonoma), which clears the UI's WebKit requirement; the floor lives in [`lycaon/internal/platformfloor/macos_floor.txt`](../lycaon/internal/platformfloor/macos_floor.txt), and contract tests keep the catalog, Tauri, Homebrew, and compiled binary aligned.

```mermaid
flowchart TD
    tag["Push tag v*<br/>(must equal v + VERSION)"] --> classify["Classify qualified source<br/>and check static release metadata"]
    classify --> probe["Prove every credential and both protected environments"]
    probe --> compat["Published stable compatibility"]
    probe --> prepare["prepare: reuse the source's unsigned artifacts<br/>or build them without secrets"]
    compat --> gates["ship-gates: require every result"]
    prepare --> sign["build-release, in parallel<br/>macOS: sign, notarize, staple, dmg, verify<br/>Linux x86_64 and aarch64: verify source, sign"]
    compat --> sign
    prepare --> nix["verify-nix-closures<br/>Verify both closures against the receipt"]
    sign --> aggregate["aggregate-release<br/>Collect every public platform build"]
    aggregate --> plan["Select one retained monotonic channel plan"]
    gates --> plan
    plan --> repos["Signed apt, dnf and pacman generations<br/>and repository setup packages"]
    plan --> cases["Prepare signed installed upgrade cases"]
    cases --> upgrade["bundle-upgrade<br/>Cases two at a time"]
    repos --> deposit["publish-artifacts<br/>Deposit and verify immutable package bytes"]
    upgrade --> deposit
    nix --> deposit
    deposit --> native["Activate apt, dnf and pacman repositories"]
    native --> cache["Publish and observe both Nix cache closures"]
    cache --> document["publish-immutable<br/>Sign and verify completed distribution document"]
    document --> cask["update-cask<br/>Homebrew tap"]
    document --> website["notify-website<br/>Exact selected channel plan and digest"]
    cask --> updater["activate-updater<br/>Publish selected signed feed pointers"]
    website --> updater
    updater --> mirror["publish-github-release<br/>Trailing mirror"]
    updater --> clients["macOS updater verifies signatures<br/>Linux discovers versions through its package owner"]
```


The Nix cache adapter is `python3 -m scripts.nix_cache.adapter`. It consumes explicit already-built application outputs and a release request with `schema_version: 1`, `mode: production`, the product `version`, full `application_commit`, `flake_lock_sha256`, native Linux `system`, `outputs`, and `cache_prefix: nix-cache`. Supply those using `--request`, a separately reviewed `--trust-policy` containing `schema_version: 1`, `mode: production`, and dedicated Nix `public_keys`, an owner-only `--signing-key-file` outside the store/cache, a new absolute `--cache` destination, and an external `--report` path. No production key is generated or trusted automatically. The release controller calls `scripts.nix_cache.release_authority.authorize` with the selected source and version; it binds the verified report, request and trust policy to that release and reads the exact-source Qualification record before transport credentials load. A saved accepted JSON receipt grants no publication authority.

Nix constructs and verifies the standard signed file cache. Admission requires the entire runtime closure here, including dependencies available upstream. `scripts.nix_cache.publication.publish` rechecks signatures, actual NAR identities and local inventory, then uses the dedicated R2 transport to upload immutable NARs before metadata. It verifies each ordinary custom-domain URL before writing an immutable availability record. Public metadata must carry `no-store`, have no cache age or stale-hit status, and match exact admitted bytes. Configure the delivery domain to bypass caching, including negative caching, for `nix-cache-info` and `.narinfo`; a cached 404 or stale response refuses completion. No cache-busting URL can substitute for this check. NARs use immutable caching. Signature rotation can add signatures without changing their store identity or removing retained signatures, and appends a separate record while preserving the original release record.

`scripts.nix_cache.observation.observe` performs read-only availability observation after fresh release admission. Supply the local verified cache/report, the protected selection and trust policy, and a read-only view of the existing R2 transport (`public`, `read(name)`, `verify_public(name, record)`). It checks authenticated withdrawal controls before and after ordinary HTTPS reads of every admitted object and the exact retained availability record, then rechecks release admission. Both native architectures share the `nix-cache` object root; release records are separated by version and system. The returned canonical facts and admission digest describe that observation only. Local construction, an old publication receipt, or a public 404 alone never establishes current availability; the observer neither writes objects nor activates a cache.

Publication, withdrawal and collection share a conditional R2 write lock. The lock never expires automatically: after a crashed publisher, the protected controller must explicitly authorize recovery of the exact recorded operation. A retry reuses identical objects and completes the availability record last. All writers for this prefix must use this owner. An immutable publication plan roots its objects before uploading begins; interrupted plans retain those bytes because a lost request may still commit. Withdrawal preserves every published `.narinfo`, release record and referenced NAR, including old pins. The retention operation only collects unreferenced upload debris older than an explicitly selected cutoff of at least one day; a missing retained object refuses collection. It never removes a published store path because an offer was withdrawn.

Cache use remains an explicit choice. After a release publishes its dedicated Nix public key, an administrator can add `https://downloads.paintedwolf.dev/nix-cache` to `extra-substituters` and that exact key to `extra-trusted-public-keys`; do not add broad `trusted-users` permissions. Keep old and new keys during an announced overlap. Remove the optional cache and its key to opt out; source builds and other explicitly trusted caches remain available. During an outage, already installed paths remain usable, and a source build can proceed with this substituter omitted. Signature or object mismatch requires refusal, never disabling signature checks. This cache trust does not authorize unattended vault custody.

`./task release:live-test -- --local-nix-cache` uses disposable keys, private stores and owned loopback HTTP to rehearse complete closure copying, cold import, wrong trust, altered NARs/metadata, missing dependencies, key overlap, interrupted upload retry, ordinary-URL cached misses, withdrawal and debris collection. It makes no R2 calls and changes no daemon trust. Cache layout/signing follow [Nix](https://nix.dev/manual/nix/2.35/protocols/binary-cache/index.html); conditional writes and custom-domain caching follow [R2](https://developers.cloudflare.com/r2/reference/consistency/). Actual production delivery and both architecture installed application substitution remain unperformed until the qualified release is selected.

`./task release:live-test -- --r2-nix-cache` runs the signed two-path closure through an isolated real R2 prefix and the ordinary HTTPS download domain. It reads the private bucket-scoped configuration documented under [Release dry run](#release-dry-run), using the shared S3 rehearsal prerequisite. It exercises an interrupted metadata upload, retry, conditional publication lock and exact-operation recovery, cold substitution with explicit trust, wrong-key refusal, overlapping key rotation and withdrawal retention. Disposable signing keys remain outside the store and are removed with the private fixture. Cleanup deletes only the keys recorded by this run and verifies the isolated prefix is empty. This test needs native Linux, Nix and AWS CLI v2; it never activates the production cache or changes daemon trust. Production delivery belongs to the release lane's `publish-nix-cache` job.
The public artifact collector requires every catalog-public package, its checksum, and its scanner audit. Only platforms with a non-null `updater_extension` contribute signed updater archives and feed entries; package-managed platforms require no synthetic updater. Website confirmation compares the complete package link set for the selected catalog, including architecture and version, while preserving the signed receipt and uncached page checks. `release_distribution.py website --catalog PATH` and `release-validate-updater-manifest.sh --catalog PATH` allow verification against the release source's catalog. Candidate packages remain excluded. A recovery operation must select the catalog belonging to the restored release; current-source catalog changes do not establish historical distribution contents.

### Bump and tag (example `1.0.0-rc.1` → `1.0.0-rc.2`)

1. Set `VERSION` to `1.0.0-rc.2` and increment `RELEASE_BUILD`.
2. Run `bash scripts/sync-den-versions.sh`.
3. Move notes under `## [1.0.0-rc.2]` in [`CHANGELOG.md`](../CHANGELOG.md).
4. Commit.
5. `git tag v1.0.0-rc.2 && git push origin v1.0.0-rc.2`
6. Confirm the `release` Action: tag must equal `v$(cat VERSION)` or the job fails; R2 keys under `releases/v1.0.0-rc.2/…`.

**Release notes — one source, three consumers.** Root [`CHANGELOG.md`](../CHANGELOG.md) is the only release-notes artifact. It feeds (1) the updater-manifest `notes` render in `release.yml` (publish fails when the tagged version has no non-empty `## [<version>]` section), (2) the Den build-time `?raw` import for the in-app What's New card, and (3) the website `/changelog/` mirror. Do not commit a second copy into Den, Go, or codegen.

**Third-party notices.** `./task licenses:notices` generates `THIRD-PARTY-NOTICES.md` at the repo root from Go, Den npm, and Tauri crate dependency manifests plus a bundled-binaries catalog. Opengrep's catalog entry refers to the selected verified release artifact, so its version, license, notices, and corresponding-source path follow that pin. The file is gitignored and never hand-maintained. The release workflow runs generation before bundling; the fast and full verification gates run it explicitly (fail-closed on unknown licenses); the artifact audit asserts presence. About → **Third-party software** opens the shipped file.

Local release packaging uses `./task den:bundle`, which injects `VERSION` into the sidecar and syncs Den package/Tauri/Cargo versions. On macOS a signed bundle requires the Developer ID identity and engine provisioning profile, and stops before building anything when either is missing ([bundle build](../scripts/den-build-bundle.sh)). `--phase compile` signs nothing, and `--unsigned` builds the bundle signed ad hoc for the nightly release rehearsal. Use `./task den:app -- --debug` for local development without provisioning.

### Nix development and package builds

The pinned [flake](../flake.nix) defines Linux amd64 and arm64 development
shells from the repository's Rust toolchain, Go module and Bun version. Enter
with `nix develop`, then use the existing root `./task` commands. The shell
supplies GTK3/WebKitGTK4.1 development libraries and pkg-config inputs; ordinary
application feature code still uses native capability facts.

Hosts that restrict unprivileged user namespaces to profiled programs (Ubuntu
24.04 and later) need an administrator to load the generation's engine grant
before confinement is available. Each generation ships
`share/painted-wolf-code/apparmor/paintedwolf-engine-<hash>`, which grants user
namespaces to that generation's exact `pw` executable only: install it under
`/etc/apparmor.d/` and load it with `apparmor_parser -r`. A new generation has
a new path and needs its own grant; remove the previous one once nothing runs it.
A source build on such a host also needs the scanner builder's grant: build the
scanner tools first (`./task nix:build -- --component scanner-host-tools`), load
the `paintedwolf-scanner-builder-<hash>` profile its output ships the same way,
then build the application. Substituting the qualified closure needs neither.

Outside NixOS the launchers select the closure's Mesa as the EGL, GBM and
Vulkan driver unless those variables are already set: host-installed drivers
are not part of the generation, so they would be foreign modules. NixOS uses
the system's configured driver environment.

Consumers without flakes use [default.nix](../default.nix): `nix-build` or
`pkgs.callPackage <checkout> { }` evaluates the same flake graph with the
inputs pinned in `flake.lock`; the caller's package set selects only the
platform.

`./task nix:check` evaluates all declared systems without building or updating
the lock file, and requires `default.nix` to instantiate the flake's exact
application derivation for each system. `./task nix:build` builds the host's native Linux package under
normal exclusive admission with one Nix job/core and sandboxing enabled. Its
report binds the source tree, flake lock, derivations, outputs and recursive
closure. Missing Nix, missing outputs and incompatible inputs fail the target.
Nix receives only the environment variables named in
[`scripts/linux_release/build_environment.py`](../scripts/linux_release/build_environment.py); any other
variable, including any credential, is dropped.
For a focused package input build, use `./task nix:build -- --component bun-lock`;
the declared component list is checked by the build driver. The generated Bun
dependency expression is a build output to review and commit, never an
evaluation-time download or an automatic lock-file mutation.
These tasks do not publish a cache or authorize daemon access from an agent
command. Nix build sandboxing and application command confinement are separate.
The package closure and installed system integration remain under implementation
in #927/#928/#929; evaluation does not establish installed support.

### Linux packages

The native pacman adapter is available with `./task den:bundle -- --pacman` on
an unprivileged Linux builder with `makepkg` and its packaging prerequisites.
`./task den:bundle -- --pacman-container` instead prepares the pinned official Arch
or Arch Linux ARM substrate on the matching native CPU, then runs makepkg offline
as the invoking user. Docker is required; no QEMU or cross-CPU packaging is admitted.
It consumes the same sealed application tree as deb/rpm, removes Debian-only
policy fragments, validates required resources and the final executable manifest,
and emits a `.pkg.tar.zst`, its payload archive, generated `PKGBUILD` and `.SRCINFO`
under `bundle/pacman`. Package-time stripping/debug extraction is disabled so the
launcher manifest continues to describe the final bytes. Checksums bind the
recipe to its payload. This build path does not install packages or configure
repositories; the native Arch/Artix owner/service and delivery work is #941/#942.
`pacman-candidate.json` records the selected source, final package SHA-256/size,
sealed payload hash, native CPU, official substrate identity and installed packaging
toolchain. Staging checks native package identity, exact dependency declarations,
safe archive contents and the same complete payload/ELF audits as deb/rpm. Retained
`candidate-packages.json` binds all three families to exact source, architecture and
final hashes. Native amd64 and Arch Linux ARM aarch64 installed qualification remains #943.

Pacman uses the shared product version, mapping supported preview labels to
`<core>pre.<label>` (for example `1.2.3-rc6` becomes `1.2.3pre.rc6`) and the shared
`RELEASE_BUILD` as `pkgrel`. The full product version stays in the installed
`release-version` and executable manifest. Unsupported prerelease labels fail
construction rather than risk an incorrect package upgrade order.

Linux ships native `.deb` packages for Debian/Ubuntu, `.rpm` packages for Fedora/RHEL-compatible families, and `.pkg.tar.zst` packages for Arch and Arch Linux ARM, for x86_64 and aarch64. `./task den:bundle` on Linux compiles the shell with `tauri build --no-bundle`, writes the package manifest, and stages the install tree with `tauri bundle --bundles deb`. `scripts/linux-package-assemble.py` then builds both families from that one tree with the distributions' tools: it seals the package manifest against the staged bytes (bundling patches the shell executable after the manifest is first written), builds the `.deb` with `dpkg-deb` (xz level 6 on every core; Tauri's control file with the release's Debian version, since Tauri writes the native app version and drops the prerelease), and builds the `.rpm` with `rpmbuild` (from the `rpm` package on Debian and Ubuntu) and a spec generated from the same dependency catalog, the `packaging/linux/rpm` scriptlets and the Tauri metadata. Tauri's own rpm target is not used: it holds the 1.7 GB payload in memory and compresses it on one thread, which did not finish within 30 minutes at zstd level 3; `rpmbuild` streams the payload through zstd level 19 on every core (`w19T0.zstdio`). Staging compares the two extracted trees file by file (type, mode, link target), apart from fragments only one family ships. The package is the installation identity: the installed layout is

| Path | Contents |
|------|----------|
| `/usr/bin/pw`, `/usr/bin/pw-logs` | package-owned entry points that `exec` the binaries under the install root |
| `/opt/painted-wolf-code/bin/` | the desktop shell `painted-wolf-code`, `pw`, `pw-logs`, `pw-document-core`, `pw-desktop-settings`, `bialy`, `pw-vault-identity`, the protected launch entry `pw-launch-entry`, and `pw-generations`, the maintainer scripts' generation owner; the shell's location under this root is what the app reads as a package installation |
| `/usr/libexec/painted-wolf-code/pw-launch` | the protected launch bootstrap, root `4755` and the desktop entry's `Exec`; it is outside the payload, whose modes never carry setuid ([Protected Linux launch](security.md#protected-linux-launch)) |
| `/opt/painted-wolf-code/protected-launch.json` | sealed copy of [`packaging/linux/protected-launch.json`](../packaging/linux/protected-launch.json): per family and CPU, the WebKitGTK helper programs the protected namespace may execute and the library roots whose native code it may map |
| `/opt/painted-wolf-code/generations/<manifest sha256>/`, `/etc/paintedwolf/launch.json` | immutable copies of installed payloads and the root policy selecting one for new launches; written by `pw-generations`, never part of the package's file list |
| `/opt/painted-wolf-code/engine-root/` | schemas, scanner, Git toolchain, browser, decision heads |
| `/opt/painted-wolf-code/manifest.json` | SHA-256 and size of every executable the package installs ([schema](../packaging/linux/manifest/manifest.schema.json), reader `lycaon/internal/pkgmanifest`) |
| `/opt/painted-wolf-code/release-version`, `THIRD-PARTY-NOTICES.md` | release resources |
| `/usr/share/applications/dev.paintedwolf.code.desktop`, `/usr/share/icons/hicolor/` | the desktop entry named by the bundle identifier and icons. The shell sets its GTK program name to that identifier, which GTK 3 uses as the Wayland app id and the X11 window class (`StartupWMClass=dev.paintedwolf.code`), and `enableGTKAppId` registers it as the GTK application id, so a second launch activates the running instance and exits. It is the only desktop entry; the assembler drops the product-named one Tauri always writes |

Package transactions own the protected launch's generations. `postinst configure` and rpm `%post` run `pw-generations install --family deb|rpm`: it verifies the staged payload against its manifest, copies it to a new generation, resolves the catalog's WebKitGTK helper programs and library roots for the installing family and CPU (keeping the ones the system ships, each root-owned and not writable by others), atomically writes the policy selecting the generation, and reclaims every other generation no running launch holds. A failure fails the configure step (rpm reports the failed scriptlet) and writes no policy, so nothing launches unprotected. Removal (`prerm remove`, rpm `%preun` with `0`) withdraws the policy and reclaims unheld generations; purge (and rpm erase in `%postun`) removes the policy directory and reclaims what a launch still held at removal once its lifetime lock is free. A reinstall accepts an install root that holds only such generations. Upgrades keep a running app on its own generation until it exits.

`lycaon-den/src-tauri/tauri.linux.conf.json` restricts the bundle target to the `.deb` stage, disables updater artifacts, and drops Tauri's `externalBin` and `resources` placement so nothing lands in `/usr/lib`; `scripts/linux-package-config.py` renders the `files` map and the dependency constraints from [`packaging/linux/dependencies.json`](../packaging/linux/dependencies.json) and the measured floor in `lycaon/internal/platformfloor/linux_floor.txt` (kernel 6.2, glibc 2.39, WebKitGTK 2.44, GTK 3.24.41 for Wayland activation). GTK, WebKitGTK, libsoup and the C library are distribution dependencies; staging refuses a package that bundles them. `fuse3` is a dependency of each family for mounted worker views; a host without `fusermount3` or `/dev/fuse` selects a materialized workspace with a typed reason. Optional fragments other subsystems ship are wired when present: `packaging/linux/polkit/*.policy`, `systemd/*.{service,socket}`, `apparmor/*` (deb only). Maintainer scripts in `packaging/linux/{deb,rpm}/` do exactly: enable `paintedwolf-vault-identity.socket` when it is packaged and restart its service on upgrade, refresh desktop and icon caches, load the AppArmor profile when shipped; on removal they stop the unit and remove empty package directories. They never touch user files or add repositories. No SELinux module ships, and packaging has no module-installation or removal path. The app runs as an ordinary user program, which the targeted policy leaves unconfined. The vault identity service runs under a systemd `DynamicUser` rather than an account the package creates. A Fedora install with SELinux enforcing showed no denials from the app or the service. Installed-package qualification keeps an enforcing Fedora run so a denial introduced by a later change fails release rather than reaching users ([#456](https://github.com/paintedwolf-ai/paintedwolf-code/issues/456)). Package versions follow each family's grammar through `release-metadata.py`'s `linux_package_version` (`1.0.2-rc.1` becomes `1.0.2~rc.1`).

The staging script extracts both packages, verifies the manifest against the extracted bytes, checks every ELF payload is native, compares metadata and dependencies with the catalog, requires the maintainer scripts and that they enable every packaged socket, requires every packaged service to run a manifest-listed helper under `/opt/painted-wolf-code/bin/`, runs `lintian --fail-on error` and `rpmlint` when installed, and refuses anything other than exactly `deb,rpm`. The Linux updater adapter is check-only (see [Updates](#updates)).

The ABI audit reads every ELF's loadable dynamic tables without executing it or
requiring section headers. It checks imported `GLIBC`, `GLIBCXX` and `CXXABI`
versions against `linux_floor.txt`, fails malformed objects and foreign
architectures, and retains object hashes, `DT_NEEDED`, RPATH/RUNPATH and version
requirements under the staged `linux-abi/` directory. The glibc 2.39 envelope
matches Ubuntu 24.04 and RHEL 10; GCC 14's
[ABI ceilings](https://gcc.gnu.org/onlinedocs/libstdc++/manual/abi.html) are
GLIBCXX 3.4.33 and CXXABI 1.3.15. Kernel 6.2 remains the confinement baseline;
the oldest supported Ubuntu installation uses its 6.8 GA kernel. These ceilings
are admission limits, not claims that the full installed dependency closure or
every distribution has been qualified. #731 retains that measurement work.

#### Nix installations

Nix package sources and the NixOS module are versioned with this repository. Consume an exact release source commit from `paintedwolf-ai/paintedwolf-code`, including its committed `flake.lock`; a nixpkgs submission is not required. The flake exposes `packages.x86_64-linux.default`, `packages.aarch64-linux.default` and `nixosModules.default`. The package version comes from the same `VERSION` as the other platforms. These interfaces are being implemented in [#927](https://github.com/paintedwolf-ai/paintedwolf-code/issues/927) and [#929](https://github.com/paintedwolf-ai/paintedwolf-code/issues/929); use a release that contains them. Publication of the first such exact release pin remains pending those changes.

These recipes require a working Nix installation. The official Nix 2.35.3 installer [refuses enforcing SELinux hosts](https://github.com/NixOS/nix/blob/2.35.3/scripts/install-multi-user.sh#L724), as confirmed during Fedora 44 fixture preparation. Qualification keeps SELinux enforcing and records that installer route as unavailable. Another installation and policy combination needs independent native qualification.

Replace `<source-commit>` with the full source commit named by the selected release. Check its release/tag provenance and review the source and lock changes before changing your pin. `flake.lock` records dependency revisions and NAR hashes; language lock files and the derivations' fixed-output dependency hashes describe the remaining fetched inputs. A hash detects a changed input; it does not identify a publisher or authorize unattended vault access. The package manifest describes final installed ELF bytes after Nix fixups; [custody trust](secrets.md#credential-vault) is an explicit administrator decision about that generation.

The following examples require Nix's `nix-command` and `flakes` features. Set `PW_NIX_SOURCE` to `github:paintedwolf-ai/paintedwolf-code/<source-commit>`. A read-only source inspection and a package build do not select an installation owner:

```sh
nix flake metadata "$PW_NIX_SOURCE"
nix build --no-link --no-write-lock-file "$PW_NIX_SOURCE#default"
```

Choose the configuration that already owns the installation. Do not create a second owner merely because the upstream feed reports a newer version.

| Owner | Install and update | Rollback and remove |
|---|---|---|
| NixOS system | Add a pinned `painted-wolf-code` flake input, import its `nixosModules.default` and enable `services.painted-wolf-code`. Review the input/lock change and switch through the system's existing rebuild procedure. A package-only `environment.systemPackages` entry does not register custody. | Select a retained system generation through the administrator's normal rollback procedure. New or reopened app sessions need the service to establish credential custody. A running app may retain an identity it already loaded. Removing the module/package does not erase its retained identities or encrypted credentials; restore the service before reopening. |
| Home Manager | Add the pinned input's `packages.${pkgs.stdenv.hostPlatform.system}.default` to `home.packages`, then use the existing Home Manager activation procedure. Update that input explicitly; do not replace its pin from the app. | Select the intended retained Home Manager generation or restore the prior input and activate. Remove the package from the same `home.packages`. System custody still needs an administrator's NixOS module; a standalone Home Manager activation does not install it. |
| User profile | Choose the actual profile, inspect it with `nix profile list --profile "$PW_NIX_PROFILE"`, and add the selected source with `nix profile add --profile "$PW_NIX_PROFILE" "$PW_NIX_SOURCE#default"`. An exact commit remains pinned. To replace it, record `nix profile history`, remove the observed element name, then add the reviewed new source to that same profile. | Use `nix profile rollback` with that profile and the intended retained generation. Remove the observed element using `nix profile remove`; never guess an element name or profile path. |
| Temporary build | Use `nix build --out-link "$PW_NIX_OUTPUT" "$PW_NIX_SOURCE#default"` with a chosen output link, then launch its `bin/painted-wolf-code`. A temporary build has no profile to upgrade. | Choose another exact source/output and relaunch when ready. Removing the chosen output link releases that root; Nix garbage collection owns unused outputs. |
| Unknown | Find the configuration/profile where the package was selected, or ask its administrator. The running executable identifies a Nix generation and layout; it does not identify NixOS, Home Manager, a profile or an intentional pin. | Do not guess an upgrade, rollback, removal command or configuration path. |

A configuration without a top-level flake can consume the same pinned package through [`builtins.getFlake`](https://nix.dev/manual/nix/2.35/language/builtins.html#builtins-getFlake). This still requires the flakes feature; use a locked commit reference rather than a mutable branch:

```nix
let
  paintedWolf = builtins.getFlake "github:paintedwolf-ai/paintedwolf-code/<source-commit>";
in paintedWolf.packages.${pkgs.stdenv.hostPlatform.system}.default
```

Use that expression in the existing `home.packages` or `environment.systemPackages`. For protected system custody, import `paintedWolf.nixosModules.default` in the administrator's NixOS configuration and set `services.painted-wolf-code.enable = true`. Neither recipe needs a global registry entry, a guessed configuration file path, a broad Nix `trusted-users` grant or a permissive polkit rule.

The app's update check reads the signed upstream release feed only. Its native package facts report source availability as `not_checked`, and Nix ownership and pin state as unknown. The selected source may deliberately retain an older version, lack the announced release, or be unavailable. Stable/preview selection changes the upstream feed, not a Nix input or lock file. A failed check labels a retained offer as previously seen; withdrawal removes the current offer without modifying an installed output. No check changes a profile, switches a system generation, edits a lock file, modifies the store or restarts the desktop.

The optional product binary cache is owned by [#945](https://github.com/paintedwolf-ai/paintedwolf-code/issues/945). Its endpoint and separate Nix public key must be published before it can be configured; existing feed and package signing keys are not Nix cache keys. Administrators explicitly add the published endpoint to `extra-substituters` and its reviewed Nix key to `extra-trusted-public-keys`; selecting a cache changes neither source pins nor custody trust. Keep a source-build path with the product cache absent. Rotation publishes the replacement key before switching signatures, then withdraws the retired key after the announced overlap; revoke a compromised key and substituter from the owning configuration and rebuild from reviewed sources. Cache substitution, rotation and source-build qualification remain tracked in #945 and #932.

Removing an offered release or cache object cannot revoke a pinned source or an already retained closure. Review withdrawal notices, select a supported replacement explicitly and retain any generation needed for recovery. Running desktops retain their own Nix generation until they exit; switching a profile does not change their engine/helper identity. The system custodian accepts only its explicitly selected generations, so a switch can require a full desktop restart or a deliberate administrator-selected transition.

A Nix generation rollback changes application/package files, not the live database or vault. A newer or unknown database schema is refused without mutation; [compatibility](compatibility.md#main-store-durable-db) requires a verified recovery snapshot before migration. Restore a selected compatible snapshot explicitly through the existing recovery flow; history returns to its capture point. Keep device credentials and service identities intact. A pinned old closure is not a database recovery point.

See the [update qualification matrix](operations/update-qualification.md#nix-owner-and-recovery-qualification) for owner-specific installed checks. The recipes above describe the package contract; the first released-pin, owner switching and both-architecture qualification remain pending the package/cache foundation.

### Linux in the next regular release

Both Linux architectures in [`release-platforms.json`](../packaging/release-platforms.json) are public. The next regular release includes them through [`release.yml`](../.github/workflows/release.yml), with the same exact-source Qualification, build, signing, staging, digest and publication gates as macOS. Native field qualification against [`support-matrix.json`](../packaging/linux/support-matrix.json) establishes milestone readiness; it adds no recurring attestation or upload gate.

The user provisions these additional secrets before the release. Private material never enters the repository; the Nix private key must match the committed public identity in [`nix-cache-trust.json`](../packaging/linux/nix-cache-trust.json).

| Environment | Secret | Selected public trust |
|---|---|---|
| `release-signing` | `LINUX_PACKAGE_SIGNING_KEY` | [`signing/keys.json`](../packaging/linux/signing/keys.json) |
| `release-publication` | `NIX_CACHE_SIGNING_KEY` | Key name `paintedwolf-cache-1`, matching `nix-cache-trust.json` |

The existing R2 and feed credentials remain in `release-publication` (`CLOUDFLARE_ACCOUNT_ID`, `CLOUDFLARE_API_TOKEN`, `R2_BUCKET`, `FEED_SIGNING_KEYS_JSON`); its existing `WWW_DISPATCH_TOKEN` and `HOMEBREW_TAP_TOKEN` notify the website and update the tap. The trailing mirror rereads the same retained plan and negative ledger using the existing Cloudflare/R2 credentials before creating a GitHub Release. `DOWNLOAD_BASE_URL` and `HOMEBREW_TAP_REPO` remain environment variables. `release-secrets-check` refuses missing delivery credentials or unmatched public trust. It also signs probes with the updater artifact key, the Linux package key and the Developer ID identity, verifying each against its committed public key, and queries the notary service with the API key. Every release calls it as the first job after `classify`, with both protected environments, so a missing secret or a refused environment stops the run before any build.

| Channel | Regular release | Halt and recovery |
|---|---|---|
| apt and dnf | Signed packages and native repository generations for both architectures; signed `painted-wolf-code-repo` setup packages install the selected repository definition and public key | Restore the selected retained generation; apt receives a fresh `Release`, dated after the halted one, over the restored indexes, because apt keeps an index cached from a later `Release`. A legacy macOS-only last-good release or no replacement activates the pre-published signed empty generation. A higher recovery version advances normally |
| pacman | Signed packages and one repository generation per architecture | Same retained-generation or signed-empty withdrawal; no downgrade or epoch |
| Nix cache | Import both prepared closures and publish signed cache objects plus availability records | Withdraw the availability record; retain closures, NARs and existing pins. A higher recovery version publishes a new availability record |

A read-only selection step retains one structured monotonic channel plan before signing: stable advances Preview when no newer Preview exists; a newer Preview is preserved; a Preview release touches only Preview. Every native repository, setup package, cask, website and feed consumes that selected plan and refuses changed controls. Halts restore only channels actually offering the bad release. The shared per-channel halt plan selects the exact last-good version; default `--last-good` applies that replacement to every affected channel. Each effect prepares `withdraw` or `keep` from its actual published state, and the negative release ledger prepares separately even when feed pointers keep. The complete symmetric barrier admits all native, feed, ledger, Nix, package and website preparations before any mutation. A refusal blocks them all; retained `halt-effects.json` names every action or refusal.

`linux-repositories` builds, signs and independently admits setup packages from the selected signed apt/dnf generations before publication credentials are used. Each setup's source, channel, signing key, repository generation, inventory and installed configuration are checked. Their native filenames and package-specific `.SHA256SUMS`, `.SHA256SUMS.asc` and `.setup.json` companions, plus `linux-package-key.asc`, join the ordinary immutable artifacts under `releases/v<version>/` and the trailing GitHub mirror. The package definition is opt-in; the app never changes repository trust.

Every offered apt/dnf/pacman generation retains its signed empty withdrawal generation before activation. A halt that restores an earlier apt generation signs only a fresh `Release`, `InRelease` and `Release.gpg` over the retained indexes: `release-halt` prepares and admits every effect in `release-publication`, its `sign-native-restore` job signs in `release-signing` with the package key, and `apply-halt` applies every effect back in `release-publication`. dnf and pacman restores and empty withdrawals are byte for byte. Affected updater feeds still require `FEED_SIGNING_KEYS_JSON`. [`release-linux-delivery.yml`](../.github/workflows/release-linux-delivery.yml) publishes the Nix cache through the existing channel owners after the shared release gates and repository activation. The shared lane deposits and publicly verifies packages first, activates repositories, and publishes the cache. It then freshly admits the exact source and constructs `distribution.v1.json` through the existing distribution owner from the collected bytes and actual current-run repository/cache effects. Both the document and `distribution.v1.json.sig` publish under `https://downloads.paintedwolf.dev/releases/v<version>/` with the same public byte verification as packages. Only then may the website, casks, updater and trailing mirror advance. The website notification carries `distribution_sha256`; confirmation checks that digest, the real signature and all seven download links. Halt carries last-good `distribution_sha256` and `bad_distribution_sha256`; the common halt plan carries explicit `last_good_legacy` and `bad_legacy` booleans from the sealed [pre-document release enumeration](../packaging/distribution-legacy-releases.json). The sealed updater bytes and DMG checksums were captured from the public immutable objects; the historical platform catalog is the exact macOS-only contract at `fb382708f34edc69118b3edd037198e34f96cc2d`. A selected legacy release restores its historical macOS-only downloads and the native signed empty projection; an unknown or malformed new document refuses. Publication also carries the exact `publication_channels` list, which every consumer uses without selecting targets again. Each publication authorization rereads the exact-source Qualification record. Linux update discovery reports the owning package manager; installation and recovery stay with that owner.

After publication, check stable and preview separately: reconcile final public digests and signatures with the release artifacts; install each setup package and confirm its exact repository definition and key; refresh apt/dnf/pacman metadata and confirm the selected version on each supported architecture; cold-substitute both Nix closures with the committed public key; and verify the signed update pointer and installed package-source discovery. Run the shared post-publication smoke checks against the actual public bytes. Installed packages and user data remain untouched by withdrawal; application recovery uses a higher version and compatible store recovery through the existing release process.

#### Provisioning Linux delivery credentials

We generate the cache key offline and never commit private material.

**Nix cache.** Store the existing private key corresponding to the committed `paintedwolf-cache-1` public identity as `NIX_CACHE_SIGNING_KEY` in the `release-publication` environment. Run the release secrets check to confirm that its public half matches `packaging/linux/nix-cache-trust.json`.


#### Installed qualification lane

Installed GUI qualification is a local pre-release lane on the native qualification host's VMs, like `den:webkit:atspi`. No GitHub runner executes it: CI runs only what GitHub-hosted Ubuntu runners can. It produces milestone evidence against [`support-matrix.json`](../packaging/linux/support-matrix.json), not a release gate. The lane runs three steps from a clean checkout of the release controller commit that produced the selected plan:

1. `./task test:linux:installed -- --prepare-qualification --source-commit SHA --source-tree TREE --control-run-id N --control-artifact-id N --qualification-plan-run-id N --qualification-plan-artifact-id N --output DIR`. This downloads the release controller's control inputs and plan by exact run and artifact ID, and refuses a checkout whose commit is not the plan's controller commit.
2. `./task test:linux:installed -- --execute-plan --plan DIR/plan/qualification-plan.json --final-artifacts DIR/controls/final-artifacts.json --output EXECUTED`. This runs every planned guest target over SSH and physical input.
3. `./task test:linux:installed -- --retain-qualification --prepared DIR --execution EXECUTED --output RAW`. This retains only a complete, freshly admitted campaign, recording its local producer: controller commit, repository and host.

Each case runs within its own time budget, 900 seconds unless its driver family declares `TIME_BUDGET_SECONDS`. A case past its budget fails, and the campaign continues with the next case.

`scripts.linux_release.installed_results` admits the retained campaign against that catalog, an exact source commit and the final artifact manifest. Each result carries `row_id`, `source_commit`, `artifact_id`, `tier`, `execution` (`native` or `emulated`), `status` (`passed`, `failed`, `skipped` or `unverified`), `environment_facts` and `cases`. Facts contain exactly the catalog's `recorded_environment_facts` keys with recorded nonempty values. Every required case carries `id`, `status` and `evidence`; passing cases need retained `{ "path": "relative/file", "sha256": "<digest>" }` records. Paths must stay inside the evidence directory, including after symlink resolution. `variants` lists every release and scale variant the row's environment declares for that capability, each with `id`, `status` and `observed`: `os_id`, `version_id`, the typed `snapshot` (`kind`, `value`, `channel`), `display_protocol` and `scales_percent`. Admission compares each observation with its declared release, display protocol and scales. A missing, non-passing or mismatched variant leaves the row unverified, and a failed variant fails it. So a run on one release never covers another declared release, and two declared releases cannot share one observed snapshot. All final artifacts require installed results. A report about pre-signing or different bytes cannot certify the final set.

`./task test:linux:installed -- --source-commit SHA --campaign FILE --final-artifacts FILE --evidence-root DIRECTORY` runs that admission through the normal queue. It retains a machine-readable report under the checkout's artifacts and prints the report as JSON, including every missing or unverified required row and the native/manual checklist. Optional `--report FILE` selects a fresh report path and `--catalog FILE` selects a scoped contract fixture. A report cannot replace an input, retained evidence or an existing report. Case drivers must still produce actual observations against the selected installed artifacts; invoking admission does not execute or certify missing cases.

The dispatch-only `Linux installed desktop rehearsal` workflow exercises the same case runner on a GitHub-hosted Ubuntu desktop for amd64 or arm64. Its candidate is chosen through dispatch inputs; nothing is pinned in the repository. It fails unless the retained campaign is accepted, or, for partial diagnostic packages, unless the first-launch diagnosis passed. It grants no qualification or publication authority. Confinement boundaries have one installed smoke each; the confinement contract itself is `./task test:confine:linux`.

Run each installed recovery case in its own fresh graphical account on the selected disposable guest. Its `~/.config/paintedwolf` directory must be absent so the case can own the complete fixture lifecycle. Pass `--case-inputs PATH` to the usual installed case invocation with this JSON:

```json
{"recovery":{"format_version":1,"fixture":"released-corpus-1.0.2"}}
```

Both cases prepare the released store and exercise the installed **Restore snapshot** control. The interrupted capture case stops the engine during migration and verifies recovery on restart. The credential preservation case gives the released profile a nonsecret loopback provider definition and default model, then uses Settings to save a disposable credential after migration creates the recovery point. It checks authenticated turns before and after restoring that point, without re-entering the credential. Each case leaves the recovered fixture in its disposable account.

Architecture-specific performance limits (#455) and the full matrix (#456) remain tracked there; the campaign closes only after its required rows pass. Local execution records do not carry protected workflow provenance, and the release lane reads the exact-source Qualification record rather than these campaigns, so an accepted report grants nothing to a release.

### Updates

Before broad activation, use the [update qualification matrix](operations/update-qualification.md)
to distinguish native tests, publication controls, store migration, and the
packaged application transition.

The app discovers releases through a **signed static manifest on R2** and authenticates downloaded artifacts with version-bound minisign signatures. Stable uses
`updates/stable/key-1/latest.json`; Preview uses `updates/preview/key-1/latest.json`
and receives prereleases plus production releases. Each pointer has a detached
signature beside it (`latest.json.sig`) made at publication time with the
generation's **feed key**; the client verifies that signature, the pointer's channel
and generation (bound through the signed file name `latest-<channel>-key-<n>.json`),
the announced version, and a monotonic timestamp before it reads any field. Signature
verification is the trust boundary. Every release deposits one channel-neutral immutable
manifest at `updates/releases/<version>.json`. Homebrew uses `painted-wolf-code` and
`painted-wolf-code@preview`; each cask writes its initial channel into the
install receipt, and the user can change that preference in Settings.

| Install source | Behavior |
|----------------|----------|
| **Direct download** | Download and verify automatically; install at normal quit or startup. An explicit restart installs sooner. |
| **Homebrew cask** | Notifier only — "vX available", run `brew upgrade --cask painted-wolf-code`. The cask writes an explicit device receipt, so custom Homebrew prefixes work and another user's installation cannot misclassify this app |
| **Linux system package** (apt, dnf, pacman) | Notifier only. Settings shows the owning package, its version and the channel. A newer release is reported together with whether the configured package source offers it, from read-only APT, DNF or pacman cache queries; no upgrade command is presented and download or restart requests return `package_managed` |
| **Unpackaged Linux build** | Reports `unpackaged`; no command, download or restart |

**Staged rollout.** Automatic checks admit a release to a growing fraction of devices as the published manifest ages (10% in its first 24 h, 50% until 48 h, then everyone). Each install draws one random bucket, stored locally in `updates/preferences.json` and never transmitted — the check request stays identifier-free. A user-initiated **Check now** bypasses the ramp, and a release the user has already been shown never disappears behind it. The ramp is an operational stagger for catching a bad release early, not a security boundary.

The Rust shell owns discovery, preferences, downloads, staging, and activation. The WebView receives separate discovery and installation states, a service instance and monotonic revision, and native action capabilities. Commands bind to a release identity covering version, channel, target, key generation, URL, and signature; they never accept a local artifact path. The feed and artifacts come from `downloads.paintedwolf.dev` without redirects. Native Linux feed checks resolve each pointer and signature URL through the host's environment and desktop proxy policy, using a bounded private engine child from the running package generation. The shell retains and verifies its engine descriptor against the package manifest; a mismatched installation requires a restart. Proxy credentials stay in the child output pipe and the transport, and policy errors refuse the check instead of connecting directly. Automatic proxy scripts require manual configuration. Other native transports continue to connect directly. Pointer reads are capped at 1 MiB and their signatures at 16 KiB; the check request times out after 30 s and a download after 30 min. Background preparation streams at most 2 GiB of artifact bytes and verifies the signed version. macOS expands at most 8 GiB with bounded archive entries and contained links; Linux downloads nothing. Disk checks reserve another 256 MiB. The scheduler checks 30 s after launch and every 6 h; after a failure it retries after 30 min, doubling to a 6 h cap with up to 255 s of jitter, and a check that stepped aside for in-flight work retries after 5 min. With automatic updates off it re-reads the preference hourly.

Native device files live under `updates/`: versioned preferences (`preferences.json`), the newest accepted pointer timestamp per feed (`feed-state.json`), and, per installed application path under `installations/<path-sha256>/`, the verified staging directory, `ready.json`, `rejected.json`, the activation journal `transaction.json` with its `receipts/`, and the private `records.lock` and `preparation.lock` files. `install-source.json` beside them is the Homebrew receipt. Unknown preference and journal formats are refused unchanged; an unreadable preference file disables automatic updating for that run and reports why. Unreadable ephemeral records (`ready.json`, `rejected.json`, `feed-state.json`) are moved aside as `*-quarantined-<uuid>.json` and rebuilt. Records written by other releases follow [Compatibility § Device configuration](compatibility.md#device-configuration).

The public macOS adapter prepares a complete app beside the installation and uses an atomic directory exchange. Its helper is the signed application executable inside the installed bundle, invoked in native-only `--apply-update` mode; no WebView or engine is created in that mode. Releases through 1.0.2 ran a copy of that executable outside the bundle, which macOS kills; those installations activate a committed update on their next launch. A committed journal and exclusive installation lease are required. Preparation records the executable hash and a complete file, symlink, and permission digest from the authenticated archive. Startup restores that small receipt without re-reading the archive before opening a window. Production code-signature checks require the same Developer ID team as the running signed executable. The helper reuses that exact bundle only after validating its complete digest and signed resource seal; missing or changed preparation is rebuilt from the verified archive. Executable hashes reconcile an exchange interrupted before the final journal write. The canonical parent directory inode is the admission gate, and the installed bundle directory inode carries the lifetime lease across accounts. The gate protects lease acquisition, exchange, and downgrade; it is released while waiting for other processes. Activation locks both bundle inodes during exchange and retains the new installed inode afterward. A coordination failure refuses launch. Concurrent ordinary launches share the lifetime lease without waiting for the first process to quit. A verified external reinstall retires the superseded transaction receipt. Recovery never deletes the old bundle before publishing the new one, never treats unexpected process death as a new installation request, and never automatically launches an old binary against a newly upgraded database. The Linux adapter is check-only. `src-tauri/src/linux_install.rs` captures package ownership of the running executable through the native package database (`dpkg-query`, `rpm`, or `pacman`). That process identity stays distinct from the fresh database version observed during an update check. A general package-owner workflow is not an offer for the version in the upstream feed. The feed check runs on the shared schedule and channel preference and reads the manifest version without a Linux artifact entry; the resulting candidate carries no artifact URL or signature, so download, restart, and automatic installation are never offered, and explicit requests return the structured `package_managed` refusal. Nothing under the install root is ever written by the app. Windows has no automatic activation adapter.

Linux source checks first re-read the native package database owner of the process-captured original executable path. A changed or ambiguous owner stops candidate claims; it never rewrites the captured running identity. They then use bounded, read-only cache interfaces under `linux_install/source`: python-apt selects the configured APT policy candidate, hold and trusted origin/suite; DNF5 uses cache-only JSON check-upgrade (DNF4 has a fixed query-format fallback); pacman uses a print-only full-system upgrade without refreshing its databases. The query has one eight-second deadline, a 64 KiB output cap per command and cancellation that terminates only its own child process group. A failed fresh query replaces earlier source facts. Raw package versions, configured source identifiers and suites are retained; an upstream stable/preview preference changes no repository configuration. DNF transaction/versionlock policy and unobserved pacman group holds remain explicitly unknown. Cached candidates establish neither remote freshness nor successful installation. Missing adapters, missing packages, holds, untrusted origins, ambiguous results and wrong architectures have structured outcomes; they never turn into an upgrade command. Nix source ownership remains unknown without a selected owner contract.

A final channel recheck has a three-second total deadline. Expiry during replay-state admission is a local-state failure, not a transport failure. An offer the origin confirmed within the last 24 hours still installs when that recheck has a transient transport or server failure; rejected signatures, malformed responses, replay, and local-state failures never use the offline allowance. A rejected feed clears the staged confirmation until a valid check succeeds. Clock rollback also makes a confirmation ineligible; an older offer is deferred quietly by quit and launch and reported by an explicit restart. A withdrawn offer never installs. A committed handoff belongs to the installation: the helper polls for the exclusive lease for ten minutes, a surviving instance in the same account re-launches the helper when it quits, and the next launch in that account that wins the lease completes it. Other accounts share the bundle lease but never read that account’s private journal. A launch admitted alongside another instance skips startup installation and admits its engine, so a staged second copy stays usable while activation must wait. Settings explains that the originating copy may need to be reopened. Installation failure blocks further automatic activation of that release until explicit retry or a different release, preventing startup loops. Additional privileges are not requested by background work.

**Upgrade fixtures.** Before tagging, `./task upgrade:corpus:prepare` freezes the candidate's exact revision and shape into `lycaon/testdata/upgrade-corpus/<VERSION>/`; review and commit it with the candidate. A candidate fixture stays editable until its version ships; a released fixture is immutable. `release:preflight -- --require-corpus` checks the current engine's exact baseline against the fixture metadata, standalone database, and independent archived database, and verifies archive inventory, checksums, and copied preferences, so an unchanged product version cannot hide a stale schema. `./task upgrade:corpus:seed` defaults to the same versioned directory and accepts `--out` for a scratch fixture. `./task upgrade:corpus:boot` boots each supported fixture through the normal startup path, requires a healthy server, and checks semantic history and retained files; registered older baselines must upgrade and remain healthy across restart, unknown/future shapes are refused without mutation, and full archive restore is staged into a different data root and checked after reboot. `./task upgrade:rehearse` requires the exact prior release fixture and matching application version, exercises that release before upgrading it, and checks history through the candidate API; recovery mode is a failure for a supported fixture. `pw diagnostics store-baseline <store.db>` exposes the read-only baseline identity.

Prepare only the version selected in `VERSION`. A future final-version fixture
prepared before a candidate schema change is not release evidence: remove that
unreleased fixture and prepare it again after selecting the final version. Keep
released fixtures unchanged. To replace the current unreleased candidate, seed
into a separate directory with `./task upgrade:corpus:seed -- --out <directory>`,
boot it with `./task upgrade:corpus:boot -- <directory>`, and replace the candidate
only after verification. Never relabel a fixture by editing its manifest; the
standalone store, backup, semantic expectations, and checksums must agree.

**Halt and recovery.** Run the protected `release-halt` workflow with the
affected channel, signing generation, active bad version, and last-good version.
It is the complete multi-surface withdrawal controller; `dry_run` defaults to
true. The local signed-feed and negative-ledger primitive is `./task release:halt -- --channel <stable|preview>
--generation <number> --bad <bad> --last-good <last-good>`.

A halt prevents new installs and stops older clients discovering the bad version; it does not downgrade clients that already installed it. Build recovery from the last-good source plus any compatibility/security repair, bump to a version higher than the bad release, run `./task release:recovery:prepare -- --withdraws <bad> --restores-from <last-good>`, review and commit `.release/recovery.json`, and use the normal signed release workflow. This fix-forward preserves monotonic SemVer, current data compatibility, notarization, and the updater's trust model. Remove the recovery record for the following ordinary release.

**Signing custody.** Two minisign key pairs per generation, with different roles and different homes:

- The **artifact key** signs release archives at build time. `release.yml` refuses to build a candidate without it. `TAURI_SIGNING_PRIVATE_KEY` and `TAURI_SIGNING_PRIVATE_KEY_PASSWORD` live in the `release-signing` environment and never reach a publication job.
- The **feed key** signs channel pointers at publication time (`activate-updater` and `release-halt`) and never signs code. `FEED_SIGNING_KEYS_JSON` lives in the `release-publication` environment and never reaches a build job. A compromised feed key can only point clients at artifacts the artifact key already signed.

Generate a pair only as part of the documented rotation procedure:

```bash
bunx --bun @tauri-apps/cli signer generate -w ~/.tauri/painted-wolf-code.key
bunx --bun @tauri-apps/cli signer generate --ci -w ~/.tauri/painted-wolf-code-feed.key
```

Both **public** keys are committed per generation in [`packaging/update-keys.json`](../packaging/update-keys.json) (`public_key` and `feed_public_key`); the client embeds the registry at build time, and `release:preflight` refuses a generation whose two keys are the same. Windows, a candidate platform that is not published, is configured for Azure Artifact Signing through Tauri's custom signing command: `AZURE_CLIENT_ID`, `AZURE_CLIENT_SECRET`, and `AZURE_TENANT_ID` are protected secrets; `AZURE_ARTIFACT_SIGNING_ENDPOINT`, `AZURE_ARTIFACT_SIGNING_ACCOUNT`, and `AZURE_ARTIFACT_SIGNING_PROFILE` are protected environment variables. Publishing Windows requires qualifying its engine artifact and packaging signatures together.

**Signatures bind the product version.** Every signature's trusted comment is
`timestamp:<unix>\tfile:<name>\tversion:<product version>`, written by `tauri signer
sign`. The client refuses an artifact whose signed version differs from the offer and a
pointer whose signed version differs from the manifest it carries. `tauri build` signs
with the native bundle version, which drops the prerelease, so `den-build-bundle.sh`
re-signs every updater artifact of the build with `tauri signer sign --app-version
<VERSION>`. Staging verifies the signature cryptographically against that version, and
the manifest assembler and `release-validate-updater-manifest.sh` refuse any feed whose
signatures name another version. `release-r2-publish-pointer.sh` signs the pointer's
final bytes under the name `latest-<channel>-key-<n>.json`, checks the bindings with
`feed_signature.py`, publishes the signature before the pointer, and verifies both on
the public domain. The client stores the newest accepted timestamp per feed and refuses
an older pointer, so a replaced or withdrawn pointer cannot be served back to a device
that has already seen its successor. A stable release that also advances the
Preview feed is signed for its own version, so Preview clients install it like
any other offer.

**Linux package signatures.** `packaging/linux/signing/keys.json` selects the
full OpenPGP fingerprint and generation for native Linux package and repository
metadata signatures. `python3 -m scripts.linux_release.signing` provides isolated
RPM signing, detached signatures and clear-signed apt `InRelease` generation.
Each operation imports only the selected public key into a private keyring,
checks the private identity when signing, verifies the result with RSA/SHA-512,
and replaces the destination only after verification. The private key comes
from the protected `LINUX_PACKAGE_SIGNING_KEY` environment or an explicitly
selected owner-only file; it is never a command argument. This trust is distinct
from updater/feed signatures and Nix cache trust. In the release lane only the
`release-signing` jobs receive this key; see [Linux in the next regular release](#linux-in-the-next-regular-release).

`./task release:rehearse:linux-signing -- --receipt /absolute/path/result.json`
runs a local, non-publishing rehearsal with a disposable key and tiny RPM fixture.
Add `--candidate-dir /absolute/path/candidates --require-architectures x86_64,aarch64`
to exercise retained candidate packages without changing their original bytes.
The candidate CI legs run this mode and retain its public receipt. It checks
correct/wrong keys, unsigned and damaged RPMs, changed metadata, clear and detached
signatures, and production rejection of fixture keys. Private fixture material
and its agent/keyring are removed when the rehearsal finishes. No production
credential or R2 request is needed. The verification queue admits it under its
own `linux-signing-fixture` lock, apart from the credentialed `release:live-test`
R2 rehearsal. Repository activation, key rotation and CDN consistency
are verified by the format-specific publication work.

**Native apt/dnf repository rehearsals.**
`./task release:rehearse:native-repositories -- --receipt /absolute/path/result.json`
uses disposable keys and three tiny native package versions. It requires `apt-ftparchive`,
`createrepo_c`, `dpkg-deb`, `rpmbuild`, and the signing tools above. Its receipt covers
signed apt indexes, RPM signatures and metadata, inventory readback, retained generations,
stale activation refusal and explicit recovery. It does not qualify the application,
perform installed application upgrades, or publish to R2. Assembly, signed-index
admission, publication, recovery/withdrawal, candidate retention and setup-package
refusals are exercised directly by `./task test:runner` against committed signed
fixtures under `scripts/verification_tests/distribution/testdata/`; on Linux those
tests require the native tools and fail rather than skip when one is missing.

A separate target retains repositories for actual application candidates:
`./task release:rehearse:native-candidates -- --candidate-dir /absolute/path/packages --retain-repositories /absolute/path/new-output --source-commit <40-character-runtime-source> --version <product-version> --channel preview --release-build <selected-RELEASE_BUILD> --architecture amd64 --architecture arm64 --receipt /absolute/path/receipt.json`.
The input directory contains exactly one DEB and RPM for each selected architecture.
The output must be new and outside the input directory; the receipt must remain outside
both. Native package names, versions and architectures must match the independent
selection. This creates disposable test trust, retains the final signed RPM bytes,
DEB and repository inventories, and a public-only trust catalog. Private keys are
removed before retained objects are reverified. `candidate-repositories.json` records
the runtime source, release build, package input and final hashes, generation identities,
and relative retained paths. The separate receipt also records the publisher source
revision and tree. Serve these retained directories only in an isolated qualification
environment with their explicitly selected test trust. This mode performs no R2 request,
installation, production signing or application qualification.

`python3 -m scripts.linux_release.native_repositories` assembles selected native
packages into a new generation. `python3 -m scripts.linux_release.repository_transaction`
accepts `--directory`, `--store`, `--base-url`, `--catalog`, and
`--expected-generation` (omit only for a new channel). This publisher owns a local
origin directory; it does not upload to R2. All referenced objects are copied and
reverified before activation. Apt retains package objects and by-hash indexes and
replaces `InRelease` last. Dnf replaces a mirrorlist containing an immutable generation
URL, so metadata and its signature share a versioned base URL. Configure immutable
caching for `generations/`, `pool/`, and `by-hash/`; channel metadata and mirrorlists
require no-store caching and zero negative-cache TTL. The deployment must serialize
publishers across hosts; a filesystem lock covers publishers sharing this origin.

**Explicit repository setup packages.** The native repository owner can construct
`painted-wolf-code-repo` DEB/RPM packages with
`python3 -m scripts.linux_release.repository_setup --directory /absolute/path/generation --catalog /absolute/path/keys.json --destination /absolute/path/new-setup-output --base-url https://reviewed-origin.example --private /absolute/path/owner-only-signing-key.asc`.
The generation must first pass its full inventory/signature admission. Use
`--rehearsal` only with disposable test trust. The output includes the setup package,
signed `SHA256SUMS`, public key and generation-bound `setup.json`; no private key is
copied. Verify the published full key fingerprint through the separately trusted
release channel, verify `SHA256SUMS.asc` with that key and check `sha256sum -c SHA256SUMS`
before installation. The explicit one-step setup is `sudo apt install ./painted-wolf-code-repo_<native-version>_all.deb`
or `sudo dnf install ./painted-wolf-code-repo-<native-version>-<generation>.<channel>.noarch.rpm`.

Setup installs only the selected channel configuration and public key. It does not
install or restart the application, refresh repositories, import global RPM trust,
or run scripts. Dnf prompts for the configured key when its repository is first used;
verify that fingerprint explicitly. The configuration is a package-managed conffile:
review package-manager prompts or `.rpmnew` files when changing channels or keys.
The setup native identity includes its selected signing generation and channel, so a
same-application-version trust upgrade replaces the previous key through ordinary
package upgrades. Only one setup package/channel is selected at a time; feed
preferences do not change it. Switching to a lower setup version/channel requires an
explicit reviewed downgrade (`apt install --allow-downgrades ./<setup.deb>` or
`dnf downgrade ./<setup.rpm>`).
Use `sudo apt purge painted-wolf-code-repo` or `sudo dnf remove painted-wolf-code-repo`
to remove unmodified setup files. Locally modified configuration may remain for review;
removing setup leaves the installed application and mutable user data intact. The
local native rehearsal installs and removes both setup formats in isolated roots,
checks exact owned bytes and preserves a mutable user-data sentinel.

The protected controller admits this control/trust surface separately from application
packages through `scripts.linux_release.repository_setup_admission.admit_setup`.
It supplies independently selected source, version, channel, generation inventory,
origin and signer facts after verifying retained server artifact provenance. The API
freezes regular input files and trust, verifies the exact signed checksum and native
RPM signature, then reads native identity, script/trigger declarations, conffiles,
relationship headers and exact root-owned payload bytes without installing anything.
A producer's `setup.json` or accepted receipt does not authorize publication. Source
and generation binding remain the controller's independent responsibility; the setup
package carries configuration and trust rather than an application artifact identity.

Every generation retains `client.conf`, the selected public key, exact inventory,
source commit, and version. The configuration is an explicit setup artifact; installing
the application does not add repositories or trust. For apt, verify the full catalog
fingerprint with `gpg --show-keys --with-colons package-key.asc`, install the reviewed
public key as `/etc/apt/keyrings/painted-wolf-code.asc`, and install `client.conf` with a
`.sources` extension in `/etc/apt/sources.list.d/`. For dnf, verify the same fingerprint,
install the reviewed key as `/etc/pki/rpm-gpg/painted-wolf-code.asc`, import it explicitly
with `sudo rpm --import /etc/pki/rpm-gpg/painted-wolf-code.asc`, and install the reviewed
configuration with a `.repo` extension in `/etc/yum.repos.d/`. Keep `gpgcheck=1` and
`repo_gpgcheck=1`. Run the package manager's normal refresh/upgrade after setup.
Stable and Preview use separate configurations; changing an app preference does not
change repository selection, holds, pinning, or priorities.

For recovery, select a retained verified generation and pass `--operation recover` with the
currently active generation identity. This restores offers only; it does not modify
installed packages or mutable application data. A withdrawn offer is replaced by the
retained last-good index. Keep every referenced object while any supported index may
still be cached. Rotation requires explicit verification/import of the successor key;
keep predecessor public keys and generations for skipped-release recovery. This local
origin rehearsal does not establish custom-domain CDN convergence; production publication
verifies public bytes and cache roles itself.

**Pacman repository rehearsal.**
`./task release:rehearse:pacman-repositories -- --receipt /absolute/path/result.json`
runs on an Arch-family environment with `makepkg`, `repo-add`, `bsdtar`, `gpg`,
`fakeroot`, `git`, and passwordless sudo for disposable installation roots. It builds
three tiny native fixtures, checks signed databases and embedded package signatures,
and checks actual pacman ownership and N-to-N+1 upgrades in isolated roots. It
neither installs the application on the desktop nor publishes to R2. Assembly,
database and signature admission, publication, and recovery/withdrawal refusals
are exercised by `./task test:runner` against committed signed fixtures under
`scripts/verification_tests/distribution/testdata/`. On Linux those tests require
`bsdtar`, `makepkg` and `gpg` and fail when a required tool is missing. Assembly needs
`repo-add --include-sigs` (pacman 6.1 or later); committed generations are regenerated
on Arch and the rehearsal qualifies assembly.

For an owned SSH VM, `./task release:rehearse:pacman-vm` takes `--ssh-host`, `--ssh-port`, `--ssh-identity`, `--ssh-known-hosts`, and `--receipt`.
It requires strict known-host verification, transfers only the admitted Python
release modules into a new temporary directory, and removes that directory afterward.
The VM needs the native tools above; update it with a complete `pacman -Syu` before
installing missing build tools. Do not use partial system upgrades.

`python3 -m scripts.linux_release.pacman_repository` creates a signed generation;
`pacman_validation.admit` verifies every selected byte, both database archives and
their aliases, embedded signatures, native identity, architecture and referenced
packages.

Repository setup is explicit: verify the catalog's full key fingerprint independently,
import and locally trust the reviewed key with `pacman-key`, then add only the desired
Stable or Preview repository. Keep `SigLevel = Required DatabaseRequired`; never use
`TrustAll` or `SigLevel = Never`. A generation-pinned `Server` is appropriate for
recovery, but does not automatically follow new releases. Run `sudo pacman -Syu`
for ordinary configured-repository upgrades. An upstream release or enabled
configuration does not prove a source offers that version. Keep package holds,
stale databases, source unavailability and channel choice visible. Removing an
offer changes future availability; it does not uninstall packages or erase mutable
data. Retain signed generations and keys for explicit manual recovery. Artix
services, arm64 and installed application workflows require their own evidence.

`python3 -m scripts.linux_release.pacman_publication` accepts the selected generation,
local `--store`, `--base-url`, trust `--catalog`, and reviewed `--expected-generation`.
It retains immutable package bytes and complete signed generations, then activates
required-signature databases. Pacman fetches database/signature pairs in separate
requests: signatures publish first, mismatched pairs fail closed, and a refresh retry
after both no-store objects converge recovers. Preserve packages referenced by older
cached databases. `--operation recover` selects a previously retained healthy index and does not
change an installed package. The native rehearsal exercises configured `pacman -Syu`,
a deliberately mismatched database/signature refusal, restoration and retained-index
recovery. Cache immutable generation and
package objects; use no-store metadata and zero negative-cache TTL.

The protected Python API requires a keyword-only `authorize` callback returning
exact `True` before the first credentialed transport access and again after predecessor
recheck, immediately before client authority activation. The callback receives the
selected manifest, raw directory, protected catalog, namespace, origin, predecessor,
operation and phase; accepted JSON is not authority. The CLI supplies no callback and
keeps production closed.

Repository R2 activation retains a per-channel `pending.json` before changing mutable
client authority. The plan binds the exact generation, activation record, reviewed
predecessor, operation, phase, origin and namespace. An interrupted plan permits only
an exact retry; it has no time-based expiry. The publisher verifies authority and
`current.json` readback before marking the plan complete. A different release or
recovery must wait for that exact operation to converge, even when the client authority
was already written before a crash. Protected workflow serialization remains required;
this recovery record does not grant independent writers or replace predecessor checks.

`python3 -m scripts.linux_release.repository_r2` uploads the same origin structure
through the existing R2 immutable-object helper and serialized release owner. Its
current entry point requires `--rehearsal` and a `release-system-tests/<run>/...`
prefix; production use comes only from the release lane's `scripts.linux_release.release_repositories`, which supplies the authorization callback.
It verifies public custom-domain bytes and object cache roles before replacing
`InRelease` or a dnf mirrorlist, then verifies the authority and activation record.
Interrupted uploads retain unreferenced objects and retries accept identical bytes.
Reviewed expected-generation checks run before and after upload. Cross-host
serialization belongs to the protected release workflow, not an R2 list-before-write
check. `test:runner` covers ordering, interrupted upload/retry, stale plans, concurrent
state changes, immutable collisions and fixture-prefix refusal against a real local
generation and an in-memory object store. Those contracts do not replace a credentialed
custom-domain rehearsal. Use only explicitly supplied test credentials; no credential
lookup or automatic production fallback occurs. Repository manifests bind the exact
source commit, final signed package hashes and a canonical `inventory_sha256` over
their selected object rows for final-controller admission.

`python3 -m scripts.linux_release.pacman_r2` uses the same explicit manifest and shared
R2 object transport. It currently requires `--rehearsal` and an isolated
`release-system-tests/<run>/...` prefix. Production use comes only from the release lane,
whose callback binds the exact source and final public package digests. Protected workflow
serialization owns cross-host publishers; expected-generation checks before and after
upload refuse stale competing plans. `test:runner` covers ordering, interrupted pairs
and retries against a real local generation and an in-memory object store. Real CDN
convergence remains a separate credentialed qualification.

For explicit pacman trust setup, inspect the selected catalog's full fingerprint,
then use `sudo pacman-key --add /path/to/package-key.asc`, inspect
`sudo pacman-key --finger <full-fingerprint>`, and locally trust that reviewed identity
with `sudo pacman-key --lsign-key <full-fingerprint>`. Add the reviewed repository
configuration afterward and run a full system upgrade. To remove the application,
close it and use `pacman -Qo` on its executable to identify the actual owning package,
then `sudo pacman -R <owning-package>`. Package removal does not request a mutable-data
wipe. Keep Artix's actual service/dependency choice and the verified shared native
install script.
Both manifest families bind their selected signing generation/fingerprint, source,
final package hashes and canonical object inventory identity for release admission.

Repository generation operations are explicit: `--operation publish` advances a
version under its existing signing identity; `rotate` requires a distinct key and
strictly newer signing generation; `recover` selects an exact retained healthy
manifest; `withdraw` selects that retained replacement and permanently marks the
previous generation and version as withdrawn. Reoffering either identity refuses.
Operation receipts carry `operation`, `previous`, source, signer and final inventory
facts; an ordinary release publication cannot authorize another operation. Retained
`key-catalog.json` contains only the selected public key facts, so private or unknown
catalog fields never enter the origin. Existing installations and mutable data are
outside this publication owner's mutation scope.

The existing protected `release-system-live-test` workflow accepts the explicit dispatch
modes `native-repositories` and `pacman-repositories`; the scheduled/default updater rehearsal remains
`release:live-test`. Native mode runs `./task release:rehearse:native-repositories-r2`
on amd64 and arm64 Ubuntu runners, and pacman mode runs `./task release:rehearse:pacman-repositories-r2`
in an official digest-pinned Arch base-devel container as an unprivileged fixture
owner, each with only the existing `release-rehearsal` test environment. No secret
values need to be loaded locally. The R2 target stages immutable objects,
exercises a warmed missing authority, a deliberately corrupted test object and its
restoration, retries, rotation, withdrawal and retained recovery under a unique
`release-system-tests/` prefix. `--phase stage` supports interruption before activation;
the exact source can resume with `--phase activate`. Public byte/cache-role readback
precedes activation, and no cache purge is used. Test generation objects remain under
the receipt's owned prefix for inspection and recovery; test private keys are removed.
Receipts distinguish these format fixtures from a qualified application campaign.

**Key generations preserve skipped-release updates.** [`packaging/update-keys.json`](../packaging/update-keys.json) is the public-key registry. It declares the key generation signing this release, the generation embedded for its next update, and every retained predecessor bridge. The native updater derives both channel URLs and both embedded keys from that same compiled generation. Artifact staging verifies signatures with the **signing** key, which differs from the embedded key for a bridge, and each platform fragment and immutable manifest bind both key fingerprints.

To rotate, append the next generation with both of its public keys; set the source row's successor and stable bridge version; set `signing_generation` to the old generation and `embedded_generation` to the successor. The bridge version must exceed **both** source-channel pointers, including the highest Preview release. Publish the bridge with the old private key. Both old feeds now remain at that verifiable bridge; ordinary releases to a closed generation are refused. Then select the successor for both fields and sign later releases with its key. Retain every old key, bridge artifact, and generation-scoped feed indefinitely. A client missing two rotations follows both bridges across restarts. Never point an old feed at bytes signed only by its successor. For a compromised old key, use independent trust recovery/manual reinstallation; ordinary rotation does not repair a compromised trust anchor.

A withdrawn bridge requires a reviewed `./task release:halt -- --plan PATH` plan. It names `source_generation` and a `feeds` array covering both source channels and every existing successor channel. Each entry declares `generation`, `channel`, and either `bad`/`last_good` or an explicit unaffected `keep_version`; a generation-1 feed must name a `last_good`, because the 1.0.x clients that read it ignore the `withdrawn` marker. The tool reads all affected feeds and validates every halt before changing any pointer; changed or omitted offers refuse the plan. The protected workflow accepts that same JSON, withdraws every bad GitHub mirror, and restores only the newest affected channel casks and website offers. A replacement bridge gets a strictly higher version and updates the source's registered bridge; retained immutable artifacts remain untouched. Every subsequent bridge must remain newer than its predecessor. The offline generation rehearsal runs with `./task release:halt -- --self-test` and through the release contract tests; credentialed pointer behavior remains in `release:live-test`.

### Release preparation

The reusable [release preparation](../.github/workflows/release-prepare.yml)
builds the unsigned artifacts of one source commit, all at once: deb, rpm and
pacman packages for x86_64 and aarch64, the `default` Nix closure for both
systems, and the macOS application compiled before any signing
(`./task den:bundle -- --phase compile --archive PATH`; `--phase package`
signs, notarizes and builds the disk image from that archive). Package jobs
lint the production deb and rpm metadata on a tiny payload before the compile,
then audit and lint the real packages, and rehearse signing with a disposable
key. No job holds a signing or publication credential, and nothing is published.

Each artifact holds a `preparation.json` stamp with its source commit, source
tree and a content digest over every file. The run ends with the
`release-preparation-<commit>` receipt listing every artifact. A consumer runs
`python3 -m scripts.release_preparation verify` and refuses an artifact whose
stamp names another commit or tree, or whose bytes changed.

A call first looks for a receipt for the same commit and tree that is still
retained (90 days) and reuses it, compiling nothing. Only a receipt from a
schedule, push or dispatch run of this repository whose workflow commit is on
`main` counts; pull request runs and branch dispatches never vouch for
artifacts. A failed lookup builds. A caller that names a run, as a publishing release names
the preparation its Qualification checked, reuses that run's receipt or stops;
it never builds a replacement. The `artifacts` output gives each artifact's id
and digest, and consumers download by id and pass the digest to `verify`.

A publishing release calls it after the credential probe with the run recorded
in its Qualification receipt. It signs the macOS archive and the Linux packages
and verifies the Nix closures from that run before anything is public, and
imports the closures once, when it publishes the cache. It compiles nothing, and
a signing rerun repeats only the signing job. A dry run reuses or builds a
preparation of its source. The
[Linux candidates workflow](../.github/workflows/linux-candidates.yml) calls it
for packaging pull requests into `main` when they open ready or become ready,
weekly for `main`, and by dispatch for any commit
(`gh workflow run linux-candidates.yml --ref <branch> -f source_sha=<commit>`).
Each pull request has its own concurrency group. Installed rehearsals select
the `prepared-linux-<arch>` artifact of such a run by exact run, artifact,
controller and source identities; the artifact grants no installed or
publication authority.

When a package stage fails after the build starts, the job runs
`./task release:candidate:diagnostics -- --source CHECKOUT --controller SHA --output FRESH_DIR`
from the same source checkout. It retains the canonical assembled packages with
hashes and an explicit report that grants no complete-candidate, installed or
publication authority.

### Release dry run

The isolated R2 rehearsal uses S3 credentials with **Object Read & Write** permission scoped to its test bucket. Create `~/.config/paintedwolf/release-rehearsal.json`, owned by your user with mode `600` (or read-only `400`):

```json
{
  "schema_version": 1,
  "endpoint_url": "https://<account-id>.r2.cloudflarestorage.com",
  "bucket": "paintedwolf-release-test",
  "access_key_id": "<R2 S3 access key ID>",
  "secret_access_key": "<R2 S3 secret access key>",
  "download_base_url": "https://test-download.example.com"
}
```

Use the bucket's actual S3 endpoint, including its jurisdiction suffix when applicable. `download_base_url` is the HTTPS origin serving that test bucket; it needs public reads and must exercise the intended CDN cache rules. An optional `session_token` supports temporary S3 credentials. The file is JSON, never sourced as shell code; symlinks, unknown fields, duplicate fields, and files readable by other users are refused. Keep it outside the repository. No Cloudflare account API token is needed.

With AWS CLI v2, bun, curl, jq, Python 3, and Ruby installed, run `./task release:live-test`. Override the config path with `RELEASE_TEST_CONFIG=/absolute/path/config.json`. The rehearsal writes beneath a unique `release-system-tests/<run-id>/` prefix and cleans up only its recorded keys. Use a dedicated test bucket and download domain: this is a credentialed write/delete test, not an offline check or public release.

The protected `release-rehearsal` GitHub environment uses `RELEASE_TEST_R2_ACCESS_KEY_ID` and `RELEASE_TEST_R2_SECRET_ACCESS_KEY` secrets, optional `RELEASE_TEST_R2_SESSION_TOKEN`, and `RELEASE_TEST_R2_ENDPOINT_URL`, `RELEASE_TEST_R2_BUCKET`, and `RELEASE_TEST_DOWNLOAD_BASE_URL` variables. These environment fields are the fallback when no local config file exists. Local execution clears inherited AWS profiles, role credentials, metadata discovery, and Cloudflare tokens before invoking S3. Production publication credentials are unchanged.

Run `./task release:preflight -- --static` and `./task release:preflight -- --require-corpus` first, then run the `release` workflow from the Actions tab via `workflow_dispatch`. Manual dispatch with an empty `release_tag` validates production updater configuration, builds and signs every public platform, notarizes and staples macOS, and uploads review artifacts without publishing. To publish an existing tag using the current release controller, dispatch from `main` with `release_tag=v<version>`. Admission resolves the tag once, requires that commit to have landed on main and passed full exact-commit Qualification, and pins every build and publication checkout to that SHA. Later main merges do not change the selected source. Tag pushes also publish. Only public-platform artifacts enter either publication path. A publishing run and `release-halt` share one concurrency group; an empty-tag dry run and a replay each get a group of their own, so neither waits behind the other nor delays a halt.

The protected `release-signing` environment must allow `main` for the trusted manual controller, alongside release tags `v*`; `release-publication` uses the same ref policy. Feature branches cannot dispatch selected-tag publication. Admission, sidecar/store rehearsal, the [desktop self-upgrade gate](#desktop-self-upgrade-release-gate), signing, notarization, artifact verification, credential checks, and monotonic feed promotion remain mandatory. Historical tags whose embedded workflow predates this path can be published by the current controller without changing their tag or source. The trusted controller also supplies the macOS native notarization adapter: it retains Apple's accepted ticket contents and every staple/validation result, validates the app ticket before Tauri creates its updater archive, and refuses missing or failed operation receipts. Stapling gets at most three attempts, with 10- and 30-second delays; retries do not resubmit notarization or weaken final artifact verification. Evidence uploads even when packaging fails. Failed signed updater archives are retained for 14 days so ticket diagnosis can reuse their exact bytes without another build. This lets an unchanged, qualified application tag use repaired packaging control without replacing its source.

### Clean-Mac validation

Every check that is decidable from the artifact already runs in the release workflow: `bundle:verify` (arch slices, macOS floor, dylib paths, nested signing, hardened runtime, entitlements, staple, Gatekeeper, and the packaged engine's probes, all blocking). Run `./task bundle:smoke -- --dmg PATH` in a logged-in GUI session. Accept the normal Gatekeeper Open prompt if macOS shows it. The check launches the app through LaunchServices and verifies its bundled child engine. It then exercises authentication, the workflow catalog and document editing with the same signed engine in standalone mode on the disposable profile. This optional verification tests the artifact on a second Mac, ideally one that has never run a dev build:

1. Download the DMG from the dry-run's build artifacts or public download.
2. Re-run the structural audit on the downloaded copy:

```bash
./task bundle:verify -- --app "/Volumes/Painted Wolf Code/Painted Wolf Code.app" --dmg ~/Downloads/painted-wolf-code_v<version>_darwin-aarch64.dmg --require-signed
```

3. **Set the quarantine bit if downloaded outside a browser.** A DMG you `curl`ed or pulled directly from GitHub Actions carries no `com.apple.quarantine` xattr:

```bash
xattr -w com.apple.quarantine "0083;00000000;Chrome;|com.google.Chrome" ~/Downloads/painted-wolf-code_v<version>_darwin-aarch64.dmg
```

4. Open it from **Finder** (not the terminal) and drag to Applications.

#### First-run golden path

1. Launch from Applications; Gatekeeper allows it without a right-click override.
2. The onboarding gate appears and stays until a provider and default model are set.
3. Add an API key, attach a project folder, send one chat turn, and see a real result in the transcript.
4. The sidecar is healthy (`GET /health`) and the app quits without a crash.
5. **Readiness is clean or explained.** `GET /v1/preflight` returns `overall: ok`, or every non-ok probe is one the tester deliberately caused. A clean Mac without a host git install is the *expected* first-run environment — the golden path **passes** when the bundled engine is present (or the app surfaces `GIT_ENGINE_UNAVAILABLE` if it is not), and **fails** if the app is silent about a missing engine.

### Tag gate

Select a release source explicitly when main is moving:

```bash
gh workflow run qualification.yml --ref main -f source-sha=<full-main-commit-sha>
```

Qualification runs only on dispatch. The request remains queued until the shared
executor can run it. Its completed `qualification-source-<attempt>` artifact binds
the selected source to the controller and workflow attempt; publication checks
that evidence before accepting the source. A failed or canceled request supplies
no qualification. Source selection does not publish or tag a release.

The selected source and controller must have identical `.github/`, `scripts/`,
`task`, and `Taskfile.yml` content. Admission refuses incompatible tooling before
any candidate checks start. Select a newer main commit when those interfaces
change; qualification never combines an old script API with a new workflow.

Receipts expire after 90 days; requalify expired candidates within the tooling
compatibility rule. The daily nightly covers main's complete verification signal;
release admission requires the explicit exact-source Qualification receipt.

Historical dispatch lookup searches that retention window and filters the source
SHA in the run title before downloading and verifying the receipt.

Both preview and stable publication run the controller's compatibility check
against the newest published stable release confirmed by the signed updater feed or GitHub mirror. The controller pins that
release's commit once and uses it for catalog and OpenAPI comparisons. An
unpublished tag or a preview cannot replace the baseline. Missing or inconsistent
evidence fails closed; there is no additional approval record to maintain.

Every release tag clears the same gate:

1. `VERSION`, `RELEASE_BUILD`, their generated Den/native projections, and a
   non-empty changelog entry agree. OpenAPI describes the wire contract and is
   independent of product release cadence.
2. The committed schema version lock matches the host's `SchemaVersion`. Product
   SemVer and SQLite `user_version` stay independent.
3. `./task upgrade:corpus:prepare` has produced the versioned fixture and both corpus
   boot modes pass.
4. `./task release:preflight -- --static`, `./task release:preflight -- --require-corpus` and passing CI checks (`check`, `e2e`) on the exact,
   clean source commit that landed on `main`.
5. Automated CI build, code-signing, notarization, and `bundle:verify` pass during the release run, and `bundle:smoke` passes on a real Mac.
6. The [desktop self-upgrade gate](#desktop-self-upgrade-release-gate) completes before publication, using the exact signed candidate and supported automatic-updater sources. Its receipt distinguishes tested paths from excluded or inapplicable sources.
7. The updater public key is real, the private key is available to Actions, and
   both closed channel endpoints match the egress inventory.
8. Tag the selected fully qualified commit that landed on `main`. Main may advance
   afterward; unlanded source or qualification for another commit is refused.
   To publish an existing historical tag, dispatch the release workflow from
   `main` with that exact `release_tag`. Keep published tags immutable.

### Coordinator benchmark

Coordinator benchmarks run only when explicitly selected, independently of application
publication. `BENCHMARK=prepare` builds and validates a selected application tag without
credentials; `BENCHMARK=run -- --prepared DIR --allow-live` executes against those
retained artifacts. `--cadence major-minor` is an optional filter. `--mode release`
selects the full measurement protocol; `--tier` and `--cases` narrow diagnostics.
Target selection, repair, grading, and sampling: [Coordinator benchmark](coordinator-benchmark.md).

Native pacman candidate packaging uses the shared sealed payload and matching native
CPU. `packaging/linux/arch/substrates.json` pins the official Arch image and the
Arch Linux ARM root filesystem. The ARM archive is authenticated by the pinned
[Arch Linux ARM build key](https://archlinuxarm.org/about/package-signing) before
container import; its SHA-256 is fixed independently of the mutable download URL.
An upstream rootfs replacement fails until the reviewed pin is updated. A container
package build establishes package construction only; installed Arch/Artix desktop
and service qualification remains separate.

Native package rehearsals are declared verification targets, each admitted under
its own lock rather than through `release:live-test`.
`./task release:rehearse:rpm-metadata -- [--receipt PATH] [--container]` builds and
lints production RPM metadata around a tiny nonapplication payload with rpmlint
2.5.0, and requires a misspelled summary to fail.
`./task release:rehearse:deb-metadata -- [--receipt PATH] [--container]` builds the
production control file, conffiles and maintainer scripts around the same payload,
lints it with lintian, and requires an unmarked `/etc` file to fail. A ready pull
request runs both when it changes `packaging/`, `scripts/linux_release/` or the
package assembler.
`./task release:live-test -- --assembly --receipt PATH` checks that no workflow sets
an environment name the runner overwrites, holds a tiny updater archive to the
client's download and expansion limits, and runs the release's aggregate script on
one tiny signed result per public platform: manifest assembly and validation, the
public artifact set and both casks, with every updater signature verified against
a disposable key. Each check also requires its seeded fault to be refused: a
`RUNNER_NAME` step variable, an archive over the download limit, and a signature
bound to another version.
`./task release:live-test -- --macos --app PATH --dmg PATH --public-key KEY --receipt PATH`
takes an unsigned `den:bundle` build whose updater archive was signed with a
disposable key, checks the archive's limits and signature, then renders the preview
cask for its disk image, installs it from a local tap and origin, and uninstalls it.
It runs only on a disposable hosted runner.
Nightly runs both, the two metadata rehearsals, `linux-signing`,
`native-repositories` and `pacman-repositories` through the reusable
`release-rehearsal.yml`; no job in it holds a credential.
`./task release:rehearse:pacman-construction -- --receipt PATH` builds and admits a
sealed tiny fixture with native makepkg in the pinned substrate.
`./task release:rehearse:package-probe -- --tree DIR` runs the extracted-package
engine diagnostic under the host's unchanged userns policy. Only an owned guest's
root-owned marker and exact `--lease` admit an owned transient AppArmor userns
profile; runner environment variables never do. The probe removes the exact
profile it loaded and fails if the global userns restriction changes.

### Upgrade source evidence

The release controller authenticates prior channel pointers with the retained feed
keys before selecting an upgrade source. `release_control.py snapshot` retains
those exact pointer and signature bytes alongside `plan.json`. Its matrix keeps
stable and preview preferences distinct, includes stable users opting into preview,
and follows each retained trust bridge before offering the candidate. Withdrawn
releases remain source installations; a withdrawn bridge cannot advance trust.
Missing or invalid signatures fail selection rather than silently reducing coverage.

The 1.0.0 and 1.0.1 clients use the Tauri updater plugin and require an explicit
install action. Their exclusions identify `tauri-plugin-v1`; automatic cases name
`native-v2` and support automatic preparation and startup activation. Each case
records the source archive's signing generation separately from the installed
app's embedded trust generation. These are
released protocol boundaries, not runtime guesses from logs or file presence.

Desktop rehearsal covers the automatic updater in the 1.0.2 line onward. Manual
clients are recorded under `excluded_sources` with `requires_manual_installation`;
they retain sidecar/store coverage through `upgrade:rehearse`. A desktop result
with no automatic source records `no_automatic_upgrade_source`, never a pass.

### Desktop self-upgrade release gate

The release workflow rehearses automatic updates for direct-download macOS
installations shipped in the 1.0.2 line and later. The existing sidecar/store
rehearsal continues to cover earlier manual clients. A protected preparation job authenticates and freezes prior feeds,
verifies prior archives and the exact candidate archive, and signs channel-bound
candidate pointers. Retained bridge pointers and their signatures are served
byte for byte from the authenticated source snapshot. Only public keys, signed
pointers, archives, and corpus data reach the desktop runner; artifact-signing credentials stay in the build job and
feed-signing credentials stay in preparation. Once the runner is admitted, every rehearsal child,
the candidate executable included, receives only the variables named in
[`scripts/linux_release/build_environment.py`](../scripts/linux_release/build_environment.py).

After 1.0.2 ships, its immutable release manifest remains a permanent automatic
updater baseline alongside the active stable and preview sources. This covers
installations that skip releases even after both mutable pointers advance.
Archived baseline metadata records `artifact_signature_required` until preparation
verifies its exact version-bound archive signature against the retained public
key. Executable fixtures require `artifact_signature_verified`; metadata alone
cannot authorize a baseline app. Every skipped trust generation follows its
registered channel bridge before reaching the candidate.

Each source/channel case uses a fresh GitHub-hosted arm64 macOS runner with an
absent product store and its actual account home. Cases run serially, isolating
Keychain state as well as files while keeping the declared runner footprint.
It refuses local and self-hosted execution.
This makes the updater's normal LaunchServices relaunch use the same installation
and data root without changing the shipped binary or adding runtime overrides.
The runner launch environment sets `LYCAON_LLM_MOCK=1` across helper relaunches
and restores its previous value during cleanup. A temporary CA, trusted only on
that runner, and an owned `/etc/hosts` entry direct
`downloads.paintedwolf.dev` to a local HTTPS fixture. The fixture serves exact
allowlisted paths and retains request evidence. Cleanup removes its certificate
and hosts entry and stops its captured server process; cleanup failures fail the
gate. Cancellation records an interrupted result and attempts the same cleanup.

`./task upgrade:rehearse -- --bundle --case <id> --fixtures <directory> --evidence <directory>`
uses the prepared artifact without rebuilding the candidate. The protected job
prepares it through the same target with `--prepare-bundle --manifest PATH
--archives DIR --source DIR --output DIR`. Each case installs
an unmodified prior app in writable scratch space, materializes its exact corpus,
and enables automatic updates with rollout bucket zero. After automatic staging,
it terminates the staged source process and stops its captured engine, then
launches that installation again to exercise startup activation. The installed
bundle must remain unchanged until that launch. A source through 1.0.2 commits the
update and exits on that launch, because its helper runs outside the signed bundle;
the case waits for the committed journal and the app's exit and launches once more,
which is how those installations activate. A launch first forgets a daemon record
whose process has exited, so observation never reports an engine the case stopped.
The shipped helper performs activation and relaunch. Assertions require the
prepared bundle's inode at the installation path, matching executable and release
identities, healthy engine/schema, startup confirmation, old-bundle removal,
retained corpus semantics, and another healthy restart. Finally the candidate's
executable runs `--apply-update` with an unknown transaction inside the installed
bundle and must refuse it with status 1: helper mode executes there, where a
killed out-of-bundle copy would end by signal. Preview promotion keeps
the preview preference; retained generations advance through their bridge feeds.

Nightly runs the same cases from `--prepare-bundle --published --source DIR
--output DIR`. The newest channel pointer is the candidate, and the newest older
corpus with a retained release manifest is the source. Every pointer is the one
the channel already serves, so preparation signs nothing and refuses feed
credentials. Both apps trust only their compiled-in keys, so the run shows that
the harness and the published releases work and nothing about the current source;
its job summary says so. The current source's updater is covered by the
updater's negative-path tests, and the shipped release accepting a candidate only
by this release gate.

Upgrade fixtures and desktop evidence are retained for 14 days with attempt-specific
artifact names. A retried desktop job consumes the successful preparation job's
original artifact; retries preserve earlier diagnostics. Failed or cancelled
preparation retains its public source pointers and candidate manifest separately.
The receipt binds the selected source SHA, candidate version, fixture inventory,
per-case transitions, and exclusions. Failed cases retain native records and
engine diagnostics without API tokens. An empty automatic-source matrix records
`not_applicable` and its reason; it does not claim a tested upgrade. Publication
and activation depend on successful completion of the desktop gate. PR tests
exercise preparation failures, TLS routing, runner admission, and receipt rules;
only the protected signed release run qualifies a real old-to-new app upgrade.
