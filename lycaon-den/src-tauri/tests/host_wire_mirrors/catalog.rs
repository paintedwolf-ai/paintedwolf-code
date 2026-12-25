use super::{Binding, Entry, Forward};

pub(super) const MIRRORS: &[Entry] = &[
    Entry {
        file: "src/app_exit/confirmation.rs",
        rust_type: "WorkFacts",
        binding: Binding::Mirror {
            fixture: "power_settings_response",
            ignored: &[
                ("keep_awake_while_working", "Quit reads active work independently of the sleep preference"),
                ("supported", "active work exists even when the OS inhibitor is unavailable"),
                ("inhibiting", "the native sleep lease is not the work lifetime"),
                ("last_error", "inhibitor diagnostics do not determine active work"),
                ("background_processes.ended_at", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.exit_code", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.liveness", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.root_id", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.running", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.session_archived", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.started_at", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.termination_reason", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("background_processes.working_dir", "the quit prompt names a running command; lifecycle detail belongs to Running"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/app_exit/confirmation.rs",
        rust_type: "BackgroundCommandFact",
        binding: Binding::Mirror {
            fixture: "project_background_process",
            ignored: &[
                ("ended_at", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("exit_code", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("liveness", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("root_id", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("running", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("session_archived", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("started_at", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("termination_reason", "the quit prompt names a running command; lifecycle detail belongs to Running"),
                ("working_dir", "the quit prompt names a running command; lifecycle detail belongs to Running"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/app_exit/confirmation.rs",
        rust_type: "GitChangeFact",
        binding: Binding::Mirror {
            fixture: "running_git_change",
            ignored: &[],
            forward: None,
        },
    },
    Entry {
        file: "src/files/project_roots.rs",
        rust_type: "ProjectRootsResponse",
        binding: Binding::Mirror {
            fixture: "project",
            ignored: &[
                ("cover_artifact_id", "file commands need only the project's identity and attached root paths"),
                ("cover_root_session_id", "file commands need only the project's identity and attached root paths"),
                ("cover_source", "file commands need only the project's identity and attached root paths"),
                ("cover_updated_at", "file commands need only the project's identity and attached root paths"),
                ("created_at", "file commands need only the project's identity and attached root paths"),
                ("is_draft", "file commands need only the project's identity and attached root paths"),
                ("last_activity_at", "file commands need only the project's identity and attached root paths"),
                ("last_opened_at", "file commands need only the project's identity and attached root paths"),
                ("name", "file commands need only the project's identity and attached root paths"),
                ("outside_root_id", "file commands need only the project's identity and attached root paths"),
                ("promotion", "file commands need only the project's identity and attached root paths"),
                ("roots_generation", "file commands need only the project's identity and attached root paths"),
                ("session_count", "file commands need only the project's identity and attached root paths"),
                ("starred", "file commands need only the project's identity and attached root paths"),
                ("roots.added_at", "file commands confine to the root path; root metadata is presentation"),
                ("roots.credential_screening_issue", "file commands confine to the root path; root metadata is presentation"),
                ("roots.git_remote_hash", "file commands confine to the root path; root metadata is presentation"),
                ("roots.id", "file commands confine to the root path; root metadata is presentation"),
                ("roots.is_primary", "file commands confine to the root path; root metadata is presentation"),
                ("roots.kind", "file commands confine to the root path; root metadata is presentation"),
                ("roots.label", "file commands confine to the root path; root metadata is presentation"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/files/project_roots.rs",
        rust_type: "ProjectRootPath",
        binding: Binding::Mirror {
            fixture: "project_root",
            ignored: &[
                ("added_at", "file commands confine to the root path; root metadata is presentation"),
                ("credential_screening_issue", "file commands confine to the root path; root metadata is presentation"),
                ("git_remote_hash", "file commands confine to the root path; root metadata is presentation"),
                ("id", "file commands confine to the root path; root metadata is presentation"),
                ("is_primary", "file commands confine to the root path; root metadata is presentation"),
                ("kind", "file commands confine to the root path; root metadata is presentation"),
                ("label", "file commands confine to the root path; root metadata is presentation"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/files/project_roots.rs",
        rust_type: "SourceWorkspace",
        binding: Binding::Mirror {
            fixture: "source_workspace",
            ignored: &[
                ("workspace_id", "checkout lookups are uncached"),
                ("session_scoped", "file commands request a checkout without a session"),
                ("outside_root_id", "outside paths are excluded"),
                ("inventory", "file commands validate live filesystem paths"),
                ("roots.branch_id", "the checkout ID selects the physical tree"),
                ("roots.repo_id", "the checkout ID selects the physical tree"),
                ("roots.id", "file commands validate paths within the selected checkout"),
                ("roots.watch", "file commands validate live filesystem paths"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/files/project_roots.rs",
        rust_type: "SourceWorkspaceRoot",
        binding: Binding::Mirror {
            fixture: "source_workspace_root",
            ignored: &[
                ("branch_id", "the checkout ID selects the physical tree"),
                ("repo_id", "the checkout ID selects the physical tree"),
                ("id", "file commands validate paths within the selected checkout"),
                ("watch", "file commands validate live filesystem paths"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/files/project_roots.rs",
        rust_type: "EventEnvelope",
        binding: Binding::Mirror {
            fixture: "project_event_envelope",
            ignored: &[
                ("cursor", "the root cache re-subscribes from now; it never resumes a cursor"),
                ("entity_revision", "a project event evicts its cache entry whatever the revision"),
                ("event_id", "eviction is idempotent, so redelivery needs no identity"),
                ("published_at", "eviction does not depend on event time"),
                ("scope", "the project event's data names the affected project"),
                ("v", "the envelope version does not change which project an event names"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/files/project_roots.rs",
        rust_type: "ProjectEvent",
        binding: Binding::Mirror {
            fixture: "project_event",
            ignored: &[
                ("action", "every project lifecycle action can change roots, so each evicts"),
                ("project", "roots are re-read from GET /v1/projects/{id} on the next lookup"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/http_transport/linux_proxy.rs",
        rust_type: "Reply",
        binding: Binding::Mirror {
            fixture: "native_proxy_response",
            ignored: &[],
            forward: None,
        },
    },
    Entry {
        file: "src/presence.rs",
        rust_type: "HostError",
        binding: Binding::Mirror {
            fixture: "error_response",
            ignored: &[
                ("details", "presence notices render from host copy, not structured context"),
                ("retryable", "a confirmation is always a fresh user action"),
                ("tier", "HTTP error bodies are always non_catastrophic"),
            ],
            forward: Some(Forward {
                rust_type: "PresenceCommandError",
                renames: &[],
                ts_file: "../src/platform/presence.ts",
                ts_type: "NativeFailure",
            }),
        },
    },
    Entry {
        file: "src/presence.rs",
        rust_type: "Challenge",
        binding: Binding::Mirror {
            fixture: "presence_challenge",
            ignored: &[("expires_at", "the host enforces expiry when the challenge completes")],
            forward: None,
        },
    },
    Entry {
        file: "src/presence.rs",
        rust_type: "ManagedSecretReveal",
        binding: Binding::Mirror {
            fixture: "managed_secret_reveal_response",
            ignored: &[],
            forward: None,
        },
    },
    Entry {
        file: "src/files/external_attachment_import.rs",
        rust_type: "ImportedAttachmentReceipt",
        binding: Binding::Mirror {
            fixture: "attachment_upload_response",
            ignored: &[],
            forward: None,
        },
    },
    Entry {
        file: "src/files/external_attachment_import.rs",
        rust_type: "ImportedVideoFacts",
        binding: Binding::Mirror {
            fixture: "attachment_video_facts",
            ignored: &[],
            forward: None,
        },
    },
    Entry {
        file: "src/files/external_attachment_import.rs",
        rust_type: "SidecarErrorBody",
        binding: Binding::Mirror {
            fixture: "error_response",
            ignored: &[
                ("title", "import failures map to the shell's closed attachment codes"),
                ("details", "import failures map to the shell's closed attachment codes"),
                ("retryable", "import failures map to the shell's closed attachment codes"),
                ("suggested_action", "import failures map to the shell's closed attachment codes"),
                ("actions", "import failures map to the shell's closed attachment codes"),
                ("tier", "import failures map to the shell's closed attachment codes"),
                ("scope", "import failures map to the shell's closed attachment codes"),
                ("resolution", "import failures map to the shell's closed attachment codes"),
            ],
            forward: None,
        },
    },
    Entry {
        file: "src/sidecar/daemon.rs",
        rust_type: "DaemonManifest",
        binding: Binding::Mirror {
            fixture: "daemon_manifest",
            ignored: &[("started_at", "the shell checks the live pid, not the manifest age")],
            forward: None,
        },
    },
    Entry {
        file: "src/sidecar/startup.rs",
        rust_type: "StartupRecord",
        binding: Binding::Mirror {
            fixture: "startup_record",
            ignored: &[],
            forward: None,
        },
    },
    Entry {
        file: "src/sidecar/startup.rs",
        rust_type: "StartupPhase",
        binding: Binding::Vocabulary {
            vocabulary: "startup_phase",
        },
    },
    Entry {
        file: "src/sidecar/custody.rs",
        rust_type: "CustodyReport",
        binding: Binding::Mirror {
            fixture: "vault_custody_report",
            ignored: &[],
            forward: Some(Forward {
                rust_type: "CustodyReport",
                renames: &[],
                ts_file: "../src/platform/connection/vault-custody.ts",
                ts_type: "VaultCustody",
            }),
        },
    },
    Entry {
        file: "src/sidecar/startup.rs",
        rust_type: "StartupKind",
        binding: Binding::ObservedValues {
            fixture: "startup_record",
            field: "kind",
        },
    },
    Entry {
        file: "src/external_launch.rs",
        rust_type: "Event",
        binding: Binding::Mirror {
            fixture: "launch_broker_event",
            ignored: &[
                ("peer", "only the engine's peer inspection asks for attribution; the desktop's launches never do"),
                ("git_helper", "only the engine's Git helper verification queries the broker for git_helper; the desktop's launches never do"),
            ],
            forward: None,
        },
    },
];
