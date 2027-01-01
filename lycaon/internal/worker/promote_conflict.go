package worker

import (
	"context"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteConflictMaxFileBytes bounds the text that a conflict compares and
// shows. A larger file that only one side changed still lands where the digest
// of its start version is recorded.
const promoteConflictMaxFileBytes = 2 << 20 // 2 MiB

// PromoteConflict explains why a path needs coordinator reconcile.
type PromoteConflict struct {
	OverlapOverlayIDs []string `json:"overlap_overlay_ids,omitempty"`
	Path              string   `json:"path"`
	Reason            string   `json:"reason"`
	Base              string   `json:"base,omitempty"`
	Primary           string   `json:"primary,omitempty"`
	Branch            string   `json:"branch,omitempty"`
	Hunks             []api.WorkerMergeHunk
	// why holds every cause; the pack words them when the conflict is shown.
	why []conflictWhy
	// baseUnknown means Base is empty because no base is known.
	baseUnknown bool
	// entryOnly means that a side is no regular file and only the project's can stay.
	entryOnly bool
}

// baseDelta is what the worker changed since the base, or nothing when no base
// is known: against an empty one the whole file would look added.
func (c PromoteConflict) baseDelta() string {
	if c.baseUnknown {
		return ""
	}
	return BranchDelta(c.Base, c.Branch)
}

// PromoteMergeResult is the exact content one path gets without a conflict.
type PromoteMergeResult struct {
	Path    string
	Content checkpoint.Content
}

type promotePrimarySnapshot struct {
	attrs      map[string][]byte
	id, parent string
	content    checkpoint.Content
	exists     bool
	mode       os.FileMode
	// unread means the file could not be read, so the other fields say nothing.
	unread bool
}

// PromoteAssessment classifies every path as clean or conflicting.
type PromoteAssessment struct {
	UnknownOverlap    *api.WorkerUnknownOverlap `json:"unknown_overlap,omitempty"`
	overlaps          map[string][]string
	Conflicts         []PromoteConflict `json:"conflicts,omitempty"`
	CleanPaths        []string          `json:"clean_paths,omitempty"`
	DeletedPaths      []string          `json:"deleted_paths,omitempty"`
	MergeResults      []PromoteMergeResult
	checkpointID      string
	checkpointPreview *checkpoint.PromotionPreview
	bound             *boundCheckpointPlan
	primary           map[string]promotePrimarySnapshot
	live              map[string]*liveLanding
}

func fillMergeResult(ctx context.Context, out *api.WorkerMergeResult, assessment PromoteAssessment, opts promoteOutputOpts) error {
	if out == nil {
		return nil
	}
	out.CleanPaths = append([]string(nil), assessment.CleanPaths...)
	why := make([][]string, len(assessment.Conflicts))
	for i, c := range assessment.Conflicts {
		text, err := c.whyText(ctx)
		if err != nil {
			return err
		}
		why[i] = text
		out.Conflicts = append(out.Conflicts, projectConflictForOutput(c, opts.Detail, text))
	}
	out.PathStatus = buildPathStatus(assessment, out.Applied, opts.Dropped)
	ready, err := buildReadyResolutions(ctx, assessment)
	if err != nil {
		return err
	}
	out.ReadyResolutions = ready
	out.OverlapOverlayIDs = assessment.overlapHandles()
	out.UnknownOverlap = assessment.UnknownOverlap
	if len(assessment.Conflicts) > 0 {
		out.ConflictDigest = buildConflictDigest(assessment.Conflicts, why)
	}
	return nil
}

func buildConflictDigest(conflicts []PromoteConflict, why [][]string) []api.WorkerPromoteConflictDigest {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]api.WorkerPromoteConflictDigest, 0, len(conflicts))
	for i, c := range conflicts {
		tier := ClassifyConflictTier(c)
		branchDelta := BranchDelta(c.Primary, c.Branch)
		out = append(out, tooloutput.BuildConflictDigestRow(
			c.Path,
			digestSummaryForConflict(c, tier, why[i]),
			c.Hunks,
			shortenDeltaForInline(branchDelta),
			shortenDeltaForInline(c.baseDelta()),
			tier,
		))
	}
	return out
}
