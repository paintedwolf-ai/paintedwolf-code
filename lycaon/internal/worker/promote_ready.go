package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// readyChoice is what a path leaves to decide. The pack words it for the reader.
type readyChoice string

const (
	readyChoiceUnavailable  readyChoice = "unavailable"
	readyChoiceClean        readyChoice = "clean"
	readyChoiceOpaque       readyChoice = "opaque"
	readyChoiceLarge        readyChoice = "large"
	readyChoiceUnread       readyChoice = "unread"
	readyChoiceSharedTarget readyChoice = "shared_target"
	readyChoiceOverlapping  readyChoice = "overlapping"
)

func buildReadyResolutions(ctx context.Context, assessment PromoteAssessment) ([]api.WorkerReadyResolution, error) {
	advisories := map[readyChoice]string{}
	var out []api.WorkerReadyResolution
	add := func(ready api.WorkerReadyResolution, choice readyChoice) error {
		advisory, rendered := advisories[choice]
		if !rendered {
			text, err := guidance.RenderGuidance(ctx, "enrich/overlay-ready-advisory", map[string]any{"choice": string(choice), "actions": choice.actionList()})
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
		choice := c.omitted
		if choice == "" {
			choice = readyChoiceOpaque
		}
		ready := api.WorkerReadyResolution{
			Path: c.Path, Status: api.WorkerPromotePathOutcomeConflict,
			PathClass: "artifact", ConflictTier: tier, NeedsReview: true,
		}
		if choice != readyChoiceUnavailable {
			ready.Action = api.WorkerPromoteResolutionActionDrop
		}
		return ready, choice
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
	if c.omitted != "" {
		return ready, readyChoice(c.omitted)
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

func digestSummaryForConflict(c PromoteConflict, tier api.WorkerPromoteConflictTier) []string {
	if c.omitted != "" || c.Reason == api.WorkerPromoteReasonSharedTarget {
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

func (choice readyChoice) actions() []api.WorkerPromoteResolutionAction {
	switch choice {
	case readyChoiceOpaque, readyChoiceLarge, readyChoiceUnread:
		out := preserveProjectActions()
		if choice != readyChoiceUnread {
			out = append(out, api.WorkerPromoteResolutionActionKeepTheirs)
		}
		return out
	default:
		return nil
	}
}

func (choice readyChoice) actionList() string {
	var values []string
	for _, action := range choice.actions() {
		values = append(values, string(action))
	}
	return strings.Join(values, ", ")
}

// A caller can attempt a resolution without a preview. Use the same assessment
// as a new preview, including current file sizes and unreadable inputs.
func (s *MergeService) rejectResolution(ctx context.Context, work promoteWork, paths []string, byPath map[string]api.WorkerPromoteResolution, cause error) error {
	data := map[string]any{"job_id": work.overlayID, "reason": cause.Error()}
	assessment, err := s.assessMerge(ctx, work.sessionID, work.task, paths, work.checkpointID, nil)
	if err == nil {
		addResolutionChoices(data, assessment.Conflicts, byPath)
	}
	return s.reject(ctx, policycode.OverlayPromoteResolutionsRequired, data)
}

func addResolutionChoices(data map[string]any, conflicts []PromoteConflict, byPath map[string]api.WorkerPromoteResolution) {
	var entries []string
	reasons := make(map[string]readyChoice)
	for _, c := range conflicts {
		res, asked := byPath[c.Path]
		if !asked || c.omitted == "" || c.Reason == api.WorkerPromoteReasonSharedTarget {
			continue
		}
		if res.Action != "" && res.Action != api.WorkerPromoteResolutionActionKeepBoth {
			continue
		}
		entry := fmt.Sprintf("%q", c.Path)
		if actions := c.omitted.actionList(); actions != "" {
			entry += " (" + actions + ")"
		}
		entries = append(entries, entry)
		reasons[entry] = c.omitted
	}
	if len(entries) == 0 {
		return
	}
	sample, omitted := BoundRejectPathList(entries)
	groups := make(map[readyChoice][]string)
	for _, entry := range sample {
		reason := reasons[entry]
		groups[reason] = append(groups[reason], entry)
	}
	data["whole_file_count"] = len(entries)
	data["paths_omitted"] = omitted
	data["paths"] = groups[readyChoiceUnavailable]
	data["large_file_choices"] = groups[readyChoiceLarge]
	data["opaque_file_choices"] = groups[readyChoiceOpaque]
	data["unread_file_choices"] = groups[readyChoiceUnread]
}
