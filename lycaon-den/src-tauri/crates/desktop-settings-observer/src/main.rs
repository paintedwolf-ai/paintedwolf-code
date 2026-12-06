#[cfg(target_os = "linux")]
mod file_chooser_portal;
#[cfg(target_os = "linux")]
mod portal;

fn main() {
    let args: Vec<_> = std::env::args_os().collect();
    #[cfg(target_os = "linux")]
    match args.as_slice() {
        [_] => {
            if desktop_settings_observer::harden().is_err() || portal::run().is_err() {
                std::process::exit(1);
            }
        }
        [_, flag] if flag == desktop_settings_observer::file_chooser::FILE_CHOOSER_FLAG => {
            if desktop_settings_observer::harden().is_err() || file_chooser_portal::run().is_err() {
                std::process::exit(1);
            }
        }
        _ => std::process::exit(2),
    }
    #[cfg(not(target_os = "linux"))]
    {
        let _ = args;
        std::process::exit(2);
    }
}
