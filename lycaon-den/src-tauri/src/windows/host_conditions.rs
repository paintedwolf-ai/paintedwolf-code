//! The calling window's and the machine's conditions, read once per spinner record
//! for Den's perf capture.

use host_conditions::HostConditions;

#[tauri::command]
pub async fn host_conditions(window: tauri::WebviewWindow) -> Result<HostConditions, String> {
    #[cfg(target_os = "macos")]
    {
        let (reply, receiver) = tokio::sync::oneshot::channel();
        window
            .with_webview(move |view| {
                // SAFETY: on macOS the platform view is the window's live WKWebView,
                // and this closure runs on the main thread that owns it.
                let web: &objc2_web_kit::WKWebView = unsafe { &*view.inner().cast() };
                let _ = reply.send(web.window().map(|window| host_conditions::read(&window)));
            })
            .map_err(|error| error.to_string())?;
        receiver
            .await
            .map_err(|_| "web view closed".to_string())?
            .ok_or_else(|| "web view has no window".to_string())
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = window;
        Ok(HostConditions::Unsupported)
    }
}
