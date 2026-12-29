//! Pending composer state shared by workspace views.

use std::borrow::Cow;
use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{LazyLock, Mutex};

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use tauri::{AppHandle, Emitter};

const MAX_ATTACHMENTS: usize = 128;
// Bounds draft IPC allocation above the prompt policy limit.
const MAX_DRAFT_TRANSPORT_BYTES: usize = 4 * 1024 * 1024;
const MAX_ATTACHMENTS_JSON_BYTES: usize = 64 * 1024 * 1024;

// Monotonic across document creation, mutations, and recreation so a stale
// expected_revision can never match a recreated document for the same key.
static NEXT_REVISION: AtomicU64 = AtomicU64::new(1);

fn next_revision() -> u64 {
    NEXT_REVISION.fetch_add(1, Ordering::Relaxed)
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ClearComposerDocumentOutcome {
    pub cleared: bool,
    pub document: SharedComposerDocument,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ComposerDocumentSeed {
    pub project_id: String,
    pub session_id: String,
    pub draft: String,
    pub attachments: Vec<ComposerAttachment>,
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ComposerAttachment {
    pub id: String,
    pub kind: ComposerAttachmentKind,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub project_id: Option<String>,
    #[serde(flatten)]
    pub fields: Map<String, Value>,
}

#[derive(PartialEq, Eq)]
enum ReferenceIdentity<'a> {
    PathFile {
        project_id: &'a str,
        root_id: &'a str,
        path: Cow<'a, str>,
        lines: Option<(u64, u64)>,
    },
    PathFolder {
        project_id: &'a str,
        root_id: &'a str,
        path: Cow<'a, str>,
    },
    ExternalFile {
        project_id: &'a str,
        path: &'a str,
        lines: Option<(u64, u64)>,
    },
    ExternalFolder {
        project_id: &'a str,
        path: &'a str,
    },
}

fn effective_root_relative_wire_path<'a>(path: &'a str, preserve_wire_path: bool) -> Cow<'a, str> {
    if !preserve_wire_path && path.starts_with('@') {
        Cow::Owned(format!("./{path}"))
    } else {
        Cow::Borrowed(path)
    }
}

fn positive_line_number(value: Option<&Value>) -> Option<u64> {
    let value = value?;
    if let Some(n) = value.as_u64() {
        return (n >= 1).then_some(n);
    }
    if let Some(f) = value.as_f64() {
        if f.is_finite() && f >= 1.0 {
            return Some(f.floor() as u64);
        }
    }
    None
}

fn normalized_line_range(fields: &Map<String, Value>) -> Option<(u64, u64)> {
    let start = positive_line_number(fields.get("startLine"))?;
    let end = positive_line_number(fields.get("endLine")).unwrap_or(start);
    Some(if start <= end {
        (start, end)
    } else {
        (end, start)
    })
}

fn is_absolute_external_path(path: &str) -> bool {
    if path.starts_with('/') || path.starts_with("\\\\") {
        return true;
    }
    let bytes = path.as_bytes();
    bytes.len() >= 3
        && bytes[0].is_ascii_alphabetic()
        && bytes[1] == b':'
        && matches!(bytes[2], b'\\' | b'/')
}

impl ComposerAttachment {
    fn payload_blob(&self) -> Option<&str> {
        if matches!(
            self.kind,
            ComposerAttachmentKind::Image
                | ComposerAttachmentKind::Text
                | ComposerAttachmentKind::Document
                | ComposerAttachmentKind::Video
        ) {
            self.fields
                .get("blobId")
                .and_then(Value::as_str)
                .filter(|id| !id.is_empty())
        } else {
            None
        }
    }

