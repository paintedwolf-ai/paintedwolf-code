# Dependencies

When the Go module may take a third-party library, the constraints that ride on particular ones, and why the engines the app runs are bundled rather than found on the host. Pins, update policy and bump runbooks live in [`dependencies/`](../dependencies/README.md); the generated [dependency inventory](operations/dependency-inventory.md) shows what is behind upstream.

**See also:** [Licensing](licensing.md) · [Security](security.md) · [Dependency inventory](operations/dependency-inventory.md) · [Docs map](README.md)

## Constrained dependencies

These carry a rule beyond "we use it":

| Package | Constraint |
|---------|------------|
| [`github.com/getkin/kin-openapi`](https://github.com/getkin/kin-openapi) | **Test-only.** Imported from `lycaon/test/`, never `internal/`. Production handlers do not validate against OpenAPI at run time |
| `modernc.org/sqlite` | The one SQL driver: pure Go, FTS5 built in, no CGO. Built from the patched copy in `third_party/sqlite`, which adds the statement checks and work limits that [chat databases](chat-databases.md) need; upgrades reapply [the patch](../third_party/README.md#sqlite-driver). The main store's schema source is `schema.sql` ([SQL persistence](sql-persistence.md)) |
| `github.com/tiktoken-go/tokenizer` | Embedded vocabularies behind `internal/tokenest`; no network or Python at run time. Only declared model encodings use these counts; unknown models use the labeled estimate |
| [sqlc](https://sqlc.dev) | Codegen CLI, not a runtime dependency. Typed queries from `schema.sql` plus hand-written `.sql`; no ORM |
| [`github.com/flosch/pongo2/v6`](https://github.com/flosch/pongo2) | The one template engine. `internal/pongoplain` defines the bounded dialect; `internal/prompts` composes includes and layers |
| [`github.com/junegunn/fzf`](https://github.com/junegunn/fzf) | Vendored v0.73.1 runtime subset in [`third_party/fzf/`](../third_party/fzf/) (`fzf.patch`). Per-invocation isolated scoring, field transforms, and option parsing behind host-owned streams and spill accounting; no ambient env, TTY, or file I/O. Uses `github.com/rivo/uniseg` v0.4.7 for Unicode width/segmentation and, on Windows, `github.com/gdamore/tcell/v2` v2.9.0 / `github.com/gdamore/encoding` v1.0.1 |
| [`filippo.io/age`](https://pkg.go.dev/filippo.io/age) · [`github.com/keybase/go-keychain`](https://github.com/keybase/go-keychain) | Age-encrypted credential vaults in `internal/credentialstore`. The macOS keychain and the Linux `pw-vault-identity` service hold only the device-local vault identity |
| [`@tanstack/virtual-core`](https://tanstack.com/virtual/latest) | Transcript windowing with measured variable rows, pinned in [`lycaon-den/package.json`](../lycaon-den/package.json) and adapted directly in [`element-virtualizer.ts`](../lycaon-den/src/layout/element-virtualizer.ts). The transcript motion controller owns tail anchoring |

## Review checklist (new dependency)

1. Does it replace more than about 50 lines of subtle infrastructure code?
2. Is it maintained and widely used in its ecosystem?
3. Can it be wrapped behind an existing interface (`Provider`, `OutputParser`, …)?
4. Does it increase attack surface for the local engine (network parsers, eval engines)?
5. **Is something in the tree already doing this job?** There is one expression engine, one template engine, one SQL driver, one registry generic, one in-process event bus and one token estimator. Extend the existing one or replace it outright; never run two.

If (4) is yes and (1) is no, hand-roll it.

## Bundled engines: bundled or absent, never `PATH`

Git, the Linux OCR engine, the headless browser and the decision engine share one rule: the app runs a **pinned, verified** binary it ships or provisions, and if that binary is missing it reports the engine unavailable in preflight. It never falls back to a copy the person installed. Three reasons:

- **Confinement.** Every engine runs through the host's process seam with a confinement profile and a reduced environment. A host binary may relaunch itself outside the handle the host holds (a macOS app bundle does), so it could be neither confined nor stopped.
- **Reproducibility.** A pinned build gives the same results on every machine; an installed one varies by version, configuration and plugins.
- **Supply chain.** Each pin carries a digest. A fetch or stage that does not match fails and deletes what it downloaded; a present but altered payload is refused, not skipped.

Each engine resolves in a fixed order: a test-only override, then the engine root the launcher provides, then a managed cache where one exists. Test binaries opt in to the checkout's staged tree from a `TestMain`, and tests that need an engine skip only when it is truly absent; a `*_REQUIRED=1` variable turns that skip into a failure, so a CI job that provisioned an engine cannot pass while covering nothing. Bump steps for each engine are in [`dependencies/runbooks.md`](../dependencies/runbooks.md).

### Bundled git toolchain

The app ships pinned `git`, `git-lfs` and a slim `libexec/git-core/`: from [dugite-native](https://github.com/desktop/dugite-native) on macOS and from [paintedwolf-git](https://github.com/paintedwolf-ai/paintedwolf-git) on Linux, which links curl, OpenSSL and zlib statically and publishes its source archive with each release. The pin is `lycaon/config/gitengine/pin.yaml`; `./task gitengine:fetch` fetches, verifies and prunes it into the engine root. The extracted tree is never committed.

- The host always runs `bin/git <subcommand>` with `GIT_EXEC_PATH` set, so the multi-call aliases and server-side helpers are pruned.
- The Linux build carries no CA bundle, so the host points Git at the first readable system bundle in Go's own search order; a network call with none readable fails explicitly.
- On macOS every Mach-O in the tree is signed, not only `bin/git`, because Git runs its own helpers and notarization rejects any unsigned nested binary.

### Bundled OCR engine

On Linux, the visual screen reads image text with a static Tesseract build and pinned trained data ([`pin.yaml`](../lycaon/config/runtime/ocrengine/pin.yaml)). macOS uses Apple Vision in-process and bundles nothing. The [producer repository](https://github.com/paintedwolf-ai/paintedwolf-tesseract) owns the build and publishes attested releases; this repository never compiles the engine.

The host decodes the image itself and hands the engine a plain grayscale raster on stdin, so the C side parses no image formats. Each image runs in its own process with a private scratch directory as its only write root, no network, a deadline and an output cap. `pw diagnostics ocr-engine` reads a rendered fixture and fails unless the words come back.

### Managed headless browser

Visual tools run a pinned `chrome-headless-shell` from Chrome for Testing ([`chrome_pin.go`](../lycaon/internal/browserengine/chrome_pin.go)). [`browserengine`](../lycaon/internal/browserengine) resolves and provisions it; [`browser`](../lycaon/internal/browser) launches and pools it. Every source must be a complete tree with its resources beside the executable, so an override can name another hermetic tree but never an installed browser's launcher.

Killing the browser is enough to stop its renderer, GPU and network children, so it stays in the launching process group, and the engine's process reaper covers a killed engine on platforms without a parent-death signal.

### Decision model

Bialy is the local decision engine ([Decision engine](decision-engine.md)). It runs a frozen [Laya](https://huggingface.co/convaiinnovations/laya-multilingual) backbone (Convai Innovations, Apache-2.0) with three heads we train: **turn-load**, **unit-rank** and **code-rank**. The heads and their thresholds are one policy, identified by [`decision-release.json`](../lycaon/config/packs/painted-wolf/platform/host/decision-release.json); it ships whole or not at all, and staging refuses a head with a wrong digest or one trained over another backbone.

Every installer ships the `bialy` engine, the Laya checkpoint and the heads; nothing is downloaded for them. On macOS the engine runs on MLX; on Linux it runs on a Vulkan GPU through [Burn](https://github.com/tracel-ai/burn), which compiles its kernels on the device, so nothing GPU-specific ships. If no device is fast enough, or the engine is missing or faults, the readiness card says so and every decision falls back: every permitted tool is offered, skills are listed by name, nothing is pre-read and rankings keep their lexical order. Guidance is never affected.

### Local models

Local models are separate from the decision engine. They come in up to three sizes, Small, Medium and Large, built on Gemma 4 E4B, Gemma 4 12B and Meta Muse Glimmer 30B. Installers carry no model weights. A model downloads only when the person chooses it, from Painted Wolf's download host, as a signed bundle; the app checks the pinned digest and then the signature before loading it, and keeps one model on disk at a time. macOS runs them with MLX on Apple silicon; Linux runs GGUF builds through llama.cpp on Vulkan.

## Licenses

| Artifact | License |
|----------|---------|
| **Painted Wolf Code application** | [Apache-2.0](../LICENSE); see [Licensing](licensing.md) |
| **Painted Wolf Code rules** | [CC-BY 4.0](licensing.md#painted-wolf-code-rules-cc-by-40) |
| **Third-party dependencies** | `./task licenses:notices` generates the notices from the dependency manifests and the bundled-binary catalog |
