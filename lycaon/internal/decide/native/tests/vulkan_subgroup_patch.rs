use std::fs;
use std::path::Path;

#[test]
fn vulkan_subgroup_provenance_and_fixed_size_forwarding_present() {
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

    let resource_rs =
        fs::read_to_string(vendor.join("wgpu-core/src/device/resource.rs")).unwrap();
    assert!(
        resource_rs.contains("subgroup_size: e.subgroup_size"),
        "wgpu-core passthrough shader module must preserve requested subgroup_size"
    );
    let pipeline_rs = fs::read_to_string(vendor.join("wgpu-core/src/pipeline.rs")).unwrap();
    assert!(
        pipeline_rs.contains("fn entry_point_subgroup_size"),
        "wgpu-core ShaderModule must expose entry_point_subgroup_size"
    );
}
