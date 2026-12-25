package resultlanding

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

func buildReadyResolutions(assessment PromoteAssessment) []api.WorkerReadyResolution {
	var out []api.WorkerReadyResolution
	for _, rel := range assessment.CleanPaths {
		out = append(out, api.WorkerReadyResolution{
			Path:      rel,
			Status:    api.WorkerPromotePathOutcomeClean,
			PathClass: "text",
			Action:    api.WorkerPromoteResolutionActionKeepBoth,
			Advisory:  "Compatible path — lands when the whole promotion can commit.",
		})
	}
	for _, c := range assessment.Conflicts {
		out = append(out, readyResolutionForConflict(c))
	}
	return out
}

func readyResolutionForConflict(c PromoteConflict) api.WorkerReadyResolution {
	tier := ClassifyConflictTier(c)
	if tier == api.WorkerPromoteConflictTierArtifact {
		return api.WorkerReadyResolution{
			Path:         c.Path,
			Status:       api.WorkerPromotePathOutcomeConflict,
			PathClass:    "artifact",
			ConflictTier: tier,
			Action:       api.WorkerPromoteResolutionActionDrop,
			NeedsReview:  true,
			Advisory:     "Binary file, link, folder or unreadable version — keep_ours or drop skips the worker's change.",
		}
	}
	return api.WorkerReadyResolution{
		Path:         c.Path,
		Status:       api.WorkerPromotePathOutcomeConflict,
		PathClass:    "text",
		ConflictTier: tier,
		NeedsReview:  true,
		Advisory:     "Overlapping edits — supply merged content or hunks with keep_both, or choose keep_theirs, keep_ours, or drop.",
	}
}

const maxInlineBranchDeltaLines = 10

// ClassifyConflictTier labels conflict paths without language-aware parsing.
func ClassifyConflictTier(c PromoteConflict) api.WorkerPromoteConflictTier {
	if c.Reason == api.WorkerPromoteReasonArtifact || c.notFiles {
		return api.WorkerPromoteConflictTierArtifact
	}
	return api.WorkerPromoteConflictTierOverlappingEdit
}

func deltaLinesAsSummary(delta string, max int) []string {
	delta = strings.TrimSpace(delta)
	if delta == "" || max <= 0 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(delta, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(out) >= max {
			out = append(out, "…")
			break
		}
		out = append(out, line)
	}
	return out
}

func shortenDeltaForInline(delta string) string {
	lines := deltaLinesAsSummary(delta, maxInlineBranchDeltaLines)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}
