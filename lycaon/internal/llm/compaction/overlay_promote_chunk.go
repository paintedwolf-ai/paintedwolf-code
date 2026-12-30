package compaction

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	overlayPromoteChunkPreservePrefix = hostmarker.CompactionBannerOpen +
		"overlay promote — hunk bodies spilled; branch_delta kept inline" +
		hostmarker.CompactionBannerClose + "\n\n"
	overlayPromoteChunkBranchDeltaMax = 2048
)

// OverlayPromoteSpillCode is raised on an overlay promote result whose body spilled.
const OverlayPromoteSpillCode = "OVERLAY_PROMOTE_SPILL"

// IsOverlayPromoteConflictProtected reports tool output that must not be LLM-summarized
// (preview_overlay / promote_overlay assessments that spilled, or carry conflicts or spill_path).
func IsOverlayPromoteConflictProtected(content string, codes []string) bool {
	return slices.Contains(codes, OverlayPromoteSpillCode) || inspectOverlayPromoteToolContent(content).protected
}

// TrimOverlayPromoteChunk shrinks oversized overlay promote tool output without
// LLM summarization — keeps result_handle, status counts, omitted counts,
// not_clean, spill_path, trimmed conflict_digest, and guidance banners.
func TrimOverlayPromoteChunk(content string) (string, bool) {
	inspection := inspectOverlayPromoteToolContent(content)
	if !inspection.protected || !inspection.validPayload {
		return "", false
	}
	minimal := overlayPromoteChunkMinimal(inspection.result)
	raw, err := literaljson.Marshal(minimal)
	if err != nil {
		return "", false
	}
	out := overlayPromoteChunkPreservePrefix + string(raw)
	if inspection.banners != "" {
		out += inspection.banners
	}
	return out, true
}

func overlayPromoteChunkMinimal(result tooloutput.OverlayToolResult) tooloutput.OverlayToolResult {
	return tooloutput.OverlayToolResult{
		ResultHandle:              result.ResultHandle,
		Mode:                      result.Mode,
		Status:                    result.Status,
		StatusCounts:              maps.Clone(result.StatusCounts),
		FileStatusCounts:          maps.Clone(result.FileStatusCounts),
		DirStatusCounts:           maps.Clone(result.DirStatusCounts),
		SiblingsUnread:            cloneOverlaySiblingsUnread(result.SiblingsUnread),
		PromoteOrder:              result.PromoteOrder,
		PromoteAfter:              append([]string(nil), result.PromoteAfter...),
		PromoteAfterOmitted:       result.PromoteAfterOmitted,
		BlockedBy:                 append([]string(nil), result.BlockedBy...),
		BlockedByOmitted:          result.BlockedByOmitted,
		OverlapOverlayIDs:         append([]string(nil), result.OverlapOverlayIDs...),
		OverlapOverlayIDsOmitted:  result.OverlapOverlayIDsOmitted,
		SourceEvidence:            cloneOverlaySourceEvidence(result.SourceEvidence),
		SourceEvidenceRefsOmitted: result.SourceEvidenceRefsOmitted,
		SpillPath:                 strings.TrimSpace(result.SpillPath),
		Error:                     result.Error,
		Changed:                   cloneOverlayChangedSummary(result.Changed),
		NotClean:                  append([]api.WorkerPromotePathStatus(nil), result.NotClean...),
		NotCleanOmitted:           result.NotCleanOmitted,
		ConflictDigest:            trimmedOverlayConflictDigest(result),
		ConflictDigestOmitted:     result.ConflictDigestOmitted,
		ReadyResolutions:          append([]api.WorkerReadyResolution(nil), result.ReadyResolutions...),
		ReadyResolutionsOmitted:   result.ReadyResolutionsOmitted,
	}
}

func cloneOverlaySiblingsUnread(unread *api.WorkerSiblingsUnread) *api.WorkerSiblingsUnread {
	if unread == nil {
		return nil
	}
	cp := *unread
	cp.Results = slices.Clone(unread.Results)
	return &cp
}

func cloneOverlaySourceEvidence(ev *api.WorkerSourceEvidence) *api.WorkerSourceEvidence {
	if ev == nil {
		return nil
	}
	cp := *ev
	cp.EvidenceRefs = append([]string(nil), ev.EvidenceRefs...)
	return &cp
}

func cloneOverlayChangedSummary(summary *api.ChangedPathSummary) *api.ChangedPathSummary {
	if summary == nil {
		return nil
	}
	return summary.Clone()
}

func trimmedOverlayConflictDigest(result tooloutput.OverlayToolResult) []api.WorkerPromoteConflictDigest {
	out := make([]api.WorkerPromoteConflictDigest, 0, len(result.ConflictDigest))
	for _, row := range result.ConflictDigest {
		out = append(out, trimOverlayConflictDigestRow(row))
	}
	if len(out) == 0 {
		for _, row := range result.NotClean {
			if row.Status != api.WorkerPromotePathOutcomeConflict {
				continue
			}
			out = append(out, api.WorkerPromoteConflictDigest{
				Path:         row.Path,
				ConflictTier: row.ConflictTier,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func trimOverlayConflictDigestRow(row api.WorkerPromoteConflictDigest) api.WorkerPromoteConflictDigest {
	return api.WorkerPromoteConflictDigest{
		Path:         row.Path,
		ConflictTier: row.ConflictTier,
		BranchDelta:  capOverlayPromoteBranchDelta(row.BranchDelta),
	}
}

func capOverlayPromoteBranchDelta(delta string) string {
	delta = strings.TrimSpace(delta)
	if delta == "" {
		return ""
	}
	if len(delta) <= overlayPromoteChunkBranchDeltaMax {
		return delta
	}
	return delta[:overlayPromoteChunkBranchDeltaMax] + "\n…"
}

func overlayPromoteHasConflictPath(result tooloutput.OverlayToolResult) bool {
	if result.StatusCounts[api.WorkerPromotePathOutcomeConflict] > 0 {
		return true
	}
	for _, row := range result.NotClean {
		if row.Status == api.WorkerPromotePathOutcomeConflict {
			return true
		}
	}
	return false
}

type overlayPromoteInspection struct {
	result       tooloutput.OverlayToolResult
	banners      string
	protected    bool
	validPayload bool
}

func inspectOverlayPromoteToolContent(content string) overlayPromoteInspection {
	content = strings.TrimSpace(content)
	if content == "" {
		return overlayPromoteInspection{}
	}
	_, jsonPart, banners, ok := hostmarker.SplitToolJSONBody(content)
	inspection := overlayPromoteInspection{banners: banners, validPayload: ok}
	if !inspection.validPayload {
		return inspection
	}
	if err := json.Unmarshal([]byte(jsonPart), &inspection.result); err != nil {
		inspection.validPayload = false
		return inspection
	}
	inspection.protected = len(inspection.result.ConflictDigest) > 0 ||
		strings.TrimSpace(inspection.result.SpillPath) != "" ||
		overlayPromoteHasConflictPath(inspection.result)
	return inspection
}
