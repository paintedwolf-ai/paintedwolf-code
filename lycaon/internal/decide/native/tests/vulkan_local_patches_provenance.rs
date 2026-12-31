use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write as _;
use std::fs;
use std::path::Path;

const SHA256_K: [u32; 64] = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
];

fn sha256_hex(data: &[u8]) -> String {
    let mut h: [u32; 8] = [
        0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
        0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
    ];
    let bit_len = (data.len() as u64) * 8;
    let mut msg = data.to_vec();
    msg.push(0x80);
    while (msg.len() % 64) != 56 {
        msg.push(0);
    }
    msg.extend_from_slice(&bit_len.to_be_bytes());

    for chunk in msg.chunks_exact(64) {
        let mut w = [0u32; 64];
        for i in 0..16 {
            w[i] = u32::from_be_bytes([
                chunk[4 * i],
                chunk[4 * i + 1],
                chunk[4 * i + 2],
                chunk[4 * i + 3],
            ]);
        }
        for i in 16..64 {
            let s0 = w[i - 15].rotate_right(7) ^ w[i - 15].rotate_right(18) ^ (w[i - 15] >> 3);
            let s1 = w[i - 2].rotate_right(17) ^ w[i - 2].rotate_right(19) ^ (w[i - 2] >> 10);
            w[i] = w[i - 16].wrapping_add(s0).wrapping_add(w[i - 7]).wrapping_add(s1);
        }
        let [mut a, mut b, mut c, mut d, mut e, mut f, mut g, mut hh] = h;
        for i in 0..64 {
            let s1 = e.rotate_right(6) ^ e.rotate_right(11) ^ e.rotate_right(25);
            let ch = (e & f) ^ ((!e) & g);
            let temp1 = hh
                .wrapping_add(s1)
                .wrapping_add(ch)
                .wrapping_add(SHA256_K[i])
                .wrapping_add(w[i]);
            let s0 = a.rotate_right(2) ^ a.rotate_right(13) ^ a.rotate_right(22);
            let maj = (a & b) ^ (a & c) ^ (b & c);
            let temp2 = s0.wrapping_add(maj);

            hh = g;
            g = f;
            f = e;
            e = d.wrapping_add(temp1);
            d = c;
            c = b;
            b = a;
            a = temp1.wrapping_add(temp2);
        }
        h[0] = h[0].wrapping_add(a);
        h[1] = h[1].wrapping_add(b);
        h[2] = h[2].wrapping_add(c);
        h[3] = h[3].wrapping_add(d);
        h[4] = h[4].wrapping_add(e);
        h[5] = h[5].wrapping_add(f);
        h[6] = h[6].wrapping_add(g);
        h[7] = h[7].wrapping_add(hh);
    }

    let mut out = String::with_capacity(64);
    for word in h {
        let _ = write!(&mut out, "{word:08x}");
    }
    out
}

