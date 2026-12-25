use std::collections::BTreeSet;
use std::path::PathBuf;
use std::process::Command;

struct MatrixRow {
    target: &'static str,
    features: Option<&'static str>,
}

/// Supported release and CPU/Vulkan build-feature configurations for `bialy`.
const FEATURE_MATRIX: &[MatrixRow] = &[
    MatrixRow { target: "aarch64-apple-darwin", features: Some("mlx") },
    MatrixRow { target: "x86_64-unknown-linux-gnu", features: Some("vulkan") },
    MatrixRow { target: "x86_64-pc-windows-msvc", features: Some("vulkan") },
    MatrixRow { target: "x86_64-unknown-linux-gnu", features: None },
    MatrixRow { target: "aarch64-unknown-linux-gnu", features: Some("vulkan") },
    MatrixRow { target: "x86_64-pc-windows-msvc", features: None },
];

/// Vulnerable `zip 0.6.6` (GHSA-m665-v7pm-7grj, GHSA-8hxf-qr8p-62x4) enters the
/// lockfile only through optional `burn-tch` -> `tch` / `torch-sys`.
const FORBIDDEN_EXACT: &[&str] = &["zip v0.6.6"];
const FORBIDDEN_CRATES: &[&str] = &["burn-tch", "tch", "torch-sys"];

fn parse_resolved_packages(stdout: &str) -> BTreeSet<String> {
    stdout
        .lines()
        .map(str::trim)
        .filter(|line| !line.is_empty())
        .map(|line| {
            let mut parts = line.split_whitespace();
            match (parts.next(), parts.next()) {
                (Some(name), Some(version)) => format!("{name} {version}"),
                _ => line.to_string(),
            }
        })
        .collect()
}

fn verify_resolved_graph(label: &str, stdout: &str) -> Result<(), String> {
    let packages = parse_resolved_packages(stdout);
    if !packages.iter().any(|pkg| pkg.starts_with("bialy v")) {
        return Err(format!("{label}: resolved graph did not include root crate bialy"));
    }
    for forbidden in FORBIDDEN_EXACT {
        if packages.contains(*forbidden) {
            return Err(format!("{label}: forbidden vulnerable dependency active: {forbidden}"));
        }
    }
    for crate_name in FORBIDDEN_CRATES {
        let prefix = format!("{crate_name} v");
        if let Some(hit) = packages.iter().find(|pkg| pkg.starts_with(&prefix)) {
            return Err(format!("{label}: optional torch dependency became active: {hit}"));
        }
    }
    Ok(())
}

#[test]
fn supported_feature_matrix_excludes_vulnerable_zip_0_6_6() {
    let manifest = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("Cargo.toml");
    let cargo = std::env::var_os("CARGO").unwrap_or_else(|| "cargo".into());

    for row in FEATURE_MATRIX {
        let label = format!("{} (features={})", row.target, row.features.unwrap_or("none"));
        let mut cmd = Command::new(&cargo);
        cmd.args([
            "tree",
            "--manifest-path",
            manifest.to_str().expect("manifest path utf-8"),
            "--locked",
            "--offline",
            "--target",
            row.target,
            "-e",
            "normal,build",
            "--prefix",
            "none",
            "--format",
            "{p}",
        ]);
        if let Some(features) = row.features {
            cmd.args(["--features", features]);
        }

        let output = cmd.output().unwrap_or_else(|err| panic!("{label}: spawn cargo tree: {err}"));
        assert!(
            output.status.success(),
            "{label}: locked cargo tree must succeed before asserting absence (status={})\nstderr:\n{}",
            output.status,
            String::from_utf8_lossy(&output.stderr)
        );

        let stdout = String::from_utf8(output.stdout)
            .unwrap_or_else(|err| panic!("{label}: cargo tree stdout utf-8: {err}"));
        if let Err(reason) = verify_resolved_graph(&label, &stdout) {
            panic!("{reason}");
        }
    }
}

#[test]
fn dependency_graph_guard_rejects_vulnerable_or_incomplete_graphs() {
    let clean = "bialy v0.1.0 (/repo/lycaon/internal/decide/native)\nzip v9.4.1\n";
    assert!(verify_resolved_graph("clean", clean).is_ok());

    let missing_root = "zip v9.4.1\n";
    assert!(verify_resolved_graph("missing-root", missing_root).is_err());

    let with_zip_066 = "bialy v0.1.0\nzip v0.6.6\nzip v9.4.1\n";
    assert!(verify_resolved_graph("with-zip-066", with_zip_066).is_err());

    let with_burn_tch = "bialy v0.1.0\nburn-tch v0.22.1\n";
    assert!(verify_resolved_graph("with-burn-tch", with_burn_tch).is_err());
}
