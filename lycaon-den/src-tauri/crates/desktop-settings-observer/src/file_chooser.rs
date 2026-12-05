//! Bounded request/response protocol for the Linux desktop file chooser portal helper.
use serde::{Deserialize, Serialize};
use std::io::{self, BufRead, Read, Write};
use std::path::Path;

pub const FILE_CHOOSER_FLAG: &str = "--file-chooser";
pub const MAX_CHOOSER_FRAME: usize = 16 * 1024;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FileChooserRequest {
    pub schema_version: u8,
    pub parent_window: String,
    pub title: String,
    pub target: FileChooserTarget,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum FileChooserTarget {
    Folder,
    File {
        filter: Option<FileChooserFilter>,
    },
    Save {
        file_name: String,
    },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FileChooserFilter {
    pub name: String,
    pub extensions: Vec<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum FileChooserStatus {
    Selected,
    Cancelled,
    Unavailable,
    Denied,
    Disconnected,
    Failed,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FileChooserResponse {
    pub schema_version: u8,
    pub status: FileChooserStatus,
    pub path: Option<String>,
    pub detail: Option<String>,
}

fn bounded_text(value: &str, max: usize) -> bool {
    value.len() <= max && !value.contains('\0')
}

impl FileChooserRequest {
    pub fn validate(&self) -> io::Result<()> {
        if self.schema_version != 1
            || !bounded_text(&self.parent_window, 256)
            || self.parent_window.contains('\n')
            || !bounded_text(&self.title, 1024)
        {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "invalid file chooser request",
            ));
        }
        match &self.target {
            FileChooserTarget::Folder => Ok(()),
            FileChooserTarget::Save { file_name } => {
                if file_name.is_empty()
                    || !bounded_text(file_name, 1024)
                    || Path::new(file_name).file_name().and_then(|n| n.to_str())
                        != Some(file_name.as_str())
                {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "invalid file chooser save name",
                    ));
                }
                Ok(())
            }
            FileChooserTarget::File { filter: Some(filter) } => {
                if !bounded_text(&filter.name, 1024)
                    || filter.extensions.len() > 32
                    || filter.extensions.iter().any(|ext| {
                        ext.is_empty()
                            || ext.len() > 64
                            || !ext
                                .bytes()
                                .all(|b| b.is_ascii_alphanumeric() || b".-_".contains(&b))
                    })
                {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "invalid file chooser filter",
                    ));
                }
                Ok(())
            }
            FileChooserTarget::File { filter: None } => Ok(()),
        }
    }

    pub fn write(&self, output: &mut impl Write) -> io::Result<()> {
        self.validate()?;
        write_line(self, output, "oversized file chooser request")
    }
}

impl FileChooserResponse {
    pub fn selected(path: String) -> Self {
        Self {
            schema_version: 1,
            status: FileChooserStatus::Selected,
            path: Some(path),
            detail: None,
        }
    }

    pub fn cancelled() -> Self {
        Self {
            schema_version: 1,
            status: FileChooserStatus::Cancelled,
            path: None,
            detail: None,
        }
    }

    pub fn failure(status: FileChooserStatus, detail: impl Into<String>) -> Self {
        let mut text = detail.into();
        text.retain(|c| c != '\0' && c != '\r' && c != '\n');
        text.truncate(512);
        Self {
            schema_version: 1,
            status,
            path: None,
            detail: (!text.is_empty()).then_some(text),
        }
    }

    pub fn validate(&self) -> io::Result<()> {
        if self.schema_version != 1 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "invalid file chooser response version",
            ));
        }
        let path_ok = match (self.status, self.path.as_deref()) {
            (FileChooserStatus::Selected, Some(p)) => {
                !p.is_empty() && bounded_text(p, 4096) && Path::new(p).is_absolute()
            }
            (FileChooserStatus::Selected, None) => false,
            (_, None) => true,
            (_, Some(_)) => false,
        };
        let detail_ok = match (self.status, self.detail.as_deref()) {
            (FileChooserStatus::Selected | FileChooserStatus::Cancelled, Some(_)) => false,
            (_, Some(d)) => bounded_text(d, 512),
            (_, None) => true,
        };
        if !path_ok || !detail_ok {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "invalid file chooser response",
            ));
        }
        Ok(())
    }

    pub fn write(&self, output: &mut impl Write) -> io::Result<()> {
        self.validate()?;
        write_line(self, output, "oversized file chooser response")
    }
}

