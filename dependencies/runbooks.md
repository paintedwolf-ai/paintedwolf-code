### Update automation

`.github/dependabot.yml` is generated from the policy. Manifest sections sharing an ecosystem
and group coalesce into one monthly ecosystem block with the configured cooldown. Minor and
patch library updates share a group while major library updates remain individual PRs; GitHub
Actions updates group all semver levels together. Security updates remain independent of that
group and the version-update cooldown. A 0.x minor update can still be breaking and needs review.
A package's `updates` value becomes an
ignore rule: `hold` ignores every update, `no-major` ignores major releases, and `patch-only`
ignores major and minor releases. Ignore rules also suppress Dependabot security updates for
that package, so held packages rely on the vulnerability gates and the behind-upstream list.

Dependabot does not cover runtime version files, CLI tool pins in `scripts/`, the engine pins,
or vendored catalogs; the behind-upstream list covers them.

The `dependency inventory` workflow keeps this page current without manual steps. It
regenerates the page when dependency manifests, declared pin sources, or `dependencies/` change on main, re-queries
upstream versions every Monday, and commits only generated files. `./task check` verifies only
what people edit: that `dependencies/` still matches the manifests and that
`.github/dependabot.yml` is current. Dependabot PRs therefore pass without a regeneration
commit.

For a release review, run `./task codegen:dependency-inventory:upstream`, then
`./task codegen:dependency-inventory:check lint:vuln:fresh`. The inventory compares versions;
it does not establish vulnerability status or upgrade compatibility. The live vulnerability
gate covers Go only, not npm packages, Rust crates, or bundled engines. Review their upstream
advisories separately. Missing snapshot entries display `not refreshed` until the next
successful upstream refresh. After Go bumps, refresh the vendored database before closeout.

### Vulnerability triage (priority 1)

1. **Watch the nightly scan.** `nightly.yml` runs `./task lint:vuln:fresh` against the live
   database. It catches disclosures published since the pinned snapshot, for modules and the
   standard library alike; the offline `./task lint:vuln` gate covers everything up to the pin.
2. **Triage each disclosure.**
   * **Fixed upstream:** bump the module in `lycaon/go.mod`, or the `go` directive for the
     standard library. Re-vendor with `./task lint:vuln:vendor`, then verify with
     `./task lint:vuln`.
   * **Unreachable or no fix:** record the call-path analysis and a `reviewed` date in
     `lycaon/govulncheck-allowlist.yaml`, following the existing `docker/docker` entries.
3. **Respond to engine CVEs.**
   * **Git:** follow the [git toolchain bump](#git-toolchain-bump) with a fixed
     dugite-native and `paintedwolf-git` release.
   * **Chrome:** update the version and hashes in
     `lycaon/internal/browserengine/chrome_pin.go`. Provision with `./task browser:ensure`, then
     re-verify confinement with `./task test:seatbelt` and `./task test:confine:linux`.
   * **Opengrep:** cut a fork release, authenticate it with `./task scan:opengrep:select`, then
     run `./task test:scanners`.

### Routine maintenance (priority 2)

* **Low-friction bumps:** take Dependabot's grouped PRs, plus low-friction rows that Dependabot
  does not cover. Verify with `./task check-fast`.
* **Tooling bumps:** move `golangci-lint`, `deadcode`, `oasdiff`, `sqlc`, and `task` together
  with Go releases, and fix any new lint findings in the same change.

### Held and patched dependencies (priority 3)

* **`@codemirror/view` and `overlayscrollbars`:** held. When reviewing a candidate:
  1. Read the upstream changelog to see whether it fixes natively what the local patch covers.
  2. Rebase the patch onto the candidate version and update the `patchedDependencies` key.
  3. Run `./task den:test`. Then run `./task den:stage-engine` followed by
     `./task e2e:den:desktop` on macOS and `./task den:webkit:atspi` on Linux to catch scroll, layout, and accessibility regressions in WebKit.
* **`yjs` and `yrs`:** held. Bump both in one change and test end to end against the WASM
  core.
* **`gotreesitter`:** follow [`third_party/README.md`](../../third_party/README.md), and drop
  each patch that upstream has absorbed.
* **Charm v2, `ureq` 3, and TypeScript 7:** keep the current majors until the migration is
  scheduled as its own work.

### Engine bumps

#### Git toolchain bump

1. Edit `lycaon/config/gitengine/pin.yaml`: versions, URL or build, and the new SHA-256 per platform.
2. Run `./task gitengine:fetch` and confirm it exits zero. A hash mismatch deletes the download and fails.
3. Run the git parity suite against a reference git (`LYCAON_GIT_REFERENCE` set;
   `lycaon/test/integration/git_parity_test.go`). It covers large-file storage driven from a path
   containing a space, which is what every installed path looks like.
4. Commit the pin. Never commit the extracted `engine-root/gitengine/` tree.

For a CVE in git, git-lfs or a statically linked library, bump to a fixed dugite-native release and
a fixed `paintedwolf-git` release together.

#### OCR engine bump

1. Change the inputs in `paintedwolf-ai/paintedwolf-tesseract` and publish a release there.
2. Verify its attestation:
   `gh attestation verify release.json --repo paintedwolf-ai/paintedwolf-tesseract --signer-workflow paintedwolf-ai/paintedwolf-tesseract/.github/workflows/release.yml`.
3. Copy `engine_version`, `producer.tag`, `producer.commit` (its `source_commit`), the trained-data
   digests and each platform's archive URL, digest, size and executable digest from `release.json`
   into `lycaon/config/runtime/ocrengine/pin.yaml`.
4. On Linux, run `./task den:stage-engine -- --ocr-only`, then
   `LYCAON_OCR_REQUIRED=1 ./task test:digest -- ./internal/ocrengine/... ./internal/visualscreen/...`.

For a recognition-profile change, update the trained-data list in
`paintedwolf-ai/paintedwolf-tesseract`, publish a new release, update `recognition_languages` and
`trained_data` from its `release.json`, and repeat engine-required qualification on both
architectures.
