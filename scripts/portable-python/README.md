# Portable Python engine and image

These scripts select, verify and stage the native Python engine and the guest image the app bundles. Licensing and the relink guide for the image: [LGPL_COMPLIANCE.md](LGPL_COMPLIANCE.md). Qualification witnesses live in [`../portable-python-qual/`](../portable-python-qual/).

## Why it works this way

- **Selection binds a producer commit.** Adopting a producer release records its descriptor, tag and full producer commit in the manifest, so a moved tag cannot change what the product bundles. Review the manifest diff before committing.
- **Resolution verifies.** `resolve-engine.sh` fetches the selected engine for a target and checks it against the manifest before printing the verified cache directory. Nothing unverified is staged.
- **The product binary and staged engine root must agree** on the selected producer artifacts; a stale pair is refused.
- **Evidence is per revision.** Use disposable staging and receipt directories, and keep each receipt directory with the exact product revision and the recorded artifact digests.

## Commands

Run from the repository root. Each script prints its usage on a bad argument.

When a producer descriptor omits its license, supply `--license "REVIEWED_EXPRESSION"` to `select-engine.sh` after checking the exact tag and producer commit. The manifest records `license_from_selector: true` alongside the original descriptor digest. Selection refuses conflicting declarations and missing CPython versions.

```bash
bash scripts/portable-python/select-engine.sh --descriptor DESCRIPTOR \
  --tag TAG --expected-commit PRODUCER_COMMIT --manifest MANIFEST
bash scripts/portable-python/resolve-engine.sh --manifest MANIFEST --cache-dir CACHE
bash scripts/portable-python/stage-bundled.sh --root ENGINE_ROOT
bash scripts/portable-python-qual/native-qual/verify-installed.sh --repo-root "$PWD" \
  --engine-root ENGINE_ROOT --binary PRODUCT_BINARY --require-native --out-dir RECEIPTS
```

`verify-installed.sh` starts a clean-profile health probe and runs a real Python activity against the staged engine and image, with the development overrides cleared.

Further witnesses, each against a disposable `ENGINE_ROOT` and receipt directory:

- `native-qual/verify-py09-den-reopen.py` restarts the sidecar on its test profile and records the reopened API responses, retained output and Den text. It needs the frontend dependencies and the repository's Playwright Chromium.
- `native-qual/verify-py09-macos-tauri-reopen.py` does the same through the compiled desktop executable (`--tauri-bin`) in a graphical macOS session on Apple Silicon; port 1420 must be free.
- `bench/run-matrix.sh` compares the original and bytecode images against one native engine on an idle macOS arm64 or Linux amd64 host.
- `paired/test_paired_controls.py` runs the paired runner's synthetic negative controls, independently of native timings.
- `py10/verify-py10-staged.sh` stages the current bundle, runs package workloads, renders the resulting PDF, and checks both stale-pair directions against an older image and engine.

For changed-coverage runs offline, set `PW_CHANGE_BASE` and a disposable `PW_PORTABLE_PYTHON_COVERAGE_ROOT`, run `python3 scripts/coverage_changes.py go --provision` once with network access, then `./task coverage:changes`.
