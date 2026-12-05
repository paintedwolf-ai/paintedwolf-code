# Portable Python qualification

Run these commands from the repository root with the toolchains listed in
[Dev tasks](../dev-tasks.md#prerequisites). Use disposable staging and receipt
directories for native checks. Use a product binary and staged engine root
that agree on the selected producer artifacts. Retain the receipt directory with the
exact product revision and the recorded artifact digests.

## Resolve a native engine

When adopting a producer release, obtain its published selection descriptor and
the full producer commit from that release's qualification evidence. Set
`ENGINE_DESCRIPTOR`, `ENGINE_TAG`, `PRODUCER_COMMIT`, `ENGINE_MANIFEST` and
`ENGINE_CACHE` to the reviewed descriptor, tag, commit, manifest file and cache
directory. Run these commands in the worktree where you are reviewing the
selection.

```bash
bash scripts/portable-python/select-engine.sh \
  --descriptor "$ENGINE_DESCRIPTOR" --tag "$ENGINE_TAG" \
  --expected-commit "$PRODUCER_COMMIT" --manifest "$ENGINE_MANIFEST"
bash scripts/portable-python/resolve-engine.sh \
  --manifest "$ENGINE_MANIFEST" --cache-dir "$ENGINE_CACHE"
```

Selection updates the manifest, so review its diff before committing. Resolution
fetches and verifies the selected engine for the current host and prints the
verified cache directory. Pass `--target` to resolve for a different target.
Use `scripts/portable-python/stage-bundled.sh` with the same manifest to stage
the verified engine and its matching guest image. See the [image rebuild and
relink guide](../../scripts/portable-python/LGPL_COMPLIANCE.md) when changing
image contents.

## Prepare changed Go coverage for an offline run

Set `PW_CHANGE_BASE` to the comparison commit and
`PW_PORTABLE_PYTHON_COVERAGE_ROOT` to a disposable directory. Run the first
command with network access. It stages the release-pinned image, engine and
Git when the change reaches Portable Python coverage. The second command
verifies that pair again and measures the native cases without downloading it.

```bash
python3 scripts/coverage_changes.py go --provision
./task coverage:changes
```

## Check a staged product and reopen its results

Set `PRODUCT_BINARY` to the staged sidecar, `ENGINE_ROOT` to its staged engine
root, and `RECEIPTS` to a new output directory. The installed check starts a
clean-profile health probe and runs a real Python activity against the staged
engine and image. It clears the Python engine and image development overrides.

```bash
bash scripts/portable-python-qual/native-qual/verify-installed.sh \
  --repo-root "$PWD" --engine-root "$ENGINE_ROOT" --binary "$PRODUCT_BINARY" \
  --require-native --out-dir "$RECEIPTS/installed"
```

For restart and Files/Den evidence, install the frontend dependencies and the
Chromium runtime for the repository's Playwright setup. The witness restarts the
sidecar against its original test profile and records reopened API responses,
retained stdout, UI text, and screenshots.

```bash
python3 scripts/portable-python-qual/native-qual/verify-py09-den-reopen.py \
  --repo-root "$PWD" --engine-root "$ENGINE_ROOT" --binary "$PRODUCT_BINARY" \
  --out-dir "$RECEIPTS/den-reopen"
```

For native macOS desktop evidence, use the compiled Tauri executable in
`TAURI_BINARY` on Apple Silicon in a graphical login session. The witness
launches WKWebView against the restarted sidecar and records the native window,
its reopened requests, and the retained output. Port 1420 must be available for
the witness's Vite server.

```bash
python3 scripts/portable-python-qual/native-qual/verify-py09-macos-tauri-reopen.py \
  --repo-root "$PWD" --engine-root "$ENGINE_ROOT" --sidecar "$PRODUCT_BINARY" \
  --tauri-bin "$TAURI_BINARY" --out-dir "$RECEIPTS/tauri-reopen"
```

## Compare runtimes and check package workloads

Run the interpreter and bytecode comparison on an idle macOS arm64 or Linux
amd64 host. Supply an original image directory in `ORIGINAL_IMAGE`, its
checked-hash bytecode counterpart in `BYTECODE_IMAGE`, and the compatible
native artifact directory in `NATIVE_ENGINE`.

```bash
bash scripts/portable-python-qual/bench/run-matrix.sh \
  --orig-image-dir "$ORIGINAL_IMAGE" --pyc-image-dir "$BYTECODE_IMAGE" \
  --engine-dir "$NATIVE_ENGINE" --out-dir "$RECEIPTS/runtime-matrix"
```

The paired runner verifies that distinct staged roots actually contain the
supplied identities. Run its synthetic negative controls independently of the
native timings.

```bash
python3 scripts/portable-python-qual/paired/test_paired_controls.py
```

The staged package workload check stages the current bundle into the disposable
`ENGINE_ROOT`, runs Python workloads, and renders the resulting PDF with
Poppler’s `pdftoppm` on Linux or PDFKit via `swift` on macOS. Supply the historical image and engine roots
from the original PY08 pair to exercise both stale-pair directions. Set
`IMAGE_ARCHIVE` and `ENGINE_ARCHIVE` to the candidate archives to retain their
compressed-size measurements.

```bash
bash scripts/portable-python-qual/py10/verify-py10-staged.sh \
  --repo-root "$PWD" --engine-root "$ENGINE_ROOT" --out-dir "$RECEIPTS/packages" \
  --old-py08-image "$OLD_IMAGE" --old-py08-engine "$OLD_ENGINE" \
  --image-archive "$IMAGE_ARCHIVE" --engine-archive "$ENGINE_ARCHIVE" \
  --run-regressions
```

## Managed secret requests

Run the commands wiring suite on Linux and macOS with both staged directories exported. Inspect per-test execution in the task receipt. Compare the Python and native curl outcomes for loopback authority, destination grants, approval, redirects, controlled headers and size limits. Check streamed plain and compressed responses for prompt line delivery, read inactivity deadlines, exact limits and echo replacement across chunk boundaries.

Exercise reference and environment forms for Basic credentials, headers, JSON, forms and text, including punctuation, rotation, revocation during approval and out-of-scope references. Check the receiving service, use history, transcript, admission evidence, stored source and guest-visible files. Verify advisories for printed and written references, the names visible to a worker, shell export behavior and the installed application task against the same receiver.
