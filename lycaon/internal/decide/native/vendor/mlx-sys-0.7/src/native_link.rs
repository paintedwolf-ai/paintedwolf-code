use std::{path::{Path, PathBuf}, process::Command};

pub const LIBRARIES: &str = include_str!("../native-libraries.txt");

pub fn libraries(build: &Path) -> impl Iterator<Item = &'static str> + '_ {
    LIBRARIES
        .lines()
        .filter(|&name| name != "jaccl" || build.join("jaccl/libjaccl.a").is_file())
}

pub fn find_clang_rt_path() -> Option<PathBuf> {
    let output = Command::new("xcrun")
        .args(["clang", "--print-file-name=libclang_rt.osx.a"])
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }

    let library = PathBuf::from(std::str::from_utf8(&output.stdout).ok()?.trim());
    if library.is_absolute() && library.is_file() {
        return library.parent().map(Path::to_path_buf);
    }
    None
}
