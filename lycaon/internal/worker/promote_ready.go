package worker

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// readyChoice is what a path leaves to decide. The pack words it for the reader.
type readyChoice string

const (
	readyChoiceClean        readyChoice = "clean"
	readyChoiceOpaque       readyChoice = "opaque"
	readyChoiceSharedTarget readyChoice = "shared_target"
	readyChoiceReconciled   readyChoice = "reconciled"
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

// automaticResolutions settles the conflicts that need no choice.
func automaticResolutions(conflicts []PromoteConflict) []api.WorkerPromoteResolution {
	ready := make([]api.WorkerReadyResolution, 0, len(conflicts))
	for _, c := range conflicts {
		resolution, _ := readyResolutionForConflict(c)
		ready = append(ready, resolution)
	}
	return readyResolutionsToPromote(ready, true)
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
	proposed, reconciled := "", false
	if c.comparable {
		proposed, reconciled = ProposeReconciledContent(c)
	}
	ready := api.WorkerReadyResolution{
		Path:         c.Path,
		Status:       api.WorkerPromotePathOutcomeConflict,
		PathClass:    "text",
		ConflictTier: tier,
	}
	if reconciled && strings.TrimSpace(proposed) != "" {
		// Reconciled content preserves both sides.
		ready.Action = api.WorkerPromoteResolutionActionKeepBoth
		ready.ProposedContent = proposed
		ready.ProposedReconciled = true
		return ready, readyChoiceReconciled
	}
	// Unreconciled content requires an explicit choice.
	ready.NeedsReview = true
	return ready, readyChoiceOverlapping
}

func readyResolutionsToPromote(auto []api.WorkerReadyResolution, autoOnly bool) []api.WorkerPromoteResolution {
	var out []api.WorkerPromoteResolution
	for _, r := range auto {
		if r.Status == api.WorkerPromotePathOutcomeClean {
			continue
		}
		if autoOnly && r.NeedsReview {
			continue
		}
		if r.Action == "" {
			continue
		}
		res := api.WorkerPromoteResolution{Path: r.Path, Action: r.Action}
		switch r.Action {
		case api.WorkerPromoteResolutionActionKeepBoth:
			if len(r.SuggestedHunks) > 0 {
				res.Hunks = r.SuggestedHunks
				res.Action = ""
			} else if strings.TrimSpace(r.ProposedContent) != "" {
				res.Content = r.ProposedContent
			}
		case api.WorkerPromoteResolutionActionDrop, api.WorkerPromoteResolutionActionKeepOurs, api.WorkerPromoteResolutionActionKeepTheirs:
		}
		if res.Action == "" && strings.TrimSpace(res.Content) == "" && len(res.Hunks) == 0 {
			continue
		}
		out = append(out, res)
	}
	return out
}

func unionPromoteResolutions(a, b []api.WorkerPromoteResolution) []api.WorkerPromoteResolution {
	byPath := map[string]api.WorkerPromoteResolution{}
	for _, r := range a {
		if p := strings.TrimSpace(r.Path); p != "" {
			byPath[p] = r
		}
	}
	for _, r := range b {
		if p := strings.TrimSpace(r.Path); p != "" {
			byPath[p] = r
		}
	}
	out := make([]api.WorkerPromoteResolution, 0, len(byPath))
	for _, p := range sortedPromotePathKeys(byPath) {
		out = append(out, byPath[p])
	}
	return out
}

func sortedPromotePathKeys(m map[string]api.WorkerPromoteResolution) []string {
	out := make([]string, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ProposeReconciledContent returns reconciled content for an overlay conflict.
func ProposeReconciledContent(c PromoteConflict) (proposed string, reconciled bool) {
	merged, _, clean := ThreeWayMerge(c.Base, c.Primary, c.Branch)
	if clean {
		return merged, true
	}
	return "", false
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

func digestSummaryForConflict(c PromoteConflict, tier api.WorkerPromoteConflictTier) []string {
	if c.Reason == api.WorkerPromoteReasonSharedTarget {
		return c.Summary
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