    fn reference_identity(&self) -> Option<ReferenceIdentity<'_>> {
        let project_id = self.project_id.as_deref()?.trim();
        let path = self.fields.get("path").and_then(Value::as_str)?;
        if project_id.is_empty() || path.is_empty() {
            return None;
        }
        let preserve_wire_path = self
            .fields
            .get("preserveWirePath")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        match self.kind {
            ComposerAttachmentKind::PathFile => Some(ReferenceIdentity::PathFile {
                project_id,
                root_id: self
                    .fields
                    .get("rootId")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .unwrap_or(""),
                path: effective_root_relative_wire_path(path, preserve_wire_path),
                lines: normalized_line_range(&self.fields),
            }),
            ComposerAttachmentKind::PathFolder => Some(ReferenceIdentity::PathFolder {
                project_id,
                root_id: self
                    .fields
                    .get("rootId")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .unwrap_or(""),
                path: effective_root_relative_wire_path(path, preserve_wire_path),
            }),
            ComposerAttachmentKind::ExternalFile => Some(ReferenceIdentity::ExternalFile {
                project_id,
                path,
                lines: normalized_line_range(&self.fields),
            }),
            ComposerAttachmentKind::ExternalFolder => {
                Some(ReferenceIdentity::ExternalFolder { project_id, path })
            }
            _ => None,
        }
    }

    fn same_attachment(&self, other: &Self) -> bool {
        self.id == other.id
            || self
                .payload_blob()
                .is_some_and(|blob| other.payload_blob() == Some(blob))
            || self
                .reference_identity()
                .is_some_and(|identity| other.reference_identity() == Some(identity))
    }
}

fn merge_attachments(held: &mut Vec<ComposerAttachment>, additions: Vec<ComposerAttachment>) {
    for attachment in additions {
        if held
            .iter()
            .any(|existing| existing.same_attachment(&attachment))
        {
            continue;
        }
        held.push(attachment);
    }
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "kebab-case")]
pub enum ComposerAttachmentKind {
    Image,
    Text,
    Document,
    Video,
    Reject,
    PathFile,
    PathFolder,
    ExternalFile,
    ExternalFolder,
    Artifact,
    SearchHit,
    Secret,
}

impl ComposerAttachmentKind {
    fn is_project_reference(&self) -> bool {
        matches!(
            self,
            Self::PathFile
                | Self::PathFolder
                | Self::ExternalFile
                | Self::ExternalFolder
                | Self::Artifact
                | Self::SearchHit
                | Self::Secret
        )
    }
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct SharedComposerDocument {
    pub project_id: String,
    pub session_id: String,
    pub draft: String,
    pub attachments: Vec<ComposerAttachment>,
    pub revision: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lease_client_id: Option<String>,
}

static DOCUMENTS: LazyLock<Mutex<HashMap<String, SharedComposerDocument>>> =
    LazyLock::new(|| Mutex::new(HashMap::new()));

fn valid_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 256
        && value
            .chars()
            .all(|ch| ch.is_ascii_alphanumeric() || matches!(ch, '-' | '_' | ':'))
}

#[derive(Debug, PartialEq, Eq)]
enum SharedComposerError {
    CrossProjectReference,
    Message(String),
}

impl std::fmt::Display for SharedComposerError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::CrossProjectReference => {
                f.write_str("shared composer reference belongs to another project")
            }
            Self::Message(msg) => f.write_str(msg),
        }
    }
}

impl From<String> for SharedComposerError {
    fn from(msg: String) -> Self {
        Self::Message(msg)
    }
}

impl From<&str> for SharedComposerError {
    fn from(msg: &str) -> Self {
        Self::Message(msg.to_owned())
    }
}

impl From<SharedComposerError> for String {
    fn from(err: SharedComposerError) -> Self {
        err.to_string()
    }
}

fn validate_seed(seed: &ComposerDocumentSeed) -> Result<(), SharedComposerError> {
    if !valid_id(&seed.project_id) || !valid_id(&seed.session_id) {
        return Err("invalid shared composer document identity".into());
    }
    validate_attachments(&seed.project_id, &seed.attachments)?;
    validate_content(&seed.draft, &seed.attachments).map_err(SharedComposerError::Message)
}

fn validate_attachments(
    project_id: &str,
    attachments: &[ComposerAttachment],
) -> Result<(), SharedComposerError> {
    for attachment in attachments {
        if !valid_id(&attachment.id)
            || attachment.name.trim().is_empty()
            || attachment.name.len() > 4096
        {
            return Err("invalid shared composer attachment".into());
        }
        if attachment.kind.is_project_reference()
            && attachment.project_id.as_deref() != Some(project_id)
        {
            return Err(SharedComposerError::CrossProjectReference);
        }
        if matches!(
            attachment.kind,
            ComposerAttachmentKind::ExternalFile | ComposerAttachmentKind::ExternalFolder
        ) {
            validate_external_reference(attachment)?;
        }
        if attachment.kind == ComposerAttachmentKind::Secret {
            validate_secret_attachment(attachment)?;
        }
    }
    Ok(())
}

