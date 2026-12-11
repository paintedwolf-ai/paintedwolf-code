//! The composited rotation at a box in the calling window's page, for Den's perf capture.

use composite_layers::{PageRect, Previous, SpinnerRotation};

/// Reads the web view of the window that asks, so `rect` is in the page
/// coordinates of the Den instance that measured it.
#[tauri::command]
pub async fn spinner_rotation(
    window: tauri::WebviewWindow,
    rect: PageRect,
    previous: Option<Previous>,
) -> Result<SpinnerRotation, String> {
    #[cfg(target_os = "macos")]
    {
        let (reply, receiver) = tokio::sync::oneshot::channel();
        window
            .with_webview(move |view| {
                // SAFETY: on macOS the platform view is the window's live WKWebView,
                // and this closure runs on the main thread that owns it.
                let web: &objc2_web_kit::WKWebView = unsafe { &*view.inner().cast() };
                let _ = reply.send(composite_layers::rotation_at(web, rect, previous));
            })
            .map_err(|error| error.to_string())?;
        receiver.await.map_err(|_| "web view closed".to_string())
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = (window, rect, previous);
        Ok(SpinnerRotation::Unsupported)
    }
}
