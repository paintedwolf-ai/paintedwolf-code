#[path = "../vendor/mlx-sys/paintedwolf_inputs.rs"]
#[allow(dead_code, unused_imports)]
mod paintedwolf_inputs;

use std::fs;
use std::time::{SystemTime, UNIX_EPOCH};

#[test]
fn staging_updates_same_length_edits_deletions_and_keeps_unchanged_files() {
    let root = std::env::temp_dir().join(format!(
        "pw-mlx-stage-{}-{}",
        std::process::id(),
        SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos()
    ));
    let src = root.join("src");
    let out = root.join("out");
    let toolchain = root.join("mlx-offline.cmake");
    fs::create_dir_all(src.join("sub")).unwrap();

    fs::write(src.join("keep.txt"), b"unchanged").unwrap();
    fs::write(src.join("sub/edit.c"), b"int x = 1;").unwrap();
    fs::write(src.join("obsolete.c"), b"old").unwrap();
    fs::write(&toolchain, b"set(A 1)\n").unwrap();

    let (staged_src, staged_tc) = paintedwolf_inputs::stage_inputs(&src, &toolchain, &out).unwrap();
    assert_eq!(fs::read(staged_src.join("keep.txt")).unwrap(), b"unchanged");
    assert_eq!(fs::read(staged_src.join("sub/edit.c")).unwrap(), b"int x = 1;");
    assert_eq!(fs::read(staged_src.join("obsolete.c")).unwrap(), b"old");
    assert_eq!(fs::read(&staged_tc).unwrap(), b"set(A 1)\n");

    // Second pass: same-length edits to source and toolchain, delete obsolete file, keep unchanged.
    fs::write(src.join("sub/edit.c"), b"int x = 2;").unwrap();
    fs::write(&toolchain, b"set(A 2)\n").unwrap();
    fs::remove_file(src.join("obsolete.c")).unwrap();

    let (staged_src2, staged_tc2) = paintedwolf_inputs::stage_inputs(&src, &toolchain, &out).unwrap();
    assert_eq!(staged_src2, staged_src);
    assert_eq!(staged_tc2, staged_tc);
    assert_eq!(fs::read(staged_src.join("keep.txt")).unwrap(), b"unchanged");
    assert_eq!(fs::read(staged_src.join("sub/edit.c")).unwrap(), b"int x = 2;");
    assert!(!staged_src.join("obsolete.c").exists());
    assert_eq!(fs::read(&staged_tc).unwrap(), b"set(A 2)\n");

    let _ = fs::remove_dir_all(&root);
}