fn validate_external_reference(attachment: &ComposerAttachment) -> Result<(), String> {
    let path = attachment
        .fields
        .get("path")
        .and_then(Value::as_str)
        .filter(|path| !path.trim().is_empty())
        .ok_or_else(|| "external composer reference path is required".to_string())?;
    if !is_absolute_external_path(path) {
        return Err("external composer reference requires an absolute path".into());
    }
    if attachment.kind == ComposerAttachmentKind::ExternalFile {
        let start = match attachment.fields.get("startLine") {
            None | Some(Value::Null) => None,
            Some(value) => Some(
                value
                    .as_u64()
                    .filter(|n| *n >= 1)
                    .ok_or_else(|| "external composer reference line range is invalid".to_string())?,
            ),
        };
        let end = match attachment.fields.get("endLine") {
            None | Some(Value::Null) => None,
            Some(value) => Some(
                value
                    .as_u64()
                    .filter(|n| *n >= 1)
                    .ok_or_else(|| "external composer reference line range is invalid".to_string())?,
            ),
        };
        if let (Some(start), Some(end)) = (start, end) {
            if end < start {
                return Err("external composer reference line range is invalid".into());
            }
        }
    }
    Ok(())
}

fn validate_secret_attachment(attachment: &ComposerAttachment) -> Result<(), String> {
    const ALLOWED_FIELDS: [&str; 4] = ["reference", "scope", "shape", "runeLength"];
    if attachment
        .fields
        .keys()
        .any(|key| !ALLOWED_FIELDS.contains(&key.as_str()))
    {
        return Err("secret attachment contains an unsupported field".into());
    }
    let reference = attachment
        .fields
        .get("reference")
        .and_then(Value::as_str)
        .ok_or_else(|| "secret attachment reference is required".to_string())?;
    let Some(secret_id) = reference
        .strip_prefix("{{paintedwolf-secret:")
        .and_then(|value| value.strip_suffix("}}"))
    else {
        return Err("secret attachment reference is invalid".into());
    };
    let parsed = uuid::Uuid::parse_str(secret_id)
        .map_err(|_| "secret attachment reference is invalid".to_string())?;
    if parsed.to_string() != secret_id {
        return Err("secret attachment reference is invalid".into());
    }
    match attachment.fields.get("scope").and_then(Value::as_str) {
        Some("chat" | "project") => {}
        _ => return Err("secret attachment scope is invalid".into()),
    }
    match attachment.fields.get("runeLength").and_then(Value::as_u64) {
        Some(1..=4_194_304) => {}
        _ => return Err("secret attachment length is invalid".into()),
    }
    if attachment
        .fields
        .get("shape")
        .is_some_and(|value| value.as_str().is_none_or(|shape| shape.len() > 256))
    {
        return Err("secret attachment shape is invalid".into());
    }
    Ok(())
}

fn validate_content(draft: &str, attachments: &[ComposerAttachment]) -> Result<(), String> {
    if draft.len() > MAX_DRAFT_TRANSPORT_BYTES || attachments.len() > MAX_ATTACHMENTS {
        return Err("shared composer document exceeds its size limit".into());
    }
    let encoded = serde_json::to_vec(attachments).map_err(|err| err.to_string())?;
    if encoded.len() > MAX_ATTACHMENTS_JSON_BYTES {
        return Err("shared composer attachments exceed their size limit".into());
    }
    Ok(())
}

fn document_key(project_id: &str, session_id: &str) -> Result<String, String> {
    if !valid_id(project_id) || !valid_id(session_id) {
        return Err("invalid shared composer document identity".into());
    }
    Ok(format!("{project_id}\0{session_id}"))
}

fn record_from_seed(seed: ComposerDocumentSeed) -> SharedComposerDocument {
    let mut attachments = Vec::new();
    merge_attachments(&mut attachments, seed.attachments);
    SharedComposerDocument {
        project_id: seed.project_id,
        session_id: seed.session_id,
        draft: seed.draft,
        attachments,
        revision: next_revision(),
        lease_client_id: None,
    }
}

fn emit_document(app: &AppHandle, document: &SharedComposerDocument) {
    let _ = app.emit("shared-composer-document-changed", document);
}