fn is_hex64(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

fn read_package_name_and_version(manifest_path: &Path) -> Result<(String, String), String> {
    let text = fs::read_to_string(manifest_path)
        .map_err(|err| format!("read {}: {err}", manifest_path.display()))?;
    let mut in_package = false;
    let mut name = None;
    let mut version = None;
    for raw_line in text.lines() {
        let line = raw_line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        if line.starts_with('[') {
            in_package = line == "[package]";
            continue;
        }
        if !in_package {
            continue;
        }
        if let Some((k, v)) = line.split_once('=') {
            let key = k.trim();
            let val = v.trim().trim_matches('"').to_string();
            if key == "name" {
                name = Some(val);
            } else if key == "version" {
                version = Some(val);
            }
        }
    }
    match (name, version) {
        (Some(n), Some(v)) => Ok((n, v)),
        _ => Err(format!("{} missing [package] name or version", manifest_path.display())),
    }
}

fn verify_vulkan_provenance(vendor: &Path) -> Result<(), String> {
    let provenance_path = vendor.join("vulkan-subgroup-provenance.json");
    let provenance: serde_json::Value = serde_json::from_str(
        &fs::read_to_string(&provenance_path)
            .map_err(|err| format!("read {}: {err}", provenance_path.display()))?,
    )
    .map_err(|err| format!("parse {}: {err}", provenance_path.display()))?;

    let mut crate_versions = BTreeMap::new();
    let crates = provenance["crates"]
        .as_array()
        .ok_or_else(|| "provenance missing crates array".to_string())?;
    for entry in crates {
        let crate_name = entry["crate"]
            .as_str()
            .ok_or_else(|| "crate entry missing crate name".to_string())?;
        let version = entry["version"]
            .as_str()
            .ok_or_else(|| format!("crate {crate_name} missing version"))?;
        let archive_sha = entry["archive_sha256"]
            .as_str()
            .ok_or_else(|| format!("crate {crate_name} missing archive_sha256"))?;
        if !is_hex64(archive_sha) {
            return Err(format!("crate {crate_name} archive_sha256 is not 64-hex: {archive_sha}"));
        }
        let (actual_name, actual_version) =
            read_package_name_and_version(&vendor.join(crate_name).join("Cargo.toml"))?;
        if actual_name != crate_name || actual_version != version {
            return Err(format!(
                "crate {crate_name} manifest has ({actual_name}, {actual_version}), expected ({crate_name}, {version})"
            ));
        }
        crate_versions.insert(crate_name.to_string(), version.to_string());
    }

    let main_patch_sha = provenance["patch_sha256"]
        .as_str()
        .ok_or_else(|| "provenance missing patch_sha256".to_string())?;
    if !is_hex64(main_patch_sha) {
        return Err(format!("patch_sha256 is not 64-hex: {main_patch_sha}"));
    }
    let main_patch_bytes = fs::read(vendor.join("wgpu-subgroup.patch"))
        .map_err(|err| format!("read wgpu-subgroup.patch: {err}"))?;
    let actual_main_sha = sha256_hex(&main_patch_bytes);
    if actual_main_sha != main_patch_sha {
        return Err(format!(
            "wgpu-subgroup.patch sha256 is {actual_main_sha}, provenance records {main_patch_sha}"
        ));
    }

    let mut accounted_patches = BTreeSet::from(["wgpu-subgroup.patch".to_string()]);
    let local_patches = provenance["local_patches"]
        .as_array()
        .ok_or_else(|| "provenance missing local_patches array".to_string())?;
    for patch in local_patches {
        let crate_name = patch["crate"]
            .as_str()
            .ok_or_else(|| "local_patches entry missing crate".to_string())?;
        let version = patch["version"]
            .as_str()
            .ok_or_else(|| format!("local_patches entry for {crate_name} missing version"))?;
        let expected_version = crate_versions
            .get(crate_name)
            .ok_or_else(|| format!("local_patches references unknown crate {crate_name}"))?;
        if expected_version != version {
            return Err(format!(
                "local_patches crate {crate_name} version {version} disagrees with crates version {expected_version}"
            ));
        }
        let file = patch["file"]
            .as_str()
            .ok_or_else(|| format!("local_patches entry for {crate_name} missing file"))?;
        if !file.starts_with(&format!("{crate_name}/")) {
            return Err(format!("local_patches file {file} does not live under {crate_name}/"));
        }
        if !vendor.join(file).is_file() {
            return Err(format!("missing patched file {file}"));
        }
        let patch_file = patch["patch"]
            .as_str()
            .ok_or_else(|| format!("local_patches entry for {crate_name} missing patch"))?;
        let recorded_sha = patch["patch_sha256"]
            .as_str()
            .ok_or_else(|| format!("local_patches entry {patch_file} missing patch_sha256"))?;
        if !is_hex64(recorded_sha) {
            return Err(format!(
                "local_patches {patch_file} patch_sha256 is not 64-hex: {recorded_sha}"
            ));
        }
        let patch_bytes = fs::read(vendor.join(patch_file))
            .map_err(|err| format!("read {patch_file}: {err}"))?;
        let actual_sha = sha256_hex(&patch_bytes);
        if actual_sha != recorded_sha {
            return Err(format!(
                "{patch_file} sha256 is {actual_sha}, provenance records {recorded_sha}"
            ));
        }
        accounted_patches.insert(patch_file.to_string());
    }

    for entry in fs::read_dir(vendor).map_err(|err| format!("read_dir: {err}"))? {
        let entry = entry.map_err(|err| format!("dir entry: {err}"))?;
        let name = entry.file_name().to_string_lossy().into_owned();
        if name.ends_with(".patch") && !accounted_patches.contains(&name) {
            return Err(format!("unrecorded patch file in vendor/: {name}"));
        }
    }
    Ok(())
}

#[test]
fn vulkan_local_patches_agree_with_patch_bytes_and_versions() {
    assert_eq!(
        sha256_hex(b"abc"),
        "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
    );
    let manifest_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let vendor = manifest_dir.join("vendor");
    verify_vulkan_provenance(&vendor).unwrap();
}

#[test]
fn vulkan_provenance_rejects_modified_patch_bytes_and_version_mismatch() {
    let dir = std::env::temp_dir().join(format!(
        "pw-vulkan-provenance-test-{}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&dir);
    fs::create_dir_all(dir.join("cubecl-wgpu/src")).unwrap();
    fs::write(
        dir.join("cubecl-wgpu/Cargo.toml"),
        "[package]\nname = \"cubecl-wgpu\"\nversion = \"0.11.3\"\n",
    )
    .unwrap();
    fs::write(dir.join("cubecl-wgpu/src/runtime.rs"), "// patched source\n").unwrap();
    let main_patch = b"--- a/lib.rs\n+++ b/lib.rs\n";
    let local_patch = b"--- a/cubecl-wgpu/src/runtime.rs\n+++ b/cubecl-wgpu/src/runtime.rs\n";
    fs::write(dir.join("wgpu-subgroup.patch"), main_patch).unwrap();
    fs::write(dir.join("cubecl-wgpu-instance.patch"), local_patch).unwrap();

    let write_provenance = |local_version: &str, local_sha: &str| {
        let doc = serde_json::json!({
            "crates": [{
                "crate": "cubecl-wgpu",
                "version": "0.11.3",
                // Registry archive digest is distinct from the patched tree bytes.
                "archive_sha256": "c644cb7afff37320c3df8edf6d41ace041e9f70edf37d38a104e97fdfd5074b1"
            }],
            "patch_sha256": sha256_hex(main_patch),
            "local_patches": [{
                "crate": "cubecl-wgpu",
                "version": local_version,
                "file": "cubecl-wgpu/src/runtime.rs",
                "patch": "cubecl-wgpu-instance.patch",
                "patch_sha256": local_sha
            }]
        });
        fs::write(
            dir.join("vulkan-subgroup-provenance.json"),
            serde_json::to_string_pretty(&doc).unwrap(),
        )
        .unwrap();
    };

    let expected_local_sha = sha256_hex(local_patch);
    write_provenance("0.11.3", &expected_local_sha);
    verify_vulkan_provenance(&dir).unwrap();

    // Changing only a comment in cubecl-wgpu-instance.patch must fail digest verification.
    let mut mutated = local_patch.to_vec();
    mutated.extend_from_slice(b"# edited comment\n");
    fs::write(dir.join("cubecl-wgpu-instance.patch"), &mutated).unwrap();
    let err = verify_vulkan_provenance(&dir).unwrap_err();
    assert!(err.contains("cubecl-wgpu-instance.patch"), "unexpected error: {err}");

    // Restore patch bytes, then mismatch local_patches version against crates/Cargo.toml.
    fs::write(dir.join("cubecl-wgpu-instance.patch"), local_patch).unwrap();
    write_provenance("0.11.4", &expected_local_sha);
    let version_err = verify_vulkan_provenance(&dir).unwrap_err();
    assert!(version_err.contains("0.11.4"), "unexpected error: {version_err}");

    let _ = fs::remove_dir_all(&dir);
}
