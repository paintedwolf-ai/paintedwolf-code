use super::*;

const TARGET: &str = "https://downloads.paintedwolf.ai/latest.json";

fn reply(proxy: serde_json::Value) -> Vec<u8> {
    serde_json::to_vec(
        &serde_json::json!({"format_version": 1, "target": TARGET, "proxy_url": proxy}),
    )
    .unwrap()
}

#[test]
fn response_requires_exact_protocol_target_and_explicit_direct_result() {
    assert_eq!(
        decode(&reply(serde_json::Value::Null), TARGET).unwrap(),
        None
    );
    let proxy = "http://alice:private-secret@proxy.example:3128";
    assert_eq!(
        decode(&reply(proxy.into()), TARGET).unwrap().as_deref(),
        Some(proxy)
    );
    assert_eq!(
        decode(&reply(proxy.into()), "https://other.example/"),
        Err(ProxyError::InvalidReply)
    );
    for raw in [
        b"{}".as_slice(),
        br#"{"format_version":1,"target":"x"}"#,
        b"[]",
        b"null",
    ] {
        assert_eq!(decode(raw, TARGET), Err(ProxyError::InvalidReply));
    }
    // Single-field mutations against an otherwise-valid envelope isolate each check.
    let wrong_version = serde_json::to_vec(&serde_json::json!({
        "format_version": 2,
        "target": TARGET,
        "proxy_url": serde_json::Value::Null,
    }))
    .unwrap();
    assert_eq!(decode(&wrong_version, TARGET), Err(ProxyError::InvalidReply));
    let missing_proxy_url = serde_json::to_vec(&serde_json::json!({
        "format_version": 1,
        "target": TARGET,
    }))
    .unwrap();
    assert_eq!(
        decode(&missing_proxy_url, TARGET),
        Err(ProxyError::InvalidReply)
    );
    for endpoint in [
        "file:///secret",
        "ftp://proxy.example/",
        "http://proxy.example/path",
        "http://proxy.example/?secret=yes",
    ] {
        assert_eq!(
            decode(&reply(endpoint.into()), TARGET),
            Err(ProxyError::EndpointUnsupported)
        );
    }
    for endpoint in [
        "socks5://proxy.example:1080",
        "socks5h://proxy.example:1080",
        "https://proxy.example:443",
    ] {
        assert!(decode(&reply(endpoint.into()), TARGET).unwrap().is_some());
    }
}

#[test]
fn policy_errors_are_actionable_and_never_contain_credentials() {
    let raw = serde_json::to_vec(&serde_json::json!({"format_version": 1, "target": TARGET,
        "proxy_url": null, "error_code": "automatic_proxy_unsupported"}))
    .unwrap();
    let error = decode(&raw, TARGET).unwrap_err();
    assert_eq!(error, ProxyError::AutomaticUnsupported);
    let mut value: serde_json::Value = serde_json::from_slice(&raw).unwrap();
    value["proxy_url"] = "http://alice:private-secret@proxy.example:3128".into();
    let error = decode(&serde_json::to_vec(&value).unwrap(), TARGET).unwrap_err();
    assert_eq!(error, ProxyError::InvalidReply);
    assert!(!error.to_string().contains("private-secret"));
}

fn fixture(script: &str) -> tokio::process::Command {
    let mut command = tokio::process::Command::new("/bin/sh");
    command.args(["-c", script]);
    command
}

