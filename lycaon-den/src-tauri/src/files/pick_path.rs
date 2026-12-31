//! App-modal native open/save panels at standard size.

use serde::{Deserialize, Serialize};
use std::path::{Path, PathBuf};

use crate::files::picked_file::{self, GrantMode, SaveTarget};
mod error;
pub use error::PathPickError;
#[cfg(target_os = "linux")]
pub(super) use error::PortalNotice;

#[derive(Deserialize)]
pub struct PickOptions {
    pub title: String,
    pub target: PickTarget,
}

#[derive(Deserialize)]
#[serde(tag = "kind", rename_all = "camelCase")]
pub enum PickTarget {
    Folder,
    File {
        filter: Option<PickFilter>,
    },
    Save {
        #[serde(rename = "fileName")]
        file_name: String,
    },
}

#[derive(Deserialize)]
pub struct PickFilter {
    pub name: String,
    pub extensions: Vec<String>,
}

/// `grant` carries byte access; `path` is for display and for locations handed
/// to the sidecar. Folder picks carry no grant.
#[derive(Serialize)]
pub struct PickedPath {
    pub path: String,
    pub grant: Option<String>,
}

/// The pick, or `None` on cancel.
/// Blocking worker hosts the modal loop so the async runtime stays free.
#[tauri::command]
pub async fn pick_path(
    window: tauri::WebviewWindow,
    options: PickOptions,
) -> Result<Option<PickedPath>, PathPickError> {
    let picked = tauri::async_runtime::spawn_blocking(move || {
        select_path(options, |options| {
            #[cfg(target_os = "linux")]
            { super::linux_path_picker::pick(&window, options) }
            #[cfg(not(target_os = "linux"))]
            { let _ = window; Ok(observe_selection(run_picker(options))?) }
        })
    })
    .await
    .map_err(|e| e.to_string())??;
    let Some((choice, mode)) = picked else {
        return Ok(None);
    };
    let path_text = picked_path_text(choice.path())?;
    let grant = match mode {
        Some(mode) => Some(picked_file::mint(choice, mode)?),
        None => None,
    };
    Ok(Some(PickedPath {
        path: path_text,
        grant,
    }))
}

#[derive(Deserialize)]
pub struct PickMultiOptions {
    pub title: String,
    pub filter: Option<PickFilter>,
}

/// Multi-file open panel: returns an empty list on cancel, or one single-use
/// read grant per selected regular file.
#[tauri::command]
pub async fn pick_paths(
    window: tauri::WebviewWindow,
    options: PickMultiOptions,
) -> Result<Vec<PickedPath>, String> {
    let picked = tauri::async_runtime::spawn_blocking(move || {
        select_paths(options, |title, filter| {
            #[cfg(target_os = "linux")]
            {
                super::linux_path_picker::pick_many(&window, title, filter)
            }
            #[cfg(not(target_os = "linux"))]
            {
                let _ = window;
                Ok(run_multi_picker(title, filter))
            }
        })
    })
    .await
    .map_err(|e| e.to_string())??;

    let mut out = Vec::with_capacity(picked.len());
    for path in picked {
        let path_text = picked_path_text(&path)?;
        let grant = picked_file::mint(picked_file::observe_choice(&path)?, GrantMode::Read)?;
        out.push(PickedPath {
            path: path_text,
            grant: Some(grant),
        });
    }
    Ok(out)
}

#[cfg(not(target_os = "linux"))]
fn run_multi_picker(title: String, filter: Option<PickFilter>) -> Vec<PathBuf> {
    let dialog = rfd::FileDialog::new().set_title(&title);
    match filter {
        Some(f) => dialog.add_filter(&f.name, &f.extensions).pick_files(),
        None => dialog.pick_files(),
    }
    .unwrap_or_default()
}

