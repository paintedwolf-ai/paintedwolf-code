//! Native external-file attachment snapshots.

use std::fs::{self, File};
use std::path::PathBuf;

use serde::{Deserialize, Serialize};

use crate::sidecar::{SidecarInfo, SidecarState};
use crate::sidecar::daemon::attach_existing_daemon;

#[derive(Debug, Clone, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct ImportedAttachmentReceipt {
    pub blob_id: String,
    pub filename: String,
    pub mime: String,
    pub kind: String,
    pub bytes: i64,
    /// What the host's decoder read from a video; present only on video receipts.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub video: Option<ImportedVideoFacts>,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct ImportedVideoFacts {
    pub duration_ms: f64,
    pub width: i64,
    pub height: i64,
}

#[derive(Debug, Clone, Serialize)]
pub struct AttachmentImportError {
    pub code: String,
    pub message: String,
    #[serde(skip)]
    pub(crate) http_status: Option<u16>,
}

impl AttachmentImportError {
    fn new(code: &str, message: impl Into<String>) -> Self {
        Self {
            code: code.to_string(),
            message: message.into(),
            http_status: None,
        }
    }

    fn with_http_status(mut self, status: u16) -> Self {
        self.http_status = Some(status);
        self
    }
}

#[derive(Debug, PartialEq, Eq)]
enum ImportSourceError {
    InvalidPath(String),
    NotRegularFile,
    Io(String),
}

impl std::fmt::Display for ImportSourceError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::InvalidPath(msg) => f.write_str(msg),
            Self::NotRegularFile => f.write_str("attachment import source is not a regular file"),
            Self::Io(msg) => f.write_str(msg),
        }
    }
}

#[derive(Deserialize)]
struct SidecarErrorBody {
    code: String,
    message: String,
}

/// Stream a native drop into the active project's attachment store.
#[tauri::command]
pub async fn import_external_attachment(
    state: tauri::State<'_, SidecarState>,
    project_id: String,
    abs_path: String,
) -> Result<ImportedAttachmentReceipt, AttachmentImportError> {
    let sidecar = active_sidecar(&state)?;
    tauri::async_runtime::spawn_blocking(move || {
        import_external_attachment_at(sidecar, &project_id, &abs_path)
    })
    .await
    .map_err(|e| {
        AttachmentImportError::new(
            "attachment_unavailable",
            format!("attachment import did not complete: {e}"),
        )
    })?
}

fn active_sidecar(state: &SidecarState) -> Result<SidecarInfo, AttachmentImportError> {
    if let Some(info) = state.cached_info() {
        return Ok(info);
    }
    attach_existing_daemon()
        .map_err(|e| AttachmentImportError::new("attachment_unavailable", e))?
        .ok_or_else(|| {
            AttachmentImportError::new(
                "attachment_unavailable",
                "attachment import requires a running sidecar",
            )
        })
}

fn import_external_attachment_at(
    sidecar: SidecarInfo,
    project_id: &str,
    abs_path: &str,
) -> Result<ImportedAttachmentReceipt, AttachmentImportError> {
    let source = import_source(abs_path)
        .map_err(|e| AttachmentImportError::new("attachment_not_found", e.to_string()))?;
    let filename = source_filename(abs_path)
        .map_err(|e| AttachmentImportError::new("attachment_not_found", e))?;
    let file = File::open(&source).map_err(|e| {
        AttachmentImportError::new("attachment_not_found", format!("open import source: {e}"))
    })?;
    let url = attachment_upload_url(&sidecar, project_id, &filename);
    let response = ureq::post(&url)
        .set("Authorization", &format!("Bearer {}", sidecar.api_token))
        .set("Content-Type", "application/octet-stream")
        .send(file);
    match response {
        Ok(response) => serde_json::from_reader(response.into_reader()).map_err(|e| {
            AttachmentImportError::new(
                "attachment_unavailable",
                format!("decode attachment receipt: {e}"),
            )
        }),
        Err(ureq::Error::Status(status, response)) => {
            let body = response.into_string().unwrap_or_default();
            Err(upload_response_error(status, &body))
        }
        Err(err) => Err(AttachmentImportError::new(
            "attachment_unavailable",
            format!("attachment upload failed: {err}"),
        )),
    }
}

