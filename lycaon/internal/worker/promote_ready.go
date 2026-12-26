package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

// readyChoice is what a path leaves to decide. The pack words it for the reader.
type readyChoice string

const (
	readyChoiceClean        readyChoice = "clean"
	readyChoiceOpaque       readyChoice = "opaque"
	readyChoiceSharedTarget readyChoice = "shared_target"
	readyChoiceOverlapping  readyChoice = "overlapping"
)

func buildReadyResolutions(ctx context.Context, assessment PromoteAssessment) ([]api.WorkerReadyResolution, error) {
	advisories := map[readyChoice]string{}
	var out []api.WorkerReadyResolution
	add := func(ready api.WorkerReadyResolution, choice readyChoice) error {
		advisory, rendered := advisories[choice]
		if !rendered {
			text, err := guidance.RenderGuidance(ctx, "enrich/overlay-ready-advisory", map[string]any{"choice": string(choice)})
			if err != nil {
				return fmt.Errorf("render advisory for %s path: %w", choice, err)
			}
			advisory = strings.TrimSpace(text)
			advisories[choice] = advisory
		}
		ready.Advisory = advisory
		out = append(out, ready)
		return nil
	}
	for _, rel := range assessment.CleanPaths {
		if err := add(api.WorkerReadyResolution{
			Path:      rel,
			Status:    api.WorkerPromotePathOutcomeClean,
			PathClass: "text",
			Action:    api.WorkerPromoteResolutionActionKeepBoth,
		}, readyChoiceClean); err != nil {
			return nil, err
		}
	}
	for _, c := range assessment.Conflicts {
		if err := add(readyResolutionForConflict(c)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readyResolutionForConflict(c PromoteConflict) (api.WorkerReadyResolution, readyChoice) {
	tier := ClassifyConflictTier(c)
	if tier == api.WorkerPromoteConflictTierArtifact {
		return api.WorkerReadyResolution{
			Path:         c.Path,
			Status:       api.WorkerPromotePathOutcomeConflict,
			PathClass:    "artifact",
			ConflictTier: tier,
			Action:       api.WorkerPromoteResolutionActionDrop,
			NeedsReview:  true,
		}, readyChoiceOpaque
	}
	if c.Reason == api.WorkerPromoteReasonSharedTarget {
		return api.WorkerReadyResolution{
			Path:         c.Path,
			Status:       api.WorkerPromotePathOutcomeConflict,
			PathClass:    "text",
			ConflictTier: tier,
			NeedsReview:  true,
		}, readyChoiceSharedTarget
	}
	return api.WorkerReadyResolution{
		Path:         c.Path,
		Status:       api.WorkerPromotePathOutcomeConflict,
		PathClass:    "text",
		ConflictTier: tier,
		NeedsReview:  true,
	}, readyChoiceOverlapping
}

const maxInlineBranchDeltaLines = 10

// ClassifyConflictTier labels conflict paths without language-aware parsing.
func ClassifyConflictTier(c PromoteConflict) api.WorkerPromoteConflictTier {
	if c.Reason == api.WorkerPromoteReasonArtifact {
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
