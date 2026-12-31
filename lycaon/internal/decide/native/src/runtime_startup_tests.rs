use std::path::PathBuf;
use std::process::Command;

use crate::memory::Limits;
use crate::testutil::{scratch_dir, write_tiny_checkpoint};
use crate::{DeviceChoice, Engine, EngineOptions};

#[test]
fn packaged_mlx_library_is_selected_before_allocator_startup() {
    const CHILD: &str = "BIALY_TEST_PACKAGED_MLX_STARTUP";
    const DONE_MARKER: &str = "BIALY_TEST_PACKAGED_MLX_STARTUP_OK";
    if std::env::var_os(CHILD).is_some() {
        let dir = scratch_dir("packaged-mlx-startup");
        write_tiny_checkpoint(&dir);
        crate::mlx::set_metallib(&dir.join("unavailable.metallib")).unwrap();
        let metallib = PathBuf::from(std::env::var_os("MLX_RS_METAL_PATH").unwrap())
            .join("mlx.metallib");
        assert!(metallib.is_file());
        let engine = Engine::load(&EngineOptions {
            model_dir: dir.to_path_buf(),
            device: DeviceChoice::Mlx,
            metallib: Some(metallib),
            memory: Limits { resident: 256 << 20, peak: 512 << 20 },
            ..Default::default()
        }).unwrap();
        assert_eq!(engine.identity().device, "mlx");
        println!("{DONE_MARKER}");
        return;
    }

    // A fresh process prevents another test's initialized device from hiding the load order.
    let output = Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "runtime_startup_tests::packaged_mlx_library_is_selected_before_allocator_startup",
            "--nocapture",
        ])
        .env(CHILD, "1")
        .output()
        .unwrap();
    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(output.status.success(), "child {}\n{stdout}\n{stderr}", output.status);
    assert!(
        stdout.contains(DONE_MARKER),
        "child exited 0 without running the startup test (stale filter?)\n{stdout}\n{stderr}"
    );
}

#[test]
fn mlx_peak_memory_remains_above_active_after_transient_is_freed() {
    const CHILD: &str = "BIALY_TEST_MLX_PEAK_AFTER_FREE";
    const DONE_MARKER: &str = "BIALY_TEST_MLX_PEAK_AFTER_FREE_OK";
    if std::env::var_os(CHILD).is_some() {
        if let Some(dir) = std::env::var_os("MLX_RS_METAL_PATH") {
            let metallib = PathBuf::from(dir).join("mlx.metallib");
            if metallib.is_file() {
                crate::mlx::set_metallib(&metallib).unwrap();
            }
        }
        mlx_rs::memory::clear_cache().unwrap();
        mlx_rs::memory::reset_peak_memory().unwrap();
        let before_active = mlx_rs::memory::active_memory().unwrap();
        let transient_bytes = 4 << 20;
        {
            let transient =
                mlx_rs::ops::full::<f32>(&[1024, 1024], mlx_rs::Array::from_f32(1.0)).unwrap();
            transient.eval().unwrap();
            let during_active = mlx_rs::memory::active_memory().unwrap();
            assert!(
                during_active >= before_active + transient_bytes,
                "active memory {during_active} did not reflect transient allocation above {before_active}"
            );
        }
        let resident_only = Limits {
            resident: before_active + transient_bytes - 1,
            peak: usize::MAX,
        };
        resident_only
            .finish()
            .expect("Limits::finish must not count a freed transient as resident");
        let after_active = mlx_rs::memory::active_memory().unwrap();
        let after_cache = mlx_rs::memory::cache_memory().unwrap();
        let after_peak = mlx_rs::memory::peak_memory().unwrap();
        assert!(
            after_active + after_cache < before_active + transient_bytes,
            "active+cache ({after_active}+{after_cache}) did not drop after freeing transient"
        );
        assert!(
            after_peak >= before_active + transient_bytes,
            "peak memory {after_peak} did not retain freed transient above {before_active}"
        );
        assert!(
            after_peak > after_active,
            "peak memory ({after_peak}) was not distinguishable from active ({after_active}) after free"
        );
        let tight = Limits {
            resident: after_active + after_cache + 1,
            peak: after_peak - 1,
        };
        assert!(
            tight.finish().is_err(),
            "Limits::finish must reject a freed transient that exceeded peak"
        );
        let exact = Limits {
            resident: after_active + after_cache + 1,
            peak: after_peak,
        };
        assert!(
            exact.finish().is_ok(),
            "Limits::finish must accept a peak equal to the limit"
        );
        println!("{DONE_MARKER}");
        return;
    }

    let output = Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "runtime_startup_tests::mlx_peak_memory_remains_above_active_after_transient_is_freed",
            "--nocapture",
        ])
        .env(CHILD, "1")
        .output()
        .unwrap();
    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(output.status.success(), "child {}\n{stdout}\n{stderr}", output.status);
    assert!(
        stdout.contains(DONE_MARKER),
        "child exited 0 without running the peak test (stale filter?)\n{stdout}\n{stderr}"
    );
}