fn write_line(value: &impl Serialize, output: &mut impl Write, error: &str) -> io::Result<()> {
    let raw = serde_json::to_vec(value)?;
    if raw.len() + 1 > MAX_CHOOSER_FRAME {
        return Err(io::Error::new(io::ErrorKind::InvalidData, error));
    }
    output.write_all(&raw)?;
    output.write_all(b"\n")?;
    output.flush()
}

fn read_line(input: &mut impl BufRead, label: &str) -> io::Result<Vec<u8>> {
    let mut raw = Vec::new();
    let count = input
        .take((MAX_CHOOSER_FRAME + 1) as u64)
        .read_until(b'\n', &mut raw)?;
    if count == 0 || count > MAX_CHOOSER_FRAME || raw.last() != Some(&b'\n') {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("unbounded or missing {label}"),
        ));
    }
    Ok(raw)
}

pub fn read_request(input: &mut impl BufRead) -> io::Result<FileChooserRequest> {
    let raw = read_line(input, "file chooser request")?;
    let request: FileChooserRequest = serde_json::from_slice(&raw)?;
    request.validate()?;
    Ok(request)
}

pub fn read_response(input: &mut impl BufRead) -> io::Result<FileChooserResponse> {
    let raw = read_line(input, "file chooser response")?;
    let response: FileChooserResponse = serde_json::from_slice(&raw)?;
    response.validate()?;
    Ok(response)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn request_roundtrip_and_validation() {
        let req = FileChooserRequest {
            schema_version: 1,
            parent_window: "x11:0x1234".into(),
            title: "Open a folder".into(),
            target: FileChooserTarget::Folder,
        };
        let mut raw = Vec::new();
        req.write(&mut raw).unwrap();
        assert_eq!(read_request(&mut Cursor::new(&raw)).unwrap(), req);

        let bad_save = FileChooserRequest {
            target: FileChooserTarget::Save {
                file_name: "../escape.txt".into(),
            },
            ..req.clone()
        };
        assert!(bad_save.validate().is_err());

        let bad_filter = FileChooserRequest {
            target: FileChooserTarget::File {
                filter: Some(FileChooserFilter {
                    name: "Bad".into(),
                    extensions: vec!["*.txt".into()],
                }),
            },
            ..req
        };
        assert!(bad_filter.validate().is_err());
    }

    #[test]
    fn response_roundtrip_and_invariants() {
        let sel = FileChooserResponse::selected("/tmp/work".into());
        let mut raw = Vec::new();
        sel.write(&mut raw).unwrap();
        assert_eq!(read_response(&mut Cursor::new(&raw)).unwrap(), sel);

        let cancel = FileChooserResponse::cancelled();
        raw.clear();
        cancel.write(&mut raw).unwrap();
        assert_eq!(read_response(&mut Cursor::new(&raw)).unwrap(), cancel);

        let unavail = FileChooserResponse::failure(
            FileChooserStatus::Unavailable,
            "portal service unavailable\nline2",
        );
        raw.clear();
        unavail.write(&mut raw).unwrap();
        let decoded = read_response(&mut Cursor::new(&raw)).unwrap();
        assert_eq!(decoded.status, FileChooserStatus::Unavailable);
        assert_eq!(
            decoded.detail.as_deref(),
            Some("portal service unavailableline2")
        );

        let rel = FileChooserResponse::selected("relative/path".into());
        assert!(rel.validate().is_err());
    }
}
