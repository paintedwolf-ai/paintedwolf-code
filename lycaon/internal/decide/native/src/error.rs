//! Error type shared by the whole crate.

/// Structured reason a device candidate failed measurement or loading.
#[derive(Clone, Copy, Debug, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MeasureFailureKind {
    CrashDuringLoad,
    LoadFailed,
    ProbeSpawnFailed,
    ProbeTimeout,
    ProbeWaitFailed,
    ProbeExited,
    ProbeInvalidReport,
    DeviceUnavailable,
}

/// Everything that can go wrong while loading a checkpoint or answering questions.
#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("tensor operation failed: {0}")]
    Candle(#[from] candle_core::Error),

    #[error("tokenizer: {0}")]
    Tokenizer(String),

    #[error("{path}: {source}")]
    Io {
        path: String,
        #[source]
        source: std::io::Error,
    },

    #[error("{path}: invalid JSON: {source}")]
    Json {
        path: String,
        #[source]
        source: serde_json::Error,
    },

    /// A checkpoint directory is missing a file, or a config value makes no sense.
    #[error("{0}")]
    Checkpoint(String),

    /// The checkpoint path does not name a directory.
    #[error("{path}: not a directory. Point at a checkpoint folder.")]
    CheckpointNotDirectory { path: String },

    /// The encoder config names an architecture this crate does not implement.
    #[error("{path}: unsupported encoder architecture {model_type:?}; this crate implements the ModernBERT backbone only")]
    UnsupportedArchitecture { path: String, model_type: String },

    /// A question definition the engine cannot render into a sequence.
    #[error("question {id:?}: {message}")]
    Question { id: String, message: String },

    /// A device name that does not parse, or an accelerator that cannot be opened.
    #[error("device: {0}")]
    Device(String),

    /// An accelerator was requested whose compile-time feature is disabled in this build.
    #[error("device: {device} was asked for, but this build has the `{feature}` feature off")]
    DeviceFeatureUnavailable { device: String, feature: &'static str },

    /// The GPU runtime panicked during an operation.
    #[error("device: vulkan: {operation}: {message}")]
    DevicePanic { operation: String, message: String },

    #[error("mlx: {0}")]
    Mlx(String),

    /// Under `auto`, this machine has no device the engine runs on: on Linux, no hardware
    /// Vulkan GPU. Nothing was measured.
    #[error("no GPU the engine runs on")]
    NoGpu,

    /// Under `auto`, every candidate was slower than the requirement or failed to load.
    #[error("no device meets the speed requirement: {summary}")]
    NoCapableDevice {
        summary: String,
        failures: Vec<MeasureFailureKind>,
    },

    /// A prediction was asked for with an empty question set.
    #[error("no questions to answer")]
    NoQuestions,

    /// A head file that cannot serve this checkpoint.
    #[error("head: {0}")]
    Head(String),

    /// A requested head was not loaded into the engine.
    #[error("head: head {name:?} is not loaded; loaded: {loaded:?}")]
    HeadNotLoaded { name: String, loaded: Vec<String> },

    /// A head file was trained on a different encoder backbone than the checkpoint.
    #[error("head: {path}: trained on {head_backbone}, but this checkpoint's encoder is {checkpoint_backbone}")]
    HeadBackboneMismatch {
        path: String,
        head_backbone: String,
        checkpoint_backbone: String,
    },

    /// A request the protocol cannot answer.
    #[error("protocol: {0}")]
    Protocol(String),
}

/// `Result` specialised to this crate's [`Error`].
pub type Result<T> = std::result::Result<T, Error>;

impl Error {
    pub(crate) fn io(path: impl std::fmt::Display, source: std::io::Error) -> Self {
        Error::Io { path: path.to_string(), source }
    }

    pub(crate) fn json(path: impl std::fmt::Display, source: serde_json::Error) -> Self {
        Error::Json { path: path.to_string(), source }
    }

    pub(crate) fn question(id: impl Into<String>, message: impl Into<String>) -> Self {
        Error::Question { id: id.into(), message: message.into() }
    }
}

/// Read and parse a JSON file, naming the file in either failure.
pub(crate) fn read_json<T: serde::de::DeserializeOwned>(path: &std::path::Path) -> Result<T> {
    let raw = std::fs::read_to_string(path).map_err(|e| Error::io(path.display(), e))?;
    serde_json::from_str(&raw).map_err(|e| Error::json(path.display(), e))
}

impl From<tokenizers::Error> for Error {
    fn from(e: tokenizers::Error) -> Self {
        Error::Tokenizer(e.to_string())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::scratch_dir;

    #[test]
    fn read_json_names_the_file_in_both_failures() {
        let dir = scratch_dir("read-json");

        let err = read_json::<serde_json::Value>(&dir.join("missing.json")).unwrap_err();
        assert!(
            matches!(err, Error::Io { ref path, .. } if path.ends_with("missing.json")),
            "{err}"
        );

        let broken = dir.join("broken.json");
        std::fs::write(&broken, "{ not json").unwrap();
        let err = read_json::<serde_json::Value>(&broken).unwrap_err();
        assert!(
            matches!(err, Error::Json { ref path, ref source } if path.ends_with("broken.json") && source.is_syntax()),
            "{err}"
        );
    }
}