#[tokio::test]
async fn bounded_child_pipe_handles_direct_policy_failure_and_excess_output() {
    let mut command = fixture("cat >/dev/null; printf '%s' \"$PW_PROXY_TEST_REPLY\"");
    command.env(
        "PW_PROXY_TEST_REPLY",
        String::from_utf8(reply(serde_json::Value::Null)).unwrap(),
    );
    assert_eq!(exchange(command, TARGET).await.unwrap(), None);
    assert_eq!(
        exchange(fixture("cat >/dev/null; exit 2"), TARGET).await,
        Err(ProxyError::HelperUnavailable)
    );
    // Valid JSON envelope padded past OUTPUT_LIMIT proves the size cap rejects even well-formed JSON.
    let mut padded_valid = String::from(r#"{"format_version":1,"target":""#);
    padded_valid.push_str(TARGET);
    padded_valid.push_str(r#"","proxy_url":null"#);
    padded_valid.push_str(&" ".repeat(OUTPUT_LIMIT as usize + 128));
    padded_valid.push('}');
    assert!(decode(padded_valid.as_bytes(), TARGET).is_ok());
    let mut oversized_cmd = fixture("cat >/dev/null; printf '%s' \"$PW_PROXY_TEST_REPLY\"");
    oversized_cmd.env("PW_PROXY_TEST_REPLY", padded_valid);
    assert_eq!(
        exchange(oversized_cmd, TARGET).await,
        Err(ProxyError::InvalidReply)
    );
}

#[tokio::test]
async fn unavailable_or_overdue_child_never_becomes_direct() {
    assert_eq!(
        exchange(
            tokio::process::Command::new("/nonexistent-paintedwolf-proxy-fixture"),
            TARGET
        )
        .await,
        Err(ProxyError::HelperUnavailable)
    );
    assert_eq!(
        exchange(fixture("cat >/dev/null; exec sleep 30"), TARGET).await,
        Err(ProxyError::HelperUnavailable)
    );
}

#[tokio::test]
async fn selected_authenticated_proxy_is_used_for_the_effective_target() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let origin = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    origin.set_nonblocking(true).unwrap();
    let port = origin.local_addr().unwrap().port();
    let target = format!("http://127.0.0.1:{port}/latest.json");
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let proxy = format!("http://alice:secret@{}", listener.local_addr().unwrap());

    // Exercise the helper exchange boundary (verifying subcommand + JSON request) and production client builder.
    let capture_dir = crate::test_support::TempDir::new("linux-proxy-helper");
    let req_file = capture_dir.join("request.json");
    let arg_file = capture_dir.join("arg.txt");
    let mut helper = fixture("printf '%s' \"$1\" > \"$PW_ARG_FILE\"; cat > \"$PW_REQ_FILE\"; printf '%s' \"$PW_PROXY_TEST_REPLY\"");
    helper
        .arg("--")
        .env("PW_ARG_FILE", &arg_file)
        .env("PW_REQ_FILE", &req_file)
        .env(
            "PW_PROXY_TEST_REPLY",
            serde_json::to_string(&serde_json::json!({
                "format_version": 1, "target": target, "proxy_url": proxy,
            }))
            .unwrap(),
        );
    let selected = exchange(helper, &target).await.unwrap();
    assert_eq!(selected.as_deref(), Some(proxy.as_str()));
    assert_eq!(std::fs::read_to_string(&arg_file).unwrap(), "internal-system-proxy");
    let sent_req: serde_json::Value =
        serde_json::from_slice(&std::fs::read(&req_file).unwrap()).unwrap();
    assert_eq!(
        sent_req,
        serde_json::json!({"format_version": 1, "target": target})
    );

    let request_line = format!("GET {target} HTTP/1.1");
    let server = tokio::spawn(async move {
        let (mut stream, _) = listener.accept().await.unwrap();
        let mut request = [0; 8192];
        let mut used = 0;
        while !request[..used].ends_with(b"\r\n\r\n") {
            let count = stream.read(&mut request[used..]).await.unwrap();
            assert!(count > 0, "incomplete proxy request headers");
            used += count;
        }
        let mut lines = std::str::from_utf8(&request[..used]).unwrap().lines();
        assert_eq!(lines.next(), Some(request_line.as_str()));
        assert!(lines.any(|line| {
            line.split_once(':').is_some_and(|(name, value)| {
                name.eq_ignore_ascii_case("proxy-authorization")
                    && value.trim() == "Basic YWxpY2U6c2VjcmV0"
            })
        }));
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
            .await
            .unwrap();
    });
    let client =
        crate::http_transport::build_update_client(std::time::Duration::from_secs(10), selected)
            .unwrap();
    let response = client.get(&target).send().await.unwrap();
    assert_eq!(response.text().await.unwrap(), "ok");
    server.await.unwrap();
    assert_eq!(
        origin.accept().unwrap_err().kind(),
        std::io::ErrorKind::WouldBlock
    );

    // Direct control: null proxy_url routes directly to the origin server.
    let direct_listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let direct_target = format!("http://{}/latest.json", direct_listener.local_addr().unwrap());
    let direct_server = tokio::spawn(async move {
        let (mut stream, _) = direct_listener.accept().await.unwrap();
        let mut request = [0; 4096];
        let _ = stream.read(&mut request).await.unwrap();
        stream
            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 6\r\nConnection: close\r\n\r\ndirect")
            .await
            .unwrap();
    });
    let mut direct_helper = fixture("cat >/dev/null; printf '%s' \"$PW_PROXY_TEST_REPLY\"");
    direct_helper.env(
        "PW_PROXY_TEST_REPLY",
        serde_json::to_string(&serde_json::json!({
            "format_version": 1, "target": direct_target, "proxy_url": serde_json::Value::Null,
        }))
        .unwrap(),
    );
    let direct_proxy = exchange(direct_helper, &direct_target).await.unwrap();
    assert_eq!(direct_proxy, None);
    let direct_client =
        crate::http_transport::build_update_client(std::time::Duration::from_secs(10), direct_proxy)
            .unwrap();
    let direct_resp = direct_client.get(&direct_target).send().await.unwrap();
    assert_eq!(direct_resp.text().await.unwrap(), "direct");
    direct_server.await.unwrap();

    // Failed proxy lookup never falls back to connecting directly to the origin.
    let failed_origin = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    failed_origin.set_nonblocking(true).unwrap();
    let failed_target = format!(
        "http://{}/latest.json",
        failed_origin.local_addr().unwrap()
    );
    let lookup_err = exchange(fixture("cat >/dev/null; exit 2"), &failed_target)
        .await
        .unwrap_err();
    assert_eq!(lookup_err, ProxyError::HelperUnavailable);
    assert_eq!(
        failed_origin.accept().unwrap_err().kind(),
        std::io::ErrorKind::WouldBlock
    );
}
