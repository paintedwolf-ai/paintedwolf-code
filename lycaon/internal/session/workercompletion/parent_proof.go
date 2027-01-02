package workercompletion

import "github.com/lycaon/lycaon/pkg/api"

// ParentProof is the parent-transcript slice of WorkerCompletionProof.
type ParentProof struct {
	Changed                 *api.ChangedPathSummary `json:"changed,omitempty"`
	WorkspaceDirty          bool                    `json:"workspace_dirty,omitempty"`
	RoundChanges            string                  `json:"round_changes,omitempty"`
	ChangesInRecoveryFolder bool                    `json:"changes_in_recovery_folder,omitempty"`
	ChangesInWorkspace      bool                    `json:"changes_in_workspace,omitempty"`
	SurveyTools             []string                `json:"survey_tools,omitempty"`
	ReceiptCount            int                     `json:"receipt_count,omitempty"`
	VisualArtifactIDs       []string                `json:"visual_artifact_ids,omitempty"`
}

// ParentProofFrom copies parent-visible fields from a host proof.
func ParentProofFrom(p WorkerCompletionProof) ParentProof {
	return ParentProof{
		Changed:                 p.EffectiveChangedSummary(),
		WorkspaceDirty:          p.WorkspaceDirty,
		RoundChanges:            p.RoundChanges,
		ChangesInRecoveryFolder: p.ChangesInRecoveryFolder,
		ChangesInWorkspace:      p.ChangesInWorkspace,
		SurveyTools:             append([]string(nil), p.SurveyTools...),
		ReceiptCount:            p.ReceiptCount,
		VisualArtifactIDs:       append([]string(nil), p.VisualArtifactIDs...),
	}
}

func (p ParentProof) Empty() bool {
	return (p.Changed == nil || p.Changed.Empty()) && !p.WorkspaceDirty && p.RoundChanges == "" && !p.ChangesInRecoveryFolder && !p.ChangesInWorkspace &&
		len(p.SurveyTools) == 0 &&
		p.ReceiptCount == 0 && len(p.VisualArtifactIDs) == 0
}

func (p ParentProof) Proof() WorkerCompletionProof {
	var changed *api.ChangedPathSummary
	if p.Changed != nil && !p.Changed.Empty() {
		changed = p.Changed.Clone()
	}
	return WorkerCompletionProof{
		Changed:                 changed,
		WorkspaceDirty:          p.WorkspaceDirty,
		RoundChanges:            p.RoundChanges,
		ChangesInRecoveryFolder: p.ChangesInRecoveryFolder,
		ChangesInWorkspace:      p.ChangesInWorkspace,
		SurveyTools:             append([]string(nil), p.SurveyTools...),
		ReceiptCount:            p.ReceiptCount,
		VisualArtifactIDs:       append([]string(nil), p.VisualArtifactIDs...),
	}
}
