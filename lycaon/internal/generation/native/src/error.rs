//! Error types for the generation service.

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum InvalidOutputToken {
    Control(u32),
    NonControl,
}

impl std::fmt::Display for InvalidOutputToken {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Control(token) => write!(f, "control token {token}"),
            Self::NonControl => f.write_str("non-control token"),
        }
    }
}

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("checkpoint: {0}")]
    Checkpoint(String),
    #[error("tokenizer: {0}")]
    Tokenizer(String),
    #[error("Metal could not allocate {0} bytes")]
    Allocation(u64),
    #[error("device: {0}")]
    Device(String),
    #[error("protocol: {0}")]
    Protocol(String),
    #[error("protocol: output {kind} is invalid in {state}")]
    InvalidOutputToken {
        kind: InvalidOutputToken,
        state: String,
    },
    #[error("capacity: {0}")]
    Capacity(String),
    #[error("mlx: {0}")]
    Mlx(String),
    #[error("io: {0}")]
    Io(#[from] std::io::Error),
}

pub type Result<T> = std::result::Result<T, Error>;

// The pinned MLX C API forwards allocator exceptions as text and mlx-rs adds
// its call site. Only Metal newBuffer returning null is a live allocation loss.
pub fn mlx_device_error(error: impl std::fmt::Display) -> Error {
    let message = error.to_string();
    let size = message
        .trim_start_matches('"')
        .strip_prefix("[malloc] Unable to allocate ")
        .and_then(|rest| rest.split_once(" bytes."))
        .and_then(|(number, _)| number.parse::<u64>().ok());
    match size {
        Some(bytes) if bytes > 0 => Error::Allocation(bytes),
        _ => Error::Device(message),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn metal_buffer_exhaustion_is_distinct_from_faults_and_unsupported_dimensions() {
        assert!(matches!(
            mlx_device_error("\"[malloc] Unable to allocate 16384 bytes.\" at src/lib.rs:10"),
            Error::Allocation(16384)
        ));
        for message in [
            "stream synchronization failed",
            "[metal::malloc] Resource limit (4096) exceeded.",
            "[metal::malloc] Attempting to allocate 32768 bytes which is greater than the maximum allowed buffer size",
        ] {
            assert!(matches!(mlx_device_error(message), Error::Device(_)));
        }
    }
}
