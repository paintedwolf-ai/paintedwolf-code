# GB08 native Den

Run after the post-fix product pin and the GB10 replay are accepted. Use one product commit for both operating systems. The driver checks the product checkout, engine binary digest, and desktop executable digest. It runs one isolated mock-engine workspace and one owned desktop process per case. The scripted model uses the loopback manual harness.

Provide these shell variables before starting a managed desktop run:

| Variable | Value |
| --- | --- |
| `GND_DEN_PRODUCT_ROOT` | Absolute product worktree path at the accepted pin |
| `GND_DEN_PRODUCT_COMMIT` | Full product commit |
| `GND_DEN_ENGINE` | Campaign-owned path to the engine binary built through `./task build:lycaon-dev` |
| `GND_DEN_ENGINE_SHA256` | Engine executable SHA-256 |
| `GND_DEN_APP` | Absolute macOS bundle path or Linux executable path |
| `GND_DEN_APP_SHA256` | Desktop executable SHA-256 |
| `GND_DEN_EVIDENCE` | Fresh campaign evidence directory with one subdirectory per case |
| `GND_DEN_BENCHMARK_ROOT` | Absolute `scripts/coordinator-benchmark` directory of the pinned harness checkout, Linux only |

## macOS

Build from the product worktree with `./task den:app -- --debug --no-devtools`. Stage the resulting app in the campaign artifact directory. Use the approved installed keyboard probe, its recorded digest and the logged-in native seat. Keep the product and harness worktrees distinct.

From the harness worktree:

```sh
GND_DEN_NATIVE_MACOS=1 ./task eval:tool-usage BENCHMARK=test -- \
  -s scripts/coordinator-benchmark/grounding/suites/gb08_presentation \
  -t scripts/coordinator-benchmark -p test_macos_native_den.py -v
```

Each action records the exact probe sequence, targeted native PID, control focus and screenshot. Review the transcript and detail screenshots against the typed API record in `api.json` and the observed editor status in `native-result.json`. A runner pass leaves the screenshot review pending until the reviewer records its result.

## Linux

Build the desktop bundle at the same product pin through `./task den:bundle`. Keep the app executable and its resources in the isolated campaign artifact tree. A verification container needs Xvfb, `xauth`, `xdotool`, `dbus-run-session`, ImageMagick, X11 screenshot tools and the system Python AT-SPI bindings.

Stage these two Playwright files together under the product worktree's `lycaon-den` directory so their imports resolve against that checkout. From the isolated product worktree run:

```sh
./task e2e:den:desktop -- --config /absolute/path/to/staged/playwright.config.ts
```

The config launches each real Den window under a private Xvfb display and D-Bus session. The Playwright specs require the returned desktop row/control assertions, typed API results and screenshots. The grounded positive control also opens the source editor and verifies its document status and fixture digest. The empty-link case includes that same valid link as a positive control.
