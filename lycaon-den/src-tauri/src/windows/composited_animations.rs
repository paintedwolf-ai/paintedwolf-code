//! The calling window's composited animations, read for Den's perf capture.

use composite_layers::Composite;

/// Reads the web view of the window that asks, so the facts share the page
/// coordinates of the Den instance comparing them.
#[tauri::command]
pub async fn composited_animations(window: tauri::WebviewWindow) -> Result<Composite, String> {
    #[cfg(target_os = "macos")]
    {
        let (reply, receiver) = tokio::sync::oneshot::channel();
        window
            .with_webview(move |view| {
                // SAFETY: on macOS the platform view is the window's live WKWebView,
                // and this closure runs on the main thread that owns it.
                let web: &objc2_web_kit::WKWebView = unsafe { &*view.inner().cast() };
                let _ = reply.send(composite_layers::read(web));
            })
            .map_err(|error| error.to_string())?;
        receiver.await.map_err(|_| "web view closed".to_string())
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = window;
        Ok(Composite::Unsupported)
    }
}