fn upload_response_error(status: u16, body: &str) -> AttachmentImportError {
    match serde_json::from_str::<SidecarErrorBody>(body) {
        Ok(error) => {
            AttachmentImportError::new(&error.code, error.message).with_http_status(status)
        }
        Err(_) => AttachmentImportError::new(
            "attachment_unavailable",
            format!("attachment upload failed ({status})"),
        )
        .with_http_status(status),
    }
}

fn attachment_upload_url(sidecar: &SidecarInfo, project_id: &str, filename: &str) -> String {
    format!(
        "http://127.0.0.1:{}/v1/projects/{}/attachments?filename={}",
        sidecar.port,
        percent_encode(project_id.trim()),
        percent_encode(filename),
    )
}

fn import_source(abs_path: &str) -> Result<PathBuf, ImportSourceError> {
    let path = absolute_path(abs_path).map_err(ImportSourceError::InvalidPath)?;
    let meta = fs::symlink_metadata(&path)
        .map_err(|e| ImportSourceError::Io(format!("inspect import source: {e}")))?;
    let target = if meta.is_symlink() {
        fs::canonicalize(&path)
            .map_err(|e| ImportSourceError::Io(format!("resolve import source: {e}")))?
    } else {
        path
    };
    if !fs::metadata(&target)
        .map_err(|e| ImportSourceError::Io(format!("inspect import source: {e}")))?
        .is_file()
    {
        return Err(ImportSourceError::NotRegularFile);
    }
    Ok(target)
}

fn source_filename(abs_path: &str) -> Result<String, String> {
    absolute_path(abs_path)?
        .file_name()
        .and_then(|name| name.to_str())
        .filter(|name| !name.trim().is_empty())
        .map(str::to_owned)
        .ok_or_else(|| "attachment import source has no usable filename".to_string())
}

fn absolute_path(raw: &str) -> Result<PathBuf, String> {
    if raw.trim().is_empty() {
        return Err("attachment import source path is required".to_string());
    }
    let path = PathBuf::from(raw);
    if !path.is_absolute() {
        return Err("attachment import source path must be absolute".to_string());
    }
    Ok(path)
}

fn percent_encode(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for byte in value.bytes() {
        if byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.' | b'~') {
            out.push(byte as char);
        } else {
            out.push('%');
            out.push(hex(byte >> 4));
            out.push(hex(byte & 0x0f));
        }
    }
    out
}

