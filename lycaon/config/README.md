# Bundled config — extension packs

## This tree is a value, not a place

Everything here is compiled into the binary by the `config` package (`//go:embed`). A release does not read a config directory beside the executable.

- **Address it with `config.Rel`, never a host path.** `config.Read(config.Providers)`, not `filepath.Join(root, "config", …)`. `Rel` is a distinct string type, so handing a bundled path to `filepath.Join` is a compile error rather than a read that silently finds nothing in a release. Layout constants live in [`paths.go`](paths.go).
- **User config is separate.** Device config and project overlays are read through `os`; bundled values come only through `config`.
- **Tests stage bundled config with [`configtest`](configtest/), not a temp directory.** `configtest.Overlay` replaces named files over the real tree; `configtest.Only` gives an exact tree for fail-closed assertions.
- **`LYCAON_CONFIG_ROOT`** points bundled reads at a checkout so YAML can be edited without recompiling. It is resolved once at process start, it is for development, and the desktop bundle leaves it unset. `LYCAON_ENGINE_ROOT` is the staged payload root for bundled engines and schemas, never a config layer.

The `schemas/` tree is not embedded because its consumer wants a directory. A release stages it under the engine root.

## Stock packs

Stock content ships as extension packs, one leaf per directory under [`packs/painted-wolf/`](packs/painted-wolf/). Each leaf's `extension.yaml` declares its id, version, host API range and dependencies; [`meta.yaml`](packs/painted-wolf/meta.yaml) is suite membership, not a pack. Community authors use the shipped app, not this tree. Authoring: [`docs/extend.md`](../../docs/extend.md).

```text
effective = provide(enabled packs) − disabled ⊕ own   # internal/extpacks.Resolve
```

- **Packs provide only.** There is no pack-local `remove:`, and pack order is not an input.
- **Every file belongs to exactly one pack leaf**, the one its path names.
- **`painted-wolf/platform` must resolve.** A mutation that disables it is rejected, and invalid state written outside the app boots on the stock catalog.
- **No desired state means every stock pack is enabled.** Device desired state and trusted project disables are the only inputs; a project `suggest` row is an install proposal.

Host resources are declared in the platform pack's `host/host-resources.yaml`, with device additions in `{configdir}/host-resources.yaml`; the contract is [`schemas/host-resources.schema.json`](../../schemas/host-resources.schema.json). Posture rules in `platform/host/posture-rules/` are host vocabulary, not an authoring model for packs.

## Outside the packs

- `fixtures/` is harness-only.
- `gitengine/pin.yaml` pins the bundled Git toolchain that `./task gitengine:fetch` stages.

See also [`internal/extpacks`](../internal/extpacks/) and [`configdir`](../internal/configdir/configdir.go).
