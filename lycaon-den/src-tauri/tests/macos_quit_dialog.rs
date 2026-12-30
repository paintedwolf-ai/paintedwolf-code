#[cfg(target_os = "macos")]
fn main() {
    painted_wolf_code_lib::verify_macos_quit_dialog_on_main_thread();
}

#[cfg(not(target_os = "macos"))]
fn main() {}
