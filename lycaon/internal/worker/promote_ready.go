package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// readyChoice is what a path leaves to decide. The pack words it for the reader.
type readyChoice string

const (
	readyChoiceClean        readyChoice = "clean"
	readyChoiceOpaque       readyChoice = "opaque"
	readyChoiceEntry        readyChoice = "entry"
	readyChoiceSharedTarget readyChoice = "shared_target"
	readyChoiceOverlapping  readyChoice = "overlapping"
	readyChoiceAttributes   readyChoice = "attributes"
	readyChoiceLinked       readyChoice = "linked"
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
	if c.entryOnly {
		return api.WorkerReadyResolution{
			Path:         c.Path,
			Status:       api.WorkerPromotePathOutcomeConflict,
			PathClass:    "artifact",
			ConflictTier: tier,
			Action:       api.WorkerPromoteResolutionActionDrop,
			NeedsReview:  true,
		}, readyChoiceEntry
	}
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
	ready := api.WorkerReadyResolution{
		Path:         c.Path,
		Status:       api.WorkerPromotePathOutcomeConflict,
		PathClass:    "text",
		ConflictTier: tier,
	}
	ready.NeedsReview = true
	// What is added about the versions leaves the choice as it is, unless one could not be read.
	if len(c.why) > 0 && c.Reason != api.WorkerPromoteReasonUnreadable {
		if c.why[0].Cause == checkpoint.CauseAttributesOverlap {
			return ready, readyChoiceAttributes
		}
		if c.why[0].Cause == checkpoint.CauseLinkedFilesDiffer {
			return ready, readyChoiceLinked
		}
	}
	return ready, readyChoiceOverlapping
}

const maxInlineBranchDeltaLines = 10

// ClassifyConflictTier labels conflict paths without language-aware parsing.
func ClassifyConflictTier(c PromoteConflict) api.WorkerPromoteConflictTier {
	if c.Reason == api.WorkerPromoteReasonArtifact {
		return api.WorkerPromoteConflictTierArtifact
	}
	hunkCount := len(c.Hunks)
	if hunkCount == 0 {
		return api.WorkerPromoteConflictTierOverlappingEdit
	}
	deltaLines := countDeltaChangeLines(BranchDelta(c.Primary, c.Branch))
	overlapHunks := countOverlappingEditHunks(c.Hunks)
	if hunkCount > tooloutput.PromoteHighConflictHunkThreshold &&
		deltaLines > 0 && deltaLines*3 < hunkCount {
		return api.WorkerPromoteConflictTierLineShift
	}
	if overlapHunks > 0 && hunkCount <= tooloutput.PromoteHighConflictHunkThreshold {
		return api.WorkerPromoteConflictTierOverlappingEdit
	}
	if hunkCount > tooloutput.PromoteHighConflictHunkThreshold {
		return api.WorkerPromoteConflictTierLineShift
	}
	return api.WorkerPromoteConflictTierOverlappingEdit
}

func countDeltaChangeLines(delta string) int {
	delta = strings.TrimSpace(delta)
	if delta == "" {
		return 0
	}
	n := 0
	for _, line := range strings.Split(delta, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			n++
		}
	}
	return n
}

func countOverlappingEditHunks(hunks []api.WorkerMergeHunk) int {
	n := 0
	for _, h := range hunks {
		p := strings.TrimSpace(h.Primary)
		b := strings.TrimSpace(h.Branch)
		if p == "" || b == "" || p == b {
			continue
		}
		n++
	}
	return n
}

func digestSummaryForConflict(c PromoteConflict, tier api.WorkerPromoteConflictTier, why []string) []string {
	// Without places in the text, only the causes tell what stands in the way.
	if len(c.Hunks) == 0 {
		return why
	}
	if tier == api.WorkerPromoteConflictTierLineShift {
		if lines := deltaLinesAsSummary(BranchDelta(c.Primary, c.Branch), tooloutput.MaxInlineConflictSummaryLines); len(lines) > 0 {
			return lines
		}
	}
	return buildConflictSummary(c)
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
