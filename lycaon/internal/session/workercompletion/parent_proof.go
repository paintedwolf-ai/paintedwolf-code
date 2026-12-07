package workercompletion

import "encoding/json"

// ParentProof is the parent-transcript slice of WorkerCompletionProof.
type ParentProof struct {
	Changed           *ChangedPathSummary `json:"changed,omitempty"`
	WorkspaceDirty    bool                `json:"workspace_dirty,omitempty"`
	MutationTools     []string            `json:"mutation_tools,omitempty"`
	SurveyTools       []string            `json:"survey_tools,omitempty"`
	ReceiptCount      int                 `json:"receipt_count,omitempty"`
	VisualArtifactIDs []string            `json:"visual_artifact_ids,omitempty"`
}

// UnmarshalJSON decodes both bounded `changed` summaries and legacy pre-BR01
// `changed_paths` arrays from persisted parent transcripts.
func (p *ParentProof) UnmarshalJSON(data []byte) error {
	type parentProofAlias ParentProof
	var raw struct {
		parentProofAlias
		LegacyChangedPaths []string `json:"changed_paths,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = ParentProof(raw.parentProofAlias)
	if (p.Changed == nil || p.Changed.Empty()) && len(raw.LegacyChangedPaths) > 0 {
		s := SummarizeChangedEntries(ChangedEntriesFromPaths(raw.LegacyChangedPaths), nil)
		if !s.Empty() {
			p.Changed = &s
		}
	}
	return nil
}

// ParentProofFrom copies parent-visible fields from a host proof.
func ParentProofFrom(p WorkerCompletionProof) ParentProof {
	return ParentProof{
		Changed:           p.EffectiveChangedSummary(),
		WorkspaceDirty:    p.WorkspaceDirty,
		MutationTools:     append([]string(nil), p.MutationTools...),
		SurveyTools:       append([]string(nil), p.SurveyTools...),
		ReceiptCount:      p.ReceiptCount,
		VisualArtifactIDs: append([]string(nil), p.VisualArtifactIDs...),
	}
}

func (p ParentProof) Empty() bool {
	return (p.Changed == nil || p.Changed.Empty()) && !p.WorkspaceDirty &&
		len(p.MutationTools) == 0 && len(p.SurveyTools) == 0 &&
		p.ReceiptCount == 0 && len(p.VisualArtifactIDs) == 0
}

func (p ParentProof) Proof() WorkerCompletionProof {
	var changed *ChangedPathSummary
	if p.Changed != nil && !p.Changed.Empty() {
		changed = p.Changed.Clone()
	}
	return WorkerCompletionProof{
		Changed:           changed,
		WorkspaceDirty:    p.WorkspaceDirty,
		MutationTools:     append([]string(nil), p.MutationTools...),
		SurveyTools:       append([]string(nil), p.SurveyTools...),
		ReceiptCount:      p.ReceiptCount,
		VisualArtifactIDs: append([]string(nil), p.VisualArtifactIDs...),
	}
}
