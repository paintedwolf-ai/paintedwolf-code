# Updates

How an installed app learns about a release, what it may install itself, and
which evidence qualifies an update before release. Implementation:
`lycaon-den/src-tauri/src/update_service/` and `linux_install/`. Publication and
keys are in [Release](release.md).

**See also:** [Release](release.md) · [Compatibility](../compatibility.md#device-configuration) · [Den](../den.md)

---

## Trust model

- **A signed pointer per channel and key generation.** Stable and Preview each
  have a pointer at `downloads.paintedwolf.dev`, signed at publication with that
  generation's feed key. The client checks the signature, the channel and
  generation bound into the signed file name, the announced version, and a
  timestamp newer than the last one it accepted before it reads any field, so a
  withdrawn or replaced pointer cannot be served back to a device that saw its
  successor. Signature verification is the trust boundary; there are no
  redirects.
- **Artifacts are bound to the version.** Every archive signature names the full
  product version, and the client refuses one that differs from the offer.
- **Every release leaves an immutable manifest.** Pointers move; the
  per-release manifest does not, so the release history stays verifiable.
- **The native shell owns installation.** Discovery, preferences, downloads,
  staging and activation run in the Rust shell. The WebView receives states and
  capabilities, and its commands name a release identity (version, channel,
  target, key generation, URL and signature), never a local path.
- **Staged rollout is operational, not security.** Automatic checks admit a new
  release to a growing share of devices as it ages, using a random bucket kept on
  the device and never sent. **Check now** bypasses the ramp, and an offer the
  person has seen never disappears behind it.
- **Background work asks for nothing.** It never requests extra privileges, and
  a failed installation blocks automatic retries of that release until an
  explicit retry or a different release, so a bad update cannot loop at startup.

## Install sources

Who owns the installation decides what the app does, and that fact is recorded
at install time rather than guessed:

- **Direct download on macOS** downloads and verifies automatically and installs
  at quit or startup; an explicit restart installs sooner.
- **Homebrew** casks (`painted-wolf-code` and `painted-wolf-code@preview`) write
  a device receipt with the initial channel. The app only notifies and names
  the `brew upgrade` command.
- **Linux packages** (apt, dnf, pacman) are check-only. Settings shows the owning
  package, its version and the channel, and whether the configured package source
  offers the new release. Download and restart requests return the structured
  `package_managed` refusal, and nothing under the install root is written.
- **Nix** installations report the upstream release only; the owner and pin are
  unknown to the app ([Nix installations](release.md#nix-installations)).
- **Unpackaged Linux builds** report `unpackaged` and offer nothing.

Linux source checks first re-read the package database owner of the executable
the process started from; a changed or ambiguous owner stops any claim. They
then use read-only cache queries (python-apt policy, DNF cache-only check,
pacman print-only upgrade) under one deadline. A failed query replaces earlier
facts, and holds, missing packages, untrusted origins and wrong architectures
each have a structured outcome. None of them becomes an upgrade command, and
cached results establish neither remote freshness nor a successful install.

## macOS activation

The adapter prepares a complete app beside the installation and swaps it in
with one atomic directory exchange. The helper is the signed executable inside
the installed bundle, run in a native-only `--apply-update` mode with no WebView
or engine. A committed journal and an exclusive installation lease are
required; ordinary launches share the lease, and the helper waits for the last
running copy. The prepared bundle's digest and its publisher's Developer ID team
are checked again at startup before the previous bundle is removed.

Recovery never deletes the old bundle before publishing the new one, never
treats an unexpected process death as a request to install, and never launches
an old binary against a database the new version already migrated. A restart
after an update uses `open -n`: releasing the lease does not mean LaunchServices
has ended the old process, and plain `open` can reopen it instead of launching the
replacement.

A recently confirmed offer may still install at an offline quit when the final
recheck fails on transport; a rejected signature, malformed response, replay,
withdrawal or rolled-back clock never uses that allowance.

Device files live under `updates/` in the configuration root. Unknown preference
and journal formats are refused unchanged; unreadable ephemeral records are
moved aside and rebuilt ([device configuration](../compatibility.md#device-configuration)).

## Upgrade fixtures

Source verification runs `./task release:preflight -- --source-corpus`. It checks
the editable `candidate/` against VERSION and the built engine. After preparation
consumes that directory it checks the exact VERSION directory. A damaged
candidate fails the check even when a versioned fixture exists.

Qualification always checks the exact versioned fixture with the prepared
release engine (`--require-corpus`), including when it reuses nightly evidence.
Both operations check the standalone and archived stores without modifying them.

`./task upgrade:corpus:prepare` freezes the candidate's schema and data shape
into `lycaon/testdata/upgrade-corpus/<VERSION>/`, which is reviewed and committed
with the candidate. A fixture stays editable until its version ships and is
immutable afterward; a fixture prepared before a later schema change is
prepared again, never relabelled. `upgrade:corpus:boot` boots every supported
fixture, requires older baselines to upgrade and stay healthy across restart,
requires unknown or future shapes to be refused without mutation, and restores a
full archive into a separate root. `upgrade:rehearse` runs the exact prior
release against its fixture before upgrading it to the candidate.

## Qualification

Automatic updates cross publication, cryptographic verification, filesystem
exchange, restart and data migration. Each boundary needs evidence from the
candidate that ships, and passing one layer never qualifies another.

| Layer | Verified by | Cannot establish |
|---|---|---|
| Native discovery and preparation | Native tests with signed feed fixtures, replay, archive bounds and contained links | CDN behavior or a real signed download |
| macOS signature requirements | Native tests against a disposable signed executable | Candidate signing, notarization or LaunchServices |
| Activation and recovery | Native tests of exchange, leases, journal transitions and interrupted exchanges | Process death during a packaged update |
| Publication and withdrawal | `test:runner` against fixture storage and the real pointer publisher | Production credentials, CDN policy or object visibility |
| Storage controls | `release:live-test` under an isolated prefix with a disposable feed key | A production-trusting app installing an update |
| Store compatibility | `upgrade:rehearse` | Download, staging, quit, helper or exchange |
| Candidate bundle | `bundle:verify` and `bundle:smoke` | An update from an installed release |
| Packaged transition | The [desktop self-upgrade gate](release.md#desktop-self-upgrade-release-gate) | Sources excluded from its matrix |

Record the source commit, product version, release build, artifact digest,
signing generation, OS version, installation source and result for every
packaged run, and retain update diagnostics without tokens. A changed candidate
needs evidence for its changed behavior.

A packaged rehearsal on a disposable machine, from the last broadly installed
release and each supported candidate, must observe:

- Discovery without opening Settings, with the app usable throughout.
- Ordinary quit saves work and exchanges once; an explicit restart is honored,
  and ordinary quit never restarts.
- A committed handoff resumes at the next launch, and the installed version
  starts its own engine.
- A second running copy delays the exchange until the last copy quits.
- An interrupted download never becomes ready; altered pointers, signatures,
  archives or installed resources are rejected without discarding the previous
  bundle.
- Withdrawal, replay, channel changes and mismatched pointer and signature
  publication never authorize the rejected candidate.
- Stopping the owned process at each journal boundary and reopening ends with
  the journal and installed bytes in agreement, never with the old bundle
  swapped back.
- Read-only volumes, unwritable parents, low disk and Homebrew installs produce
  their declared blocked or retry behavior.
- Disabled automatic updates stay disabled; channel preferences, credentials
  and migrated history survive a second launch and an explicit restore.
- A halt stops discovery without downgrading anyone, and a higher signed
  recovery version keeps the upgraded store.

The release decision needs explicit results from the source tests, the signed
candidate audit, the storage controls, the packaged transition and exact-source
Qualification. Missing evidence is unverified. A healthy manual install, a
successful migration rehearsal or a published feed never stands in for updater
success.

### Nix owner and recovery qualification

For each architecture, an exact released source is installed with the cache
absent and with signed substitution, through a NixOS configuration, Home
Manager, a user profile and a temporary output, plus an output with no owner
metadata. Each owner switches to a newer release with its own tools while a
running generation keeps working until exit. NixOS custody refuses unselected
or modified generations, and disable, re-enable and rollback keep service state
and credentials. A package rollback against a newer database refuses mutation
until a chosen recovery snapshot is restored. Update checks never change the
owning configuration, pin, store, profile or running process.

### Installed Linux qualification

Installed GUI qualification runs on virtual machines of the native qualification
host against [`support-matrix.json`](../../packaging/linux/support-matrix.json),
because hosted runners cannot drive a real desktop. `./task test:linux:installed`
prepares a campaign from the release controller's plan, executes every planned
target, and retains only a complete campaign; admission
(`scripts/linux_release/installed_results.py`) checks every result against the
catalog, the exact source and the final artifact manifest. A variant observed on
one release never covers another declared release, and a report about other
bytes cannot certify the final set. Recovery cases restore a migration snapshot
in a fresh account and check that the saved credential still authenticates. The
campaign is evidence for the platform matrix, not a release gate: the release
reads only the exact-source Qualification record.
