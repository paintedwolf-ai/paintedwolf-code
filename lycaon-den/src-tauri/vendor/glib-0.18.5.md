# GLib 0.18.5 VariantStrIter backport

`glib-0.18.5/` contains the crates.io source for `glib` 0.18.5 with the upstream fix from
`gtk-rs/gtk-rs-core#1343` (`b5a4071e439bef2b5eea76c3aa25e5ae84839e34`, advisory
`GHSA-wrw7-89jp-8q8g`) applied to `src/variant_iter.rs`.

The crate retains its registry version (`0.18.5`) and MIT license (`LICENSE` and `COPYRIGHT`
remain intact). The `[patch.crates-io]` entry in `lycaon-den/src-tauri/Cargo.toml` patches only
the `0.18.x` GTK3/WebKitGTK line; `glib` `0.22.11` (used by `desktop-settings-observer`) remains
resolved from crates.io.

Exact archive checksum, upstream commit metadata, and patch digest are recorded in
`glib-0.18.5-provenance.json` and `glib-0.18.5-variant-str-iter.patch`. Remove this vendored
crate and patch once the Linux desktop shell moves off the `gtk 0.18` / `webkit2gtk 2.0.2` line.