fn hex(nibble: u8) -> char {
    match nibble {
        0..=9 => (b'0' + nibble) as char,
        _ => (b'A' + nibble - 10) as char,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;

    #[test]
    fn upload_errors_preserve_the_hosts_structured_reason() {
        for code in [
            "unauthorized",
            "project_not_found",
            "attachment_too_large",
            "internal_error",
        ] {
            let body =
                serde_json::json!({"code": code, "message": "Host explanation"}).to_string();
            for status in [400, 401, 404, 500] {
                let error = upload_response_error(status, &body);
                assert_eq!(error.code, code);
                assert_eq!(error.message, "Host explanation");
            }
        }
    }

    #[test]
    fn import_source_preserves_trailing_whitespace_without_substituting_trimmed_sibling() {
        let dir = TempDir::new("ext-import-exact");
        let plain = dir.path().join("report");
        let trailing = dir.path().join("report ");
        fs::write(&plain, b"plain-payload").expect("write plain");
        fs::write(&trailing, b"trailing-payload").expect("write trailing");

        let resolved_plain = import_source(&plain.to_string_lossy()).expect("resolve plain");
        let resolved_trailing = import_source(&trailing.to_string_lossy()).expect("resolve trailing");
        assert_eq!(resolved_plain, plain);
        assert_eq!(resolved_trailing, trailing);
        assert_eq!(fs::read(&resolved_plain).expect("read plain"), b"plain-payload");
        assert_eq!(fs::read(&resolved_trailing).expect("read trailing"), b"trailing-payload");
        assert_eq!(source_filename(&trailing.to_string_lossy()).expect("filename"), "report ");

        // When only the trimmed sibling exists, requesting the trailing-space path must fail.
        let only_dir = TempDir::new("ext-import-only-plain");
        fs::write(only_dir.path().join("report"), b"only-plain").expect("write only plain");
        let missing = only_dir.path().join("report ");
        assert!(import_source(&missing.to_string_lossy()).is_err());
    }

    #[test]
    fn upload_preserves_trailing_space_bytes_and_filename_via_disposable_receiver() {
        use std::io::{Read, Write};
        use std::net::TcpListener;
        use std::sync::mpsc;

        let dir = TempDir::new("ext-import-upload-exact");
        let plain = dir.path().join("brief.pdf");
        let trailing = dir.path().join("brief.pdf ");
        fs::write(&plain, b"%PDF-1.4\nplain-neighbour").expect("write plain");
        fs::write(&trailing, b"%PDF-1.4\ntrailing-target").expect("write trailing");

        let listener = TcpListener::bind("127.0.0.1:0").expect("bind disposable receiver");
        let port = listener.local_addr().expect("receiver addr").port();
        let (tx, rx) = mpsc::channel::<(String, Vec<u8>)>();

        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().expect("accept upload");
            let mut raw = Vec::new();
            let mut header_end = None;
            let mut buf = [0u8; 4096];
            while header_end.is_none() {
                let n = stream.read(&mut buf).expect("read request headers");
                if n == 0 {
                    break;
                }
                raw.extend_from_slice(&buf[..n]);
                header_end = raw.windows(4).position(|w| w == b"\r\n\r\n");
            }
            let header_end = header_end.expect("HTTP header boundary");
            let headers_str = String::from_utf8_lossy(&raw[..header_end]).to_string();
            let request_line = headers_str.lines().next().unwrap_or_default().to_string();
            let is_chunked = headers_str.lines().any(|line| {
                let Some((k, v)) = line.split_once(':') else {
                    return false;
                };
                k.eq_ignore_ascii_case("transfer-encoding")
                    && v.to_ascii_lowercase().contains("chunked")
            });
            let mut rest = raw[header_end + 4..].to_vec();
            let body = if is_chunked {
                let mut decoded = Vec::new();
                let mut pos = 0usize;
                loop {
                    while !rest[pos..].windows(2).any(|w| w == b"\r\n") {
                        let n = stream.read(&mut buf).expect("read chunk header");
                        if n == 0 {
                            break;
                        }
                        rest.extend_from_slice(&buf[..n]);
                    }
                    let line_rel = rest[pos..]
                        .windows(2)
                        .position(|w| w == b"\r\n")
                        .expect("chunk size CRLF");
                    let size_str = std::str::from_utf8(&rest[pos..pos + line_rel])
                        .expect("chunk size utf8")
                        .split(';')
                        .next()
                        .unwrap_or("")
                        .trim();
                    let chunk_size =
                        usize::from_str_radix(size_str, 16).expect("parse chunk size");
                    pos += line_rel + 2;
                    if chunk_size == 0 {
                        break;
                    }
                    while rest.len() < pos + chunk_size + 2 {
                        let n = stream.read(&mut buf).expect("read chunk data");
                        if n == 0 {
                            break;
                        }
                        rest.extend_from_slice(&buf[..n]);
                    }
                    decoded.extend_from_slice(&rest[pos..pos + chunk_size]);
                    pos += chunk_size + 2;
                }
                decoded
            } else {
                let content_len: usize = headers_str
                    .lines()
                    .find_map(|line| {
                        let (k, v) = line.split_once(':')?;
                        if k.eq_ignore_ascii_case("content-length") {
                            v.trim().parse().ok()
                        } else {
                            None
                        }
                    })
                    .unwrap_or(0);
                while rest.len() < content_len {
                    let n = stream.read(&mut buf).expect("read request body");
                    if n == 0 {
                        break;
                    }
                    rest.extend_from_slice(&buf[..n]);
                }
                rest.truncate(content_len);
                rest
            };
            let resp_body = serde_json::json!({
                "blob_id": "blob-trailing-1",
                "filename": "brief.pdf ",
                "mime": "application/pdf",
                "kind": "document",
                "bytes": body.len() as i64,
            })
            .to_string();
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                resp_body.len(),
                resp_body
            );
            stream.write_all(resp.as_bytes()).expect("write response");
            let _ = tx.send((request_line, body));
        });

        let sidecar = SidecarInfo {
            port,
            api_token: "test-token".to_string(),
            generation: 1,
        };
        let receipt = import_external_attachment_at(
            sidecar.clone(),
            "proj-1",
            &trailing.to_string_lossy(),
        )
        .expect("upload trailing-space file");
        let (request_line, uploaded_bytes) = rx.recv().expect("receive captured upload");
        server.join().expect("join disposable receiver");

        assert!(
            request_line.contains("/v1/projects/proj-1/attachments?filename=brief.pdf%20 "),
            "unexpected upload request line: {request_line}"
        );
        assert_eq!(uploaded_bytes, b"%PDF-1.4\ntrailing-target");
        assert_eq!(receipt.filename, "brief.pdf ");
        assert_eq!(receipt.bytes, b"%PDF-1.4\ntrailing-target".len() as i64);

        // When only the trimmed sibling exists, upload must fail before contacting any receiver.
        let only_dir = TempDir::new("ext-import-upload-missing");
        fs::write(only_dir.path().join("brief.pdf"), b"%PDF-1.4\nonly-plain").expect("write only");
        let missing = only_dir.path().join("brief.pdf ");
        let err = import_external_attachment_at(sidecar, "proj-1", &missing.to_string_lossy())
            .expect_err("missing trailing-space file must not substitute trimmed sibling");
        assert_eq!(err.code, "attachment_not_found");
    }

    #[test]
    fn unreadable_error_responses_report_availability_without_inventing_a_file_rejection() {
        for status in [400, 500] {
            let error = upload_response_error(status, "not a host error envelope");
            assert_eq!(error.code, "attachment_unavailable");
            assert_eq!(error.http_status, Some(status));
        }
    }

    #[test]
    fn import_source_resolves_a_file_but_refuses_a_folder() {
        let dir = TempDir::new("external-attachment");
        let file = dir.path().join("brief.txt");
        fs::write(&file, b"snapshot").expect("write import fixture");

        assert_eq!(
            import_source(&file.to_string_lossy()).expect("resolve file"),
            file
        );
        let err = import_source(&dir.path().to_string_lossy()).expect_err("folder must refuse");
        assert_eq!(err, ImportSourceError::NotRegularFile);
    }

    #[test]
    fn filename_and_url_encoding_never_preserve_a_source_path() {
        assert_eq!(
            source_filename("/outside/brief report.txt").expect("filename"),
            "brief report.txt"
        );
        assert_eq!(
            percent_encode("brief report.txt?x=1"),
            "brief%20report.txt%3Fx%3D1"
        );
        assert_eq!(percent_encode("project/a"), "project%2Fa");
        let url = attachment_upload_url(
            &SidecarInfo {
                port: 8123,
                api_token: "not-in-url".to_string(),
                generation: 1,
            },
            "project-1",
            "brief report.txt",
        );
        assert_eq!(
            url,
            "http://127.0.0.1:8123/v1/projects/project-1/attachments?filename=brief%20report.txt"
        );
        assert!(
            !url.contains("/outside/"),
            "source path leaked into upload URL"
        );
    }
}