fn resolve_document_in_map(
    documents: &mut HashMap<String, SharedComposerDocument>,
    seed: ComposerDocumentSeed,
) -> Result<SharedComposerDocument, String> {
    validate_seed(&seed)?;
    let key = document_key(&seed.project_id, &seed.session_id)?;
    Ok(documents
        .entry(key)
        .or_insert_with(|| record_from_seed(seed))
        .clone())
}

#[tauri::command(rename = "resolve_shared_composer_document")]
pub fn resolve_shared_composer_document(
    seed: ComposerDocumentSeed,
) -> Result<SharedComposerDocument, String> {
    let mut documents = DOCUMENTS
        .lock()
        .map_err(|_| "shared composer document lock poisoned".to_string())?;
    resolve_document_in_map(&mut documents, seed)
}

#[tauri::command(rename = "acquire_shared_composer_document_lease")]
pub fn acquire_shared_composer_document_lease(
    app: AppHandle,
    seed: ComposerDocumentSeed,
    view_id: String,
) -> Result<SharedComposerDocument, String> {
    validate_seed(&seed)?;
    if !valid_id(&view_id) {
        return Err("invalid shared composer editor identity".into());
    }
    let key = document_key(&seed.project_id, &seed.session_id)?;
    let document = {
        let mut documents = DOCUMENTS
            .lock()
            .map_err(|_| "shared composer document lock poisoned".to_string())?;
        let document = documents
            .entry(key)
            .or_insert_with(|| record_from_seed(seed));
        if document.lease_client_id.as_deref() != Some(view_id.as_str()) {
            document.lease_client_id = Some(view_id);
            document.revision = next_revision();
        }
        document.clone()
    };
    emit_document(&app, &document);
    Ok(document)
}

#[tauri::command(rename = "update_shared_composer_document_draft")]
pub fn update_shared_composer_document_draft(
    app: AppHandle,
    project_id: String,
    session_id: String,
    view_id: String,
    revision: u64,
    draft: String,
) -> Result<SharedComposerDocument, String> {
    if !valid_id(&view_id) || draft.len() > MAX_DRAFT_TRANSPORT_BYTES {
        return Err("invalid shared composer draft update".into());
    }
    let key = document_key(&project_id, &session_id)?;
    let document = {
        let mut documents = DOCUMENTS
            .lock()
            .map_err(|_| "shared composer document lock poisoned".to_string())?;
        let Some(document) = documents.get_mut(&key) else {
            return Err("shared composer document was not resolved".into());
        };
        if document.lease_client_id.as_deref() != Some(view_id.as_str()) {
            return Err("shared composer draft is being edited in another window".into());
        }
        if document.revision != revision {
            return Err("shared composer document changed before this edit was applied".into());
        }
        document.draft = draft;
        document.revision = next_revision();
        document.clone()
    };
    emit_document(&app, &document);
    Ok(document)
}

fn apply_mutation_in_map(
    documents: &mut HashMap<String, SharedComposerDocument>,
    seed: ComposerDocumentSeed,
    attachments: Vec<ComposerAttachment>,
    draft_prefill: Option<String>,
) -> Result<SharedComposerDocument, SharedComposerError> {
    validate_seed(&seed)?;
    validate_attachments(&seed.project_id, &attachments)?;
    if draft_prefill
        .as_ref()
        .is_some_and(|draft| draft.len() > MAX_DRAFT_TRANSPORT_BYTES)
    {
        return Err("shared composer draft prefill exceeds its size limit".into());
    }
    let key = document_key(&seed.project_id, &seed.session_id)?;
    let mut candidate = documents
        .get(&key)
        .cloned()
        .unwrap_or_else(|| record_from_seed(seed));
    merge_attachments(&mut candidate.attachments, attachments);
    validate_content(&candidate.draft, &candidate.attachments)?;
    if candidate.draft.trim().is_empty() {
        if let Some(prefill) = draft_prefill.filter(|draft| !draft.is_empty()) {
            candidate.draft = prefill;
        }
    }
    candidate.revision = next_revision();
    documents.insert(key, candidate.clone());
    Ok(candidate)
}

#[tauri::command(rename = "apply_shared_composer_document_mutation")]
pub fn apply_shared_composer_document_mutation(
    app: AppHandle,
    seed: ComposerDocumentSeed,
    attachments: Vec<ComposerAttachment>,
    draft_prefill: Option<String>,
) -> Result<SharedComposerDocument, String> {
    let document = {
        let mut documents = DOCUMENTS
            .lock()
            .map_err(|_| "shared composer document lock poisoned".to_string())?;
        apply_mutation_in_map(&mut documents, seed, attachments, draft_prefill)
            .map_err(|e| e.to_string())?
    };
    emit_document(&app, &document);
    Ok(document)
}

