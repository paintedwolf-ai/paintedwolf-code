package tooloutput

import "github.com/lycaon/lycaon/pkg/api"

// OverlayToolResult is the bounded model-facing projection of preview_overlay
// and promote_overlay results. The in-memory api.WorkerMergeResult and Den API
// response are unchanged.
type OverlayToolResult struct {
	ResultHandle              string                               `json:"result_handle"`
	Mode                      string                               `json:"mode"`
	Status                    api.WorkerMergeStatus                `json:"merge_status,omitempty"`
	StatusCounts              map[api.WorkerPromotePathOutcome]int `json:"status_counts,omitempty"`
	FileStatusCounts          map[api.WorkerPromotePathOutcome]int `json:"file_status_counts,omitempty"`
	DirStatusCounts           map[api.WorkerPromotePathOutcome]int `json:"dir_status_counts,omitempty"`
	UnknownOverlap            *api.WorkerUnknownOverlap            `json:"unknown_overlap,omitempty"`
	OverlapOverlayIDs         []string                             `json:"overlap_overlay_ids,omitempty"`
	OverlapOverlayIDsOmitted  int                                  `json:"overlap_overlay_ids_omitted,omitempty"`
	SourceEvidence            *api.WorkerSourceEvidence            `json:"source_evidence,omitempty"`
	SourceEvidenceRefsOmitted int                                  `json:"source_evidence_refs_omitted,omitempty"`
	SpillPath                 string                               `json:"spill_path,omitempty"`
	Error                     string                               `json:"error,omitempty"`

	Changed *api.ChangedPathSummary `json:"changed,omitempty"`

	OverlapGuidance         string                        `json:"overlap_guidance,omitempty"`
	SharedCleanPaths        []api.WorkerPromotePathStatus `json:"shared_clean_paths,omitempty"`
	SharedCleanPathsOmitted int                           `json:"shared_clean_paths_omitted,omitempty"`

	NotClean        []api.WorkerPromotePathStatus `json:"not_clean,omitempty"`
	NotCleanOmitted int                           `json:"not_clean_omitted,omitempty"`

	ConflictDigest        []api.WorkerPromoteConflictDigest `json:"conflict_digest,omitempty"`
	ConflictDigestOmitted int                               `json:"conflict_digest_omitted,omitempty"`

	ReadyResolutions        []api.WorkerReadyResolution `json:"ready_resolutions,omitempty"`
	ReadyResolutionsOmitted int                         `json:"ready_resolutions_omitted,omitempty"`

	api.ResultWorkerState
}