fn select_paths(
    options: PickMultiOptions,
    choose: impl FnOnce(String, Option<PickFilter>) -> Result<Vec<PathBuf>, String>,
) -> Result<Vec<PathBuf>, String> {
    let as_single = PickOptions {
        title: options.title,
        target: PickTarget::File {
            filter: options.filter,
        },
    };
    as_single.validate()?;
    let PickTarget::File { filter } = as_single.target else {
        unreachable!();
    };
    let paths = choose(as_single.title, filter)?;
    for path in &paths {
        if !valid_selection(path, Some(GrantMode::Read)) {
            return Err("The selected location does not match the requested file access".into());
        }
        picked_path_text(path)?;
    }
    Ok(paths)
}

/// The picked path and the byte access that pick confers.
#[cfg(not(target_os = "linux"))]
fn run_picker(options: PickOptions) -> Option<PathBuf> {
    let dialog = rfd::FileDialog::new().set_title(&options.title);
    match &options.target {
        PickTarget::Folder => dialog.pick_folder(),
        PickTarget::File { filter } => match filter {
            Some(f) => dialog.add_filter(&f.name, &f.extensions).pick_file(),
            None => dialog.pick_file(),
        },
        PickTarget::Save { file_name } => dialog
            .set_file_name(file_name)
            .save_file(),
    }
}

/// For a panel that returns only a path (the macOS panel and the desktop
/// portal). It asks before replacing, but does not tell what it asked about. A
/// file created between its question and this look counts as agreed.
pub(super) fn observe_selection(path: Option<PathBuf>) -> Result<Option<SaveTarget>, String> {
    path.as_deref().map(picked_file::observe_choice).transpose()
}

/// One request and selection contract surrounds either native panel adapter.
/// The adapter's choice says what the person saw at the path.
fn select_path(
    options: PickOptions,
    choose: impl FnOnce(PickOptions) -> Result<Option<SaveTarget>, PathPickError>,
) -> Result<Option<(SaveTarget, Option<GrantMode>)>, PathPickError> {
    options.validate()?;
    let mode = options.target.grant_mode();
    let Some(choice) = choose(options)? else { return Ok(None); };
    if !valid_selection(choice.path(), mode) {
        return Err("The selected location does not match the requested file access".into());
    }
    picked_path_text(choice.path())?;
    Ok(Some((choice, mode)))
}

fn picked_path_text(path: &Path) -> Result<String, String> {
    path.to_str()
        .map(str::to_owned)
        .ok_or_else(|| "The selected location cannot be represented as UTF-8 text".into())
}

impl PickOptions {
    fn validate(&self) -> Result<(), String> {
        let bounded = |value: &str| !value.contains('\0') && value.len() <= 1024;
        if !bounded(&self.title) { return Err("The file chooser title is invalid".into()); }
        match &self.target {
            PickTarget::Save { file_name } if !bounded(file_name) || file_name.is_empty()
                || Path::new(file_name).file_name().and_then(|name| name.to_str()) != Some(file_name.as_str()) =>
                    Err("The save file name must be one local file name".into()),
            PickTarget::File { filter: Some(filter) } if !bounded(&filter.name)
                || filter.extensions.len() > 32 || filter.extensions.iter().any(|extension|
                    extension.is_empty() || extension.len() > 64 || !extension.bytes().all(|byte|
                        byte.is_ascii_alphanumeric() || b".-_".contains(&byte))) =>
                    Err("The file chooser filter is invalid".into()),
            _ => Ok(()),
        }
    }
}

impl PickTarget {
    pub(super) fn grant_mode(&self) -> Option<GrantMode> {
        match self {
            Self::Folder => None,
            Self::File { .. } => Some(GrantMode::Read),
            Self::Save { .. } => Some(GrantMode::Write),
        }
    }
}

pub(super) fn valid_selection(path: &Path, mode: Option<GrantMode>) -> bool {
    path.is_absolute() && match mode {
        None => path.is_dir(),
        Some(GrantMode::Read) => path.is_file(),
        Some(GrantMode::Write) => path.file_name().is_some()
            && path.parent().is_some_and(|parent| parent.is_dir())
            && (!path.exists() || path.is_file()),
    }
}

#[cfg(test)]
mod tests;
