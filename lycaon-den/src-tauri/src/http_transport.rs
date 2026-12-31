pub(crate) fn client_builder() -> reqwest::ClientBuilder {
    let _ = rustls::crypto::ring::default_provider().install_default();
    reqwest::Client::builder()
}

#[cfg(target_os = "linux")]
mod linux_proxy;
pub(crate) mod retry;

/// Redirects are refused so the decision and any credentials stay bound to target.
pub(crate) async fn update_client(
    target: &str,
    timeout: std::time::Duration,
) -> Result<reqwest::Client, String> {
    #[cfg(target_os = "linux")]
    let proxy = linux_proxy::resolve(target)
        .await
        .map_err(|error| error.to_string())?;
    #[cfg(not(target_os = "linux"))]
    let proxy: Option<String> = {
        let _ = target;
        None
    };
    build_update_client(timeout, proxy)
}

pub(crate) fn build_update_client(
    timeout: std::time::Duration,
    proxy: Option<String>,
) -> Result<reqwest::Client, String> {
    let builder = client_builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .timeout(timeout);
    let builder = match proxy {
        None => builder,
        Some(endpoint) => builder.proxy(
            reqwest::Proxy::all(endpoint)
                .map_err(|_| "The configured update proxy is unsupported".to_owned())?,
        ),
    };
    builder
        .build()
        .map_err(|_| "The update transport could not be initialized".to_owned())
}
