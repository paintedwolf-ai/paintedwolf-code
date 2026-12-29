package api

// OverlayToolResult is the bounded model-facing projection of preview_overlay
// and promote_overlay results. The in-memory WorkerMergeResult and Den API
// response are unchanged.
type OverlayToolResult struct {
	ResultHandle              string                           `json:"result_handle"`
	Mode                      string                           `json:"mode"`
	Status                    WorkerMergeStatus                `json:"merge_status,omitempty"`
	StatusCounts              map[WorkerPromotePathOutcome]int `json:"status_counts,omitempty"`
	FileStatusCounts          map[WorkerPromotePathOutcome]int `json:"file_status_counts,omitempty"`
	DirStatusCounts           map[WorkerPromotePathOutcome]int `json:"dir_status_counts,omitempty"`
	SiblingsUnread            *WorkerSiblingsUnread            `json:"siblings_unread,omitempty"`
	PromoteOrder              WorkerPromoteOrderKind           `json:"promote_order,omitempty"`
	PromoteAfter              []string                         `json:"promote_after,omitempty"`
	PromoteAfterOmitted       int                              `json:"promote_after_omitted,omitempty"`
	BlockedBy                 []string                         `json:"blocked_by,omitempty"`
	BlockedByOmitted          int                              `json:"blocked_by_omitted,omitempty"`
	OverlapOverlayIDs         []string                         `json:"overlap_overlay_ids,omitempty"`
	OverlapOverlayIDsOmitted  int                              `json:"overlap_overlay_ids_omitted,omitempty"`
	SourceEvidence            *WorkerSourceEvidence            `json:"source_evidence,omitempty"`
	SourceEvidenceRefsOmitted int                              `json:"source_evidence_refs_omitted,omitempty"`
	SpillPath                 string                           `json:"spill_path,omitempty"`
	Error                     string                           `json:"error,omitempty"`

	Changed *ChangedPathSummary `json:"changed,omitempty"`

	NotClean        []WorkerPromotePathStatus `json:"not_clean,omitempty"`
	NotCleanOmitted int                       `json:"not_clean_omitted,omitempty"`

	ConflictDigest        []WorkerPromoteConflictDigest `json:"conflict_digest,omitempty"`
	ConflictDigestOmitted int                           `json:"conflict_digest_omitted,omitempty"`

	ReadyResolutions        []WorkerReadyResolution `json:"ready_resolutions,omitempty"`
	ReadyResolutionsOmitted int                     `json:"ready_resolutions_omitted,omitempty"`
}
