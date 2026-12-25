# Licensing

Apache-2.0 for application code; CC-BY-4.0 for first-party catalog YAML under `lycaon/config/`; upstream licenses for bundled engines, vendored rules, design-kit assets and the Portable Python image; Painted Wolf marks reserved.

**See also:** [Dependencies](dependencies.md) · [Scan supply chain](scan-supply-chain.md) · [Naming](naming.md) · [Trademarks](trademarks.md) · [Contributing](../CONTRIBUTING.md)

## License map

| Artifact | License |
|----------|---------|
| Go backend `lycaon/` and Den `lycaon-den/` | **Apache-2.0** ([`LICENSE`](../LICENSE)) |
| First-party catalog YAML (scan rules, workflows, posture, policy) | **CC-BY-4.0** ([below](#painted-wolf-code-rules-cc-by-40)) |
| Bundled and linked engines, vendored rules and secret definitions | Upstream ([below](#third-party-components)) |
| Hermetic `render_view` design kit | **OFL-1.1** fonts, **ISC** Lucide-adapted icons ([below](#hermetic-render_view-design-kit)) |
| Portable Python image | Separate distribution with its own notices ([below](#portable-python-image)) |
| Painted Wolf names, logos, mascots and artwork | Trademarks of Painted Wolf LLC, not licensed by Apache-2.0 ([policy](trademarks.md)) |
| Inbound contributions | **DCO** ([below](#contributions)) |

## Application source (Apache-2.0)

The Go backend, the desktop frontend and other first-party application code are licensed under the Apache License, Version 2.0 ([`LICENSE`](../LICENSE)).

## Third-party components

Each bundled or linked component keeps its own license, and its obligations attach to the component, not to first-party rule YAML. The license inventories are machine sources, not prose:

- [`licensing/bundled-binaries.yaml`](../licensing/bundled-binaries.yaml) lists every staged binary, checkpoint and font with its license and notice text in [`licensing/texts/`](../licensing/texts).
- [`licensing/bundled-rules.yaml`](../licensing/bundled-rules.yaml) lists vendored rule and secret-definition sets.
- Scanner pins and checksums: [`bundled-manifest.yaml`](../lycaon/config/runtime/scanners/bundled-manifest.yaml). Vendored gate rules keep their upstream `LICENSE` in each subtree under `lycaon/config/runtime/scanners/rules/vendor/`, with provenance in [`rules-provenance.yaml`](../lycaon/config/runtime/scanners/rules-provenance.yaml) ([Vendored gate rules](scan-supply-chain.md#vendored-gate-rules)). Vendored secret definitions and word lists carry their upstream `LICENSE` and a pinning manifest beside them.
- `readtags` is a first-party Go implementation with its own help. It contains no Universal Ctags code or text. The recorded output of the pinned reference program is test data, and its help is kept there only as a digest and a size.
- Go modules and Den and Tauri packages: their lockfiles, summarized in [Dependencies](dependencies.md).
- Vendored Go source forks (including `github.com/junegunn/fzf` v0.73.1, MIT, under `third_party/fzf/` with its source patch in [`third_party/README.md`](../third_party/README.md#fzf-fuzzy-finder)) keep their upstream `LICENSE` files in-tree. Resolved runtime modules for native fuzzy matching and terminal support — including Unicode segmentation data (`github.com/rivo/uniseg` v0.4.7, MIT), fast directory traversal (`github.com/charlievieth/fastwalk` v1.0.14, MIT), and Windows terminal dependencies (`github.com/gdamore/tcell/v2` v2.9.0 and `github.com/gdamore/encoding` v1.0.1, Apache-2.0) — are inventoried automatically from `lycaon/go.mod` by `./task licenses:notices`.

The copyleft engines, OpenGrep (LGPL-2.1) and Git (GPL-2.0), ship as separate executables, not linked into the application. The Linux Git build, [paintedwolf-git](https://github.com/paintedwolf-ai/paintedwolf-git), links curl, OpenSSL and zlib statically, carries their texts in its `licenses/` directory and publishes the corresponding source archive on the same release. The Linux OCR engine from [Painted Wolf Tesseract](https://github.com/paintedwolf-ai/paintedwolf-tesseract) carries its upstream license texts beside the executable.

## Painted Wolf Code rules (CC-BY 4.0)

Original rule and policy YAML written for Painted Wolf Code, not vendored from third parties, is licensed under [Creative Commons Attribution 4.0 International](https://creativecommons.org/licenses/by/4.0/):

| Path | Content |
|------|---------|
| `lycaon/config/runtime/scanners/rules/lycaon/` | Bundled in-repo OpenGrep gate rules (`lycaon.{lang}.*` ids) |
| `lycaon/config/packs/painted-wolf/*/policy/` | OAR policy rules |
| `lycaon/config/packs/painted-wolf/*/workflows/` | Bundled workflow manifests |
| `lycaon/config/packs/painted-wolf/platform/host/posture-rules/` | Posture and session rule packs |
| Other first-party catalog YAML under `lycaon/config/packs/painted-wolf/` | Guidance templates, agent personas, tool catalogs, playbooks |

The boundary is first-party catalog YAML. OpenAPI documents, Taskfiles, CI configuration and other repository YAML are application files under Apache-2.0, and so is the Go code that loads the catalogs. You may share and adapt the rules with attribution.

License text: [`lycaon/config/runtime/scanners/rules/lycaon/LICENSE`](../lycaon/config/runtime/scanners/rules/lycaon/LICENSE). In `rules-provenance.yaml`, `lycaon` is the engine codename used as a machine key ([Naming](naming.md)), not a product name.

## Hermetic render_view design kit

`render_view` injects a host-bundled, offline design kit, so rendering fetches nothing. Its OFL fonts and Lucide-adapted icons keep their upstream licenses, with texts under `lycaon/internal/browser/designkit/licenses/`; the host shell CSS and viewport presets are first-party Apache-2.0. Families, sources and license files: [`designkit/provenance.yaml`](../lycaon/internal/browser/designkit/provenance.yaml).

The `craft-icons-and-chrome` skill's specimen assets and guides are first-party Apache-2.0. The guides analyze permissively licensed icon and UI systems, whose projects keep their own copyrights.

## Portable Python image

The Portable Python guest image is a separate distribution from the application. Its notices are not on the app's Third-party software page; the image carries its own `THIRD_PARTY_NOTICES.txt`, also in each release's compliance pack. Its pinned contents and their licenses are in [`scripts/portable-python/lock.json`](../scripts/portable-python/lock.json).

- **LGPL-3.0:** `fpdf2` and `pygal`. Every release that ships the image includes a compliance pack with their sources, the local patch, the build scripts and the notices, so a recipient can modify a library, rebuild the image and run it ([relink guide](../scripts/portable-python/LGPL_COMPLIANCE.md)).
- **MPL-2.0:** `certifi`, `pathspec` and `tqdm`, unmodified, with their upstream notices.
- **Pillow** is MIT-CMU: permissive, notice only, not LGPL.
- Everything else is permissive; the lock and the image's notice file list it.

## Distribution notices

Ship builds include a generated `THIRD-PARTY-NOTICES.md` aggregating Go modules, Den production npm packages, Tauri crates and the two `licensing/` catalogs. `./task licenses:notices` generates it; unknown or unclassifiable licenses fail generation. The app bundles it, and **Settings → General → About → Third-party software** opens it.

## Contributions

Inbound contributions use the [Developer Certificate of Origin](https://developercertificate.org/): human-authored commits carry a final-block `Signed-off-by` trailer, and the required `DCO-owned` status, from the pinned [Painted Wolf DCO checker](https://github.com/paintedwolf-ai/dco-checker), certifies pull request commits and merge-queue members ([`CONTRIBUTING.md`](../CONTRIBUTING.md)). Contributors retain copyright; contributions intentionally submitted for inclusion are under Apache-2.0 per the license and DCO. Published copyright lines may read `Copyright Painted Wolf LLC and contributors`; notable human authors are listed in [`AUTHORS`](../AUTHORS).
