# Release

How a source commit becomes a signed, published release on macOS and Linux, and
why each step holds. The job graph is
[`.github/workflows/release.yml`](../../.github/workflows/release.yml); the
platform catalog is [`packaging/release-platforms.json`](../../packaging/release-platforms.json).
Update discovery and installation are in [Updates](updates.md).

**See also:** [Dev tasks](../dev-tasks.md) · [Test strategy](../test-strategy.md#release-verification) · [Compatibility](../compatibility.md) · [Secrets](../secrets.md)

---

## Versions

Repo-root [`VERSION`](../../VERSION) holds the product SemVer without a `v`,
for example `1.1.0` or `1.1.0-rc1`. A prerelease is a Preview release; anything
else is Stable. A release tag is `v` plus that exact value.
[`RELEASE_BUILD`](../../RELEASE_BUILD) is a positive build number that grows with
every distributed build.

[`scripts/release-metadata.py`](../../scripts/release-metadata.py) is the only
projection from those two values into native versions. The app, the update feed
and every updater signature carry the full product version. The macOS bundle
carries the native core version and the build number; deb and rpm sort a
prerelease before its release with a tilde (`1.1.0~rc1`); pacman maps supported
prerelease labels to `<core>pre.<label>` and uses `RELEASE_BUILD` as `pkgrel`.
A label a family cannot order correctly fails construction, because a wrong
native order would offer a downgrade as an upgrade. Artifact verification reads
each version back from the signed file.

To cut a candidate, for example `1.1.0-rc1` → `1.1.0-rc2`:

1. Set `VERSION` to `1.1.0-rc2` and increment `RELEASE_BUILD`.
2. Run `bash scripts/sync-den-versions.sh`.
3. Move the notes under `## [1.1.0-rc2]` in [`CHANGELOG.md`](../../CHANGELOG.md) and commit.
4. Qualify the commit once it lands on `main` ([tag gate](#tag-gate)), then tag
   it `v1.1.0-rc2` and push the tag.

**Release notes have one source.** `CHANGELOG.md` feeds the updater manifest's
notes, Den's What's New card and the website changelog. Publication fails when
the tagged version has no non-empty section. No second copy is committed.

**Third-party notices are generated** by `./task licenses:notices`, which fails
on an unknown license; the artifact audit requires the file in every build.

## Trust model

A release is a chain of checks in which each step accepts only what the
previous step proved, so no credential is ever exposed to unverified bytes.

- **The tag names the source.** It must equal `v` + `VERSION` on a commit that
  landed on `main`. Publishing an existing tag uses the current controller on
  `main` with `release_tag`, pinned to the tag's commit; tags stay immutable.
- **Only qualified source ships.** `classify` requires the exact-source
  Qualification record for that commit and tree ([tag gate](#tag-gate)). Nightly
  and merge-queue results never grant publication.
- **Artifacts are built once, without secrets.** Release preparation builds the
  unsigned artifacts; signing jobs refuse any artifact whose source or digest
  differs from the preparation receipt Qualification checked. A signing rerun
  repeats only signing.
- **Credentials are split by role.** The `release-signing` environment holds
  the updater artifact key, the Linux package key and the Developer ID identity,
  and never publishes. The `release-publication` environment holds the feed key,
  the Nix cache key and storage credentials, and never builds. `release-secrets-check` runs first in every
  release: it signs probes with each key, verifies them against the committed
  public keys and queries the notary service, so a missing secret stops the run
  before any build.
- **Compatibility is against what users have.** Preview and Stable both run the
  compatibility check against the newest published Stable release confirmed by
  the signed feed. An unpublished tag or a preview cannot become the baseline.
- **Publication is ordered and immutable.** Package bytes are deposited and
  verified on the public domain first; then native repositories activate, the
  Nix cache publishes, and the signed distribution document
  (`distribution.v1.json`) is built from the bytes and effects actually observed
  in this run. Only after that may the website, Homebrew casks, update pointers
  and the trailing GitHub mirror advance. A consumer therefore never points at
  bytes that are not already public and verified.
- **One channel plan.** A read-only step selects one monotonic channel plan
  before signing: Stable also advances Preview unless a newer Preview exists; a
  Preview release touches only Preview. Every repository, setup package, cask,
  website update and feed consumes that plan and refuses changed controls.

Publications go to `downloads.paintedwolf.dev`. Only platforms marked
`publication: public` enter a release: Apple silicon macOS (disk image and
updater archive) and Linux x86_64 and aarch64 (deb, rpm and pacman packages,
plus Nix closures). Windows is not planned.

## Release preparation

[`release-prepare.yml`](../../.github/workflows/release-prepare.yml) builds
every unsigned artifact of one source commit: deb, rpm and pacman packages for
both architectures, the Nix closures, and the macOS app compiled before signing.
Each artifact carries a stamp with its source commit, tree and a digest over
every file; `python3 -m scripts.release_preparation verify` refuses an artifact
whose stamp names another source or whose bytes changed.

A call reuses a retained receipt for the same commit and tree, but only from a
trusted run on `main`; pull request runs and branch dispatches never vouch for
artifacts. A publishing release reuses the run its Qualification checked or
stops; it never builds a replacement. Candidate packages from
[`linux-candidates.yml`](../../.github/workflows/linux-candidates.yml) grant no
installed or publication authority.

## Tag gate

Qualification is dispatched for an exact commit on `main`
(`gh workflow run qualification.yml --ref main -f source-sha=<sha>`). It runs the
nightly lane set on that source, unless a green full nightly already ran on it,
plus the static release checks and release preparation, and retains a receipt
that binds the source to the controller. The source and controller must have
identical `.github/`, `scripts/`, `task` and `Taskfile.yml`, so a qualification
never mixes an old script interface with a new workflow.

Every release tag clears the same gate:

1. `VERSION`, `RELEASE_BUILD`, their Den and native projections and a non-empty
   changelog section agree (`./task release:preflight -- --static`).
2. The schema version lock matches the host's `SchemaVersion`. Product SemVer
   and the SQLite `user_version` stay independent.
3. The candidate's upgrade fixture is committed and both corpus boot modes pass
   (`./task release:preflight -- --require-corpus`; see
   [upgrade fixtures](updates.md#upgrade-fixtures)).
4. Exact-source Qualification passed on the commit that landed on `main`.
5. The release run builds, signs, notarizes and audits every artifact
   (`bundle:verify` on macOS; package, payload and ABI audits on Linux).
6. The [desktop self-upgrade gate](#desktop-self-upgrade-release-gate) passes on
   the signed candidate before publication.

## Local models

Local model weights are not in the normal installers; each size (Small, Medium,
Large) is a signed bundle published on its own, once that size passes its own
go/no-go, so a failing size never holds back the others. After a bundle's
immutable objects are published, `scripts/generation/publish_bundle.py --print-pin`
emits its pin, which is added to
[`release-pins.json`](../../lycaon/internal/llm/providers/nativegen/release-pins.json);
the app offers only pinned sizes and checks the pinned digest, then the
signature, before loading. Staging supplies the matching public authority
through `BIALY_GENERATION_AUTHORITY`. The offline installer carries one
authenticated size, selected at staging. Sizes without a pin stay available
for hardware assessment and signed offline import.

## Halts and recovery

A halt stops new installs and stops clients from discovering the bad version; it
never downgrades an installed client. The protected `release-halt` workflow
takes the channel, signing generation, bad version and last-good version, with
`dry_run` on by default. One halt plan selects the last-good version for every
channel that actually offered the bad release. Each effect (feed pointers, the
negative release ledger, native repositories, the Nix cache, website, casks and
mirror) prepares `withdraw` or `keep` from its published state, and all of them
must be admitted before any is applied, so a refusal leaves everything
unchanged. The retained `halt-effects.json` names every action or refusal.

Recovery is fix-forward: build from the last-good source plus any repair, at a
version higher than the bad release, recorded with `./task release:recovery:prepare`
in `.release/recovery.json`, and release normally. Versions stay monotonic,
current data stays compatible, and the updater's trust model is unchanged.

## Signing keys

- **Updater keys.** Each key generation has two minisign pairs. The artifact key
  signs release archives at build time; the feed key signs channel pointers at
  publication and never signs code, so a stolen feed key can only point clients
  at artifacts the artifact key already signed. Both public keys per generation
  live in [`packaging/update-keys.json`](../../packaging/update-keys.json), which
  the client embeds; `release:preflight` refuses a generation whose two keys are
  equal.
- **Signatures bind the product version.** Every trusted comment names the file
  and the full product version. The bundle build re-signs updater archives with
  the prerelease version, since native tooling drops it, and staging, manifest
  assembly and pointer publication all refuse a signature for another version.
- **Rotation uses bridges.** The next generation is appended to the registry; a
  bridge release, signed with the old key, embeds the successor's keys and is
  newer than both old channel pointers. Old feeds stay at that bridge and are
  retained indefinitely, so a client that skipped releases follows each bridge
  in turn. An old feed never points at bytes signed only by a successor. A
  compromised trust anchor needs manual reinstallation; rotation does not repair
  it. Withdrawing a bridge takes a reviewed `./task release:halt -- --plan PATH`
  covering every affected feed.
- **Linux package key.** One OpenPGP key, selected by full fingerprint in
  [`packaging/linux/signing/keys.json`](../../packaging/linux/signing/keys.json),
  signs RPMs and repository metadata. It is distinct from updater and Nix cache
  trust. Signing imports only the selected public key into a private keyring and
  replaces a destination only after verifying the result.
- **Nix cache key.** A dedicated key whose public half is committed in
  [`nix-cache-trust.json`](../../packaging/linux/nix-cache-trust.json). Updater
  and package keys are not Nix keys.

## Linux packages

**The package is the installation identity.** deb, rpm and pacman packages are
built from one sealed application tree by
[`scripts/linux-package-assemble.py`](../../scripts/linux-package-assemble.py),
using each distribution's own tools; staging compares the extracted trees file
by file. The app lives under `/opt/painted-wolf-code`, with package-owned `pw`
and `pw-logs` entry points in `/usr/bin` and one desktop entry named by the
bundle identifier, so a second launch activates the running instance. The shell
treats its location under that root as a package installation. A signed
[manifest](../../packaging/linux/manifest/manifest.schema.json) records every
executable's hash and size.

**Protected launch generations.** The desktop entry runs a setuid-root bootstrap
outside the payload ([protected Linux launch](../security.md#protected-linux-launch)).
Package transactions own immutable generations of the payload: the install
scriptlet verifies the staged payload against its manifest, copies it to a new
generation, resolves the WebKitGTK helpers and library roots allowed for that
family and CPU from [`protected-launch.json`](../../packaging/linux/protected-launch.json),
and writes the policy selecting it. A failure writes no policy, so nothing
launches unprotected. A running app keeps its generation until it exits.

**Distribution dependencies, measured floor.** GTK, WebKitGTK, libsoup and the C
library come from the distribution, never the package, so security updates reach
them. The floor in `lycaon/internal/platformfloor/linux_floor.txt` is enforced
by package dependencies and by an ABI audit that reads every ELF's dynamic
tables and refuses imported symbol versions above it. The audit is an admission
limit, not a claim that every distribution was qualified.

**Maintainer scripts stay small.** They enable the vault identity socket,
refresh desktop caches, load the AppArmor profile where shipped, and on removal
stop the unit. They never touch user files or add repositories. No SELinux
module ships: the app is an ordinary user program, the vault identity service
runs under a systemd dynamic user, and installed qualification keeps an
enforcing Fedora run so a future denial fails a release instead of reaching
users.

**Repositories are opt-in.** Signed apt, dnf and pacman repository generations
exist per channel and architecture. A signed `painted-wolf-code-repo` setup
package installs one channel's repository definition and public key and nothing
else; installing the app never adds a repository or trust. Each offered
generation has a signed empty generation prepared before activation, so a halt
can always withdraw. Immutable objects (packages, generations, by-hash indexes)
are cached; channel metadata is served `no-store` with no negative caching, and
signatures publish before the metadata they sign. Restoring an older apt
generation signs a fresh `Release` dated after the halted one, because apt keeps
an index cached from a later `Release`. Publishers across hosts are serialized
by the protected workflow, and an interrupted activation permits only an exact
retry.

## Nix installations

The flake and NixOS module are versioned in this repository. It exposes
`packages.<system>.default` for `x86_64-linux` and `aarch64-linux` and
`nixosModules.default`; consumers pin an exact release source commit, including
its `flake.lock`, and [`default.nix`](../../default.nix) serves configurations
without flakes. The package version comes from the same `VERSION`.

- **A pin is not custody.** A hash detects a changed input; it does not
  identify a publisher or authorize unattended vault access. Credential custody
  comes only from the NixOS module's service, which accepts the generations an
  administrator selected ([credential vault](../secrets.md#credential-vault)).
- **The owner stays in charge.** A NixOS system, Home Manager, a user profile or
  a temporary build owns the installation. The app cannot tell which, so its
  update check reports the upstream release only and leaves source availability
  `not_checked`. No check changes a profile, a lock file, the store or a running
  generation.
- **The binary cache is optional and explicit.** An administrator adds the cache
  and its dedicated key to `extra-substituters` and
  `extra-trusted-public-keys`; a source build always remains available.
  Publication uploads NARs before metadata, verifies the public URLs, and writes
  an availability record last. Withdrawal removes only availability records;
  NARs and existing pins are retained, so withdrawal never breaks an installed
  closure. The publication lock never expires on its own: after a crash, the
  protected controller authorizes recovery of the exact recorded operation.
- **Rollback is not data recovery.** A generation rollback changes files, not the
  database; a newer schema is refused without mutation and restored from a
  recovery snapshot ([compatibility](../compatibility.md#main-store-durable-db)).
- **Platform integration.** Outside NixOS the launchers use the closure's Mesa
  drivers, since host drivers would be foreign modules. Where unprivileged user
  namespaces are restricted, each generation ships an AppArmor grant for its
  exact `pw`, which an administrator loads.

## Release rehearsals

Nightly runs the release scripts on tiny payloads signed with disposable keys,
and each rehearsal must also see a seeded fault refused. Credentialed
rehearsals (`./task release:live-test`, the `release-system-live-test`
workflow) use an isolated storage prefix and remove only what they recorded.
`./task --summary <target>` gives each `release:rehearse:*` target's inputs. A
dry run is the release workflow dispatched with an empty `release_tag`: it
builds, signs and notarizes every public platform without publishing.

## Clean-Mac validation

A LaunchServices launch with the real Keychain path needs a logged-in GUI
session, so it is checked by hand on a Mac that never ran a development build:
download the disk image, run `./task bundle:verify` on it, set the quarantine
attribute if no browser downloaded it, open it from Finder, and run
`./task bundle:smoke`. Then the first-run path must hold: Gatekeeper allows the
app, onboarding stays until a provider and model are set, one chat turn gives a
real result, the engine is healthy, and `GET /v1/preflight` is clean or explains
every probe the tester caused. `lycaon-den/e2e/first-run-golden-path.spec.ts`
automates the in-app part.

## Desktop self-upgrade release gate

Before publication, the release rehearses real automatic updates from installed
direct-download releases to the signed candidate. Sources come from the
authenticated prior feeds, every retained trust bridge, and each Stable, Preview
and Stable-opted-into-Preview preference; a missing or invalid signature fails
selection rather than reducing coverage. Releases whose updater requires a
manual install action are recorded as excluded and keep store coverage through
`upgrade:rehearse`; a matrix with no automatic source records
`not_applicable`, never a pass.

A protected job freezes the prior feeds and signs candidate pointers; only
public keys, signed pointers, archives and corpus data reach the desktop
runners. Each case runs on a fresh hosted macOS runner, routes the download host
to a local HTTPS fixture trusted only on that runner, installs the unmodified
prior app with its corpus, and lets the shipped updater stage, activate on
launch and relaunch. It then requires the prepared bundle at the installation
path, matching identities, a healthy engine and schema, retained corpus
semantics and another healthy restart. Publication waits for this gate. The
nightly runs the same cases between already-published releases; that shows the
harness works and says nothing about the current source.