#[tauri::command(rename = "protect_shared_composer_selection")]
pub fn protect_shared_composer_selection(
    app: AppHandle,
    project_id: String,
    session_id: String,
    view_id: String,
    revision: u64,
    draft: String,
    attachment: ComposerAttachment,
) -> Result<SharedComposerDocument, String> {
    if !valid_id(&view_id) || draft.len() > MAX_DRAFT_TRANSPORT_BYTES {
        return Err("invalid protected composer update".into());
    }
    if attachment.kind != ComposerAttachmentKind::Secret {
        return Err("protected composer update requires a secret attachment".into());
    }
    validate_attachments(&project_id, std::slice::from_ref(&attachment))?;
    let key = document_key(&project_id, &session_id)?;
    let document = {
        let mut documents = DOCUMENTS
            .lock()
            .map_err(|_| "shared composer document lock poisoned".to_string())?;
        let Some(document) = documents.get_mut(&key) else {
            return Err("shared composer document was not resolved".into());
        };
        if document.lease_client_id.as_deref() != Some(view_id.as_str()) {
            return Err("shared composer draft is being edited in another window".into());
        }
        if document.revision != revision {
            return Err("shared composer document changed before this secret was protected".into());
        }
        let mut merged = document.attachments.clone();
        if !merged.iter().any(|existing| existing.id == attachment.id) {
            merged.push(attachment);
        }
        validate_content(&draft, &merged)?;
        document.draft = draft;
        document.attachments = merged;
        document.revision = next_revision();
        document.clone()
    };
    emit_document(&app, &document);
    Ok(document)
}

#[tauri::command(rename = "remove_shared_composer_document_attachment")]
pub fn remove_shared_composer_document_attachment(
    app: AppHandle,
    project_id: String,
    session_id: String,
    attachment_id: String,
) -> Result<SharedComposerDocument, String> {
    if !valid_id(&attachment_id) {
        return Err("invalid shared composer attachment identity".into());
    }
    let key = document_key(&project_id, &session_id)?;
    let document = {
        let mut documents = DOCUMENTS
            .lock()
            .map_err(|_| "shared composer document lock poisoned".to_string())?;
        let Some(document) = documents.get_mut(&key) else {
            return Err("shared composer document was not resolved".into());
        };
        document
            .attachments
            .retain(|attachment| attachment.id != attachment_id);
        document.revision = next_revision();
        document.clone()
    };
    emit_document(&app, &document);
    Ok(document)
}

fn clear_document_in_map(
    documents: &mut HashMap<String, SharedComposerDocument>,
    project_id: &str,
    session_id: &str,
    clear_draft: bool,
    expected_revision: Option<u64>,
) -> Result<ClearComposerDocumentOutcome, String> {
    let key = document_key(project_id, session_id)?;
    let Some(document) = documents.get_mut(&key) else {
        return Err("shared composer document was not resolved".into());
    };
    if let Some(expected) = expected_revision {
        if document.revision != expected {
            return Ok(ClearComposerDocumentOutcome {
                cleared: false,
                document: document.clone(),
            });
        }
    }
    document.attachments.clear();
    if clear_draft {
        document.draft.clear();
    }
    document.revision = next_revision();
    Ok(ClearComposerDocumentOutcome {
        cleared: true,
        document: document.clone(),
    })
}

#[tauri::command(rename = "clear_shared_composer_document")]
pub fn clear_shared_composer_document(
    app: AppHandle,
    project_id: String,
    session_id: String,
    clear_draft: bool,
    expected_revision: Option<u64>,
) -> Result<ClearComposerDocumentOutcome, String> {
    let outcome = {
        let mut documents = DOCUMENTS
            .lock()
            .map_err(|_| "shared composer document lock poisoned".to_string())?;
        clear_document_in_map(
            &mut documents,
            &project_id,
            &session_id,
            clear_draft,
            expected_revision,
        )?
    };
    if outcome.cleared {
        emit_document(&app, &outcome.document);
    }
    Ok(outcome)
}

#[cfg(test)]
#[path = "shared_composer_documents_tests.rs"]
mod tests;
