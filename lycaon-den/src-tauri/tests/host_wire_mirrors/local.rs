use super::{Binding, Entry};

/// Why a shell-read type carries no engine output.
const FRONTEND_ARGUMENT: &str = "an argument the desktop's own frontend sends to a native command, never engine output";
const SHELL_RECORD: &str = "a record the desktop writes and reads back itself, never engine output";
const UPDATE_FEED: &str = "the signed release feed, verified before it is read, never engine output";
const PACKAGE_LAYOUT: &str = "the installed package's own layout and launcher records, never engine output";
const SYSTEM_PACKAGE_MANAGER: &str = "the system package manager's query output, never engine output";
const DESKTOP_SETTING: &str = "a desktop environment setting, never engine output";
const SHARED_CONTRACT: &str = "the engine and shell contract file both compile in; unknown keys are refused";

pub(super) const LOCAL_TYPES: &[Entry] = &[
    Entry {
        file: "src/app_exit/confirmation.rs",
        rust_type: "QuitPreferences",
        binding: Binding::NotHostWire {
            reason: "the shell's own saved quit preference, never engine output",
        },
    },
    Entry {
        file: "src/files/open_local_path.rs",
        rust_type: "Destination",
        binding: Binding::NotHostWire {
            reason: "Tauri IPC command argument from the webview, never engine output",
        },
    },
    Entry {
        file: "src/files/open_local_path.rs",
        rust_type: "Formats",
        binding: Binding::NotHostWire {
            reason: "reads the bundled shared/local-file-formats.json asset, never engine output",
        },
    },
    Entry {
        file: "src/sidecar/manifest.rs",
        rust_type: "Manifest",
        binding: Binding::NotHostWire {
            reason: "reads the package manager's on-disk manifest for installation verification, never engine output",
        },
    },
    Entry {
        file: "src/sidecar/manifest.rs",
        rust_type: "Executable",
        binding: Binding::NotHostWire {
            reason: "reads an executable entry from the package manager's on-disk manifest, never engine output",
        },
    },
    Entry {
        file: "src/sidecar/manifest.rs",
        rust_type: "PayloadEntry",
        binding: Binding::NotHostWire {
            reason: "reads a payload seal entry from the package manager's on-disk manifest, never engine output",
        },
    },
    Entry {
        file: "src/presence.rs",
        rust_type: "SignedPayload",
        binding: Binding::NotHostWire {
            reason: "decoded from the opaque proof payload only to refuse signing a purpose or subject the command did not ask for",
        },
    },
    Entry {
        file: "src/sidecar.rs",
        rust_type: "SidecarInfo",
        binding: Binding::NotHostWire {
            reason: "the shell builds it from daemon.json and api.token for the frontend",
        },
    },
    Entry {
        file: "src/app_menu.rs",
        rust_type: "MenuItemSpec",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/app_menu.rs",
        rust_type: "MenuSectionSpec",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/app_state/shared_composer_documents.rs",
        rust_type: "ComposerDocumentSeed",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/app_state/shared_composer_documents.rs",
        rust_type: "ComposerAttachment",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/app_state/shared_composer_documents.rs",
        rust_type: "ComposerAttachmentKind",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/app_state/document_outbox/transaction.rs",
        rust_type: "Retention",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/files/pick_path.rs",
        rust_type: "PickOptions",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/files/pick_path.rs",
        rust_type: "PickTarget",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/files/pick_path.rs",
        rust_type: "PickFilter",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/files/pick_path.rs",
        rust_type: "PickMultiOptions",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/windows/accessibility_announce.rs",
        rust_type: "Politeness",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/windows/item_windows.rs",
        rust_type: "WorkspaceContext",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/windows/window_backdrop.rs",
        rust_type: "BackdropColor",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
    Entry {
        file: "src/app_state/document_outbox.rs",
        rust_type: "Format",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/app_state/document_outbox.rs",
        rust_type: "Frame",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/app_state/document_outbox.rs",
        rust_type: "RecordKind",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/app_state/document_outbox.rs",
        rust_type: "Header",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/backup_transfer/journal.rs",
        rust_type: "Identity",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/backup_transfer/journal.rs",
        rust_type: "Receipt",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/windows/window_geometry.rs",
        rust_type: "WindowGeometry",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/windows/window_geometry.rs",
        rust_type: "StoredWindowGeometry",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/windows/window_backdrop.rs",
        rust_type: "MemoFile",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/error.rs",
        rust_type: "UpdateErrorCode",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/error.rs",
        rust_type: "UpdateError",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/persistence.rs",
        rust_type: "InstallSourceReceipt",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/persistence.rs",
        rust_type: "InstallSourceReceiptKind",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/persistence.rs",
        rust_type: "Preferences",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/persistence.rs",
        rust_type: "LegacyPreferences",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/persistence.rs",
        rust_type: "LegacyJournal",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/persistence.rs",
        rust_type: "LegacyPhase",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/staging.rs",
        rust_type: "Staged",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/staging.rs",
        rust_type: "LegacyStaged",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/staging.rs",
        rust_type: "ReadyRecord",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/staging.rs",
        rust_type: "Rejected",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/feed_state.rs",
        rust_type: "FeedState",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/model.rs",
        rust_type: "InstallSource",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/model.rs",
        rust_type: "UpdateChannel",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/model.rs",
        rust_type: "Discovery",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/model.rs",
        rust_type: "Installation",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/model.rs",
        rust_type: "RolloutEligibility",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/model.rs",
        rust_type: "Candidate",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/transaction/journal.rs",
        rust_type: "Phase",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/transaction/journal.rs",
        rust_type: "Transaction",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/transaction/journal/legacy.rs",
        rust_type: "LegacyTransaction",
        binding: Binding::NotHostWire { reason: SHELL_RECORD },
    },
    Entry {
        file: "src/update_service/feed.rs",
        rust_type: "Manifest",
        binding: Binding::NotHostWire { reason: UPDATE_FEED },
    },
    Entry {
        file: "src/update_service/feed.rs",
        rust_type: "PlatformEntry",
        binding: Binding::NotHostWire { reason: UPDATE_FEED },
    },
    Entry {
        file: "src/update_service/feed.rs",
        rust_type: "UpdateKeys",
        binding: Binding::NotHostWire { reason: UPDATE_FEED },
    },
    Entry {
        file: "src/update_service/verification.rs",
        rust_type: "Limits",
        binding: Binding::NotHostWire { reason: UPDATE_FEED },
    },
    Entry {
        file: "src/linux_generation.rs",
        rust_type: "LayoutReceipt",
        binding: Binding::NotHostWire { reason: PACKAGE_LAYOUT },
    },
    Entry {
        file: "src/linux_generation/retention.rs",
        rust_type: "Ready",
        binding: Binding::NotHostWire { reason: PACKAGE_LAYOUT },
    },
    Entry {
        file: "src/protected_launch/generation.rs",
        rust_type: "Entry",
        binding: Binding::NotHostWire { reason: PACKAGE_LAYOUT },
    },
    Entry {
        file: "src/protected_launch/generation.rs",
        rust_type: "Policy",
        binding: Binding::NotHostWire { reason: PACKAGE_LAYOUT },
    },
    Entry {
        file: "src/protected_launch/generation.rs",
        rust_type: "Image",
        binding: Binding::NotHostWire { reason: PACKAGE_LAYOUT },
    },
    Entry {
        file: "src/linux_install/source/apt.rs",
        rust_type: "Apt",
        binding: Binding::NotHostWire { reason: SYSTEM_PACKAGE_MANAGER },
    },
    Entry {
        file: "src/linux_install/source/apt.rs",
        rust_type: "Candidate",
        binding: Binding::NotHostWire { reason: SYSTEM_PACKAGE_MANAGER },
    },
    Entry {
        file: "src/linux_install/source/apt.rs",
        rust_type: "Origin",
        binding: Binding::NotHostWire { reason: SYSTEM_PACKAGE_MANAGER },
    },
    Entry {
        file: "src/linux_install/source/dnf.rs",
        rust_type: "DnfCandidate",
        binding: Binding::NotHostWire { reason: SYSTEM_PACKAGE_MANAGER },
    },
    Entry {
        file: "src/windows/linux_decorations.rs",
        rust_type: "TitlebarAction",
        binding: Binding::NotHostWire { reason: DESKTOP_SETTING },
    },
    Entry {
        file: "src/sidecar/startup.rs",
        rust_type: "ShellContract",
        binding: Binding::NotHostWire { reason: SHARED_CONTRACT },
    },
    Entry {
        file: "src/sidecar/startup.rs",
        rust_type: "StartupFailureCodes",
        binding: Binding::NotHostWire { reason: SHARED_CONTRACT },
    },
    Entry {
        file: "src/diagnostic_log.rs",
        rust_type: "FilesTransportFailure",
        binding: Binding::NotHostWire { reason: FRONTEND_ARGUMENT },
    },
];
