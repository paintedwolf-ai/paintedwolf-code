//! What the protected launch selected for this desktop, or why it was refused.
use std::path::PathBuf;

#[cfg(any(target_os = "linux", test))]
#[path = "generation/frame.rs"]
mod frame;
#[cfg(target_os = "linux")]
pub(super) use frame::read;

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct Generation {
    pub(crate) logical_root: PathBuf,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum GenerationError {
    #[cfg(any(target_os = "linux", test))]
    FrameUnavailable,
    InvalidFrame,
    #[cfg(any(target_os = "linux", test))]
    IdentityMismatch,
    BrokerMismatch,
    LayoutUnavailable,
}

impl std::fmt::Display for GenerationError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let code = match self {
            #[cfg(any(target_os = "linux", test))]
            Self::FrameUnavailable => "frame_unavailable",
            Self::InvalidFrame => "invalid_frame",
            #[cfg(any(target_os = "linux", test))]
            Self::IdentityMismatch => "identity_mismatch",
            Self::BrokerMismatch => "broker_mismatch",
            Self::LayoutUnavailable => "layout_unavailable",
        };
        write!(f, "Protected launch generation refused ({code})")
    }
}
impl std::error::Error for GenerationError {}
