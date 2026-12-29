package claim

import (
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
)

// WorkspaceNotice carries a structured preparation or recovery status for Host and Den.
type WorkspaceNotice struct {
	Severity      NoticeSeverity     `json:"severity"`
	ReasonCode    adapter.ReasonCode `json:"reason_code,omitempty"`
	Diagnostic    string             `json:"diagnostic,omitempty"`
	CopiedEntries int64              `json:"copied_entries,omitempty"`
	CopiedBytes   int64              `json:"copied_bytes,omitempty"`
}

// CheckpointStatus tracks checkpoint publication independently of workspace readiness.
type CheckpointStatus struct {
	State               CheckpointState    `json:"state"`
	LatestCheckpointID  string             `json:"latest_checkpoint_id,omitempty"`
	PendingCheckpointID string             `json:"pending_checkpoint_id,omitempty"`
	FailedReasonCode    adapter.ReasonCode `json:"failed_reason_code,omitempty"`
	Diagnostic          string             `json:"diagnostic,omitempty"`
}

// WorkspaceStateSnapshot is the typed Host/Den workspace state surface.
// Workspace readiness and checkpoint persistence are strictly distinct.
type WorkspaceStateSnapshot struct {
	Identity       ClaimIdentity        `json:"identity"`
	Adapter        AdapterMetadataFacts `json:"adapter"`
	SelectedRoots  []RootMappingRecord  `json:"selected_roots"`
	FocusPathHints []string             `json:"focus_path_hints,omitempty"`
	Readiness      ReadinessState       `json:"readiness"`
	Checkpoint     CheckpointStatus     `json:"checkpoint"`
	Notice         WorkspaceNotice      `json:"notice"`
}

func buildReadySnapshot(meta ViewMetadataV2) WorkspaceStateSnapshot {
	cpState := CheckpointNone
	if meta.Checkpoints.LastPublishedCheckpointID != "" {
		cpState = CheckpointPublished
	}
	return WorkspaceStateSnapshot{
		Identity:       meta.Identity,
		Adapter:        meta.Adapter,
		SelectedRoots:  append([]RootMappingRecord(nil), meta.SelectedRoots...),
		FocusPathHints: append([]string(nil), meta.FocusPathHints...),
		Readiness:      StateReady,
		Checkpoint: CheckpointStatus{
			State:              cpState,
			LatestCheckpointID: meta.Checkpoints.LastPublishedCheckpointID,
		},
	}
}

func buildFailedPreparationSnapshot(
	req ClaimRequest,
	adpID adapter.AdapterID,
	reason adapter.ReasonCode,
	diagnostic string,
	observedEntries, observedBytes int64,
) WorkspaceStateSnapshot {
	prepKind := adapter.PreparationMounted
	vis := adapter.VisibilityLive
	if adpID == adapter.AdapterEagerCopy {
		prepKind = adapter.PreparationMaterialized
		vis = adapter.VisibilityFixed
	}
	sev := SeverityError
	if reason == adapter.ReasonWorkspaceDoesNotFit || reason == adapter.ReasonContextCanceled {
		sev = SeverityWarning
	}
	return WorkspaceStateSnapshot{
		Identity: req.Identity,
		Adapter: AdapterMetadataFacts{
			AdapterID:        adpID,
			PreparationKind:  prepKind,
			SourceVisibility: vis,
			CopiedEntries:    observedEntries,
			CopiedBytes:      observedBytes,
		},
		FocusPathHints: append([]string(nil), req.FocusPathHints...),
		Readiness:      StateFailedPreparation,
		Checkpoint:     CheckpointStatus{State: CheckpointNone},
		Notice: WorkspaceNotice{
			Severity:      sev,
			ReasonCode:    reason,
			Diagnostic:    diagnostic,
			CopiedEntries: observedEntries,
			CopiedBytes:   observedBytes,
		},
	}
}
