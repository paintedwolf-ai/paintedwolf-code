//! Wheel glides for every window of the app, reported to Den for scroll diagnostics.

use tauri::AppHandle;

/// Host event carrying one finished glide, for scroll diagnostics.
pub const GLIDE_EVENT: &str = "wheel://glide";

/// Installs wheel smoothing for every window of the app.
pub fn setup(app: AppHandle) -> Result<(), String> {
    #[cfg(target_os = "macos")]
    {
        use tauri::Emitter;
        wheel_glide::install(std::rc::Rc::new(move |report| {
            let _ = app.emit(GLIDE_EVENT, &report);
        }))
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = app;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::GLIDE_EVENT;
    use wheel_glide::glide::{GlideOutcome, GlideReport};

    #[test]
    fn glide_event_name_matches_shared_fixture() {
        let fixture: serde_json::Value =
            serde_json::from_str(include_str!("../../shared/wheel-glide-event.json"))
                .expect("parse shared wheel-glide-event.json");
        assert_eq!(
            fixture["event"].as_str(),
            Some(GLIDE_EVENT),
            "GLIDE_EVENT must match lycaon-den/shared/wheel-glide-event.json"
        );
        let report = GlideReport {
            requested_x: 0.0,
            requested_y: -40.0024,
            emitted_x: 0,
            emitted_y: -40,
            notches: 1,
            duration_ms: 183.6,
            outcome: GlideOutcome::Landed,
        };
        let got = serde_json::to_value(&report).expect("serialize GlideReport");
        assert_eq!(
            got, fixture["samplePayload"],
            "GlideReport JSON fields must match lycaon-den/shared/wheel-glide-event.json"
        );
    }
}
