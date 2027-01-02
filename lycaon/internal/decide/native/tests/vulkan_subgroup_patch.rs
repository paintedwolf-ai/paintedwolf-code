use std::fs;
use std::path::Path;

#[test]
fn vulkan_subgroup_provenance_names_existing_patches() {
    let manifest_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let vendor = manifest_dir.join("vendor");
    let provenance: serde_json::Value = serde_json::from_str(
        &fs::read_to_string(vendor.join("vulkan-subgroup-provenance.json")).unwrap(),
    )
    .unwrap();
    assert!(provenance["patch_sha256"].as_str().is_some_and(|s| s.len() == 64));
    for patch in provenance["local_patches"].as_array().unwrap() {
        let file = patch["file"].as_str().unwrap();
        assert!(vendor.join(file).is_file(), "missing patched file {file}");
        let patch_file = patch["patch"].as_str().unwrap();
        assert!(vendor.join(patch_file).is_file(), "missing patch file {patch_file}");
    }
}
