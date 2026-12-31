package worker

import (
	"context"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteConflictMaxFileBytes bounds the text that a conflict compares and
// shows. A larger file still lands.
const promoteConflictMaxFileBytes = 2 << 20 // 2 MiB

// exceedsPromoteTextLimit is the single check for whether a file is too large
// for text comparison, display, or text-based resolution.
func exceedsPromoteTextLimit(size int64) bool {
	return size > promoteConflictMaxFileBytes
}

// PromoteConflict explains why a path needs coordinator reconcile.
type PromoteConflict struct {
	OverlapOverlayIDs []string `json:"overlap_overlay_ids,omitempty"`
	Path              string   `json:"path"`
	Reason            string   `json:"reason"`
	Base              string   `json:"base,omitempty"`
	Primary           string   `json:"primary,omitempty"`
	Branch            string   `json:"branch,omitempty"`
	Hunks             []api.WorkerMergeHunk
	Summary           []string `json:"summary,omitempty"`
	// baseUnknown means Base is empty because no base is known.
	baseUnknown bool
	omitted     readyChoice
}

// baseDelta is what the worker changed since the base, or nothing when no base
// is known: against an empty one the whole file would look added.
func (c PromoteConflict) baseDelta() string {
	if c.baseUnknown {
		return ""
	}
	return BranchDelta(c.Base, c.Branch)
}

// promoteReasonUnreadable marks a path whose versions could not all be read.
const promoteReasonUnreadable = "unreadable merge inputs"

// PromoteMergeResult is a clean 3-way merge product for one path.
// When SourcePath is set, the file is streamed directly from disk instead of held in Content.
type PromoteMergeResult struct {
	Path         string
	Content      string
	Encoding     string
	SourcePath   string
	SourceSHA256 string
	SourceSize   int64
}

type promotePrimarySnapshot struct {
	attrs      map[string][]byte
	id, parent string
	content    []byte
	sha256     string
	size       int64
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
	for _, c := range assessment.Conflicts {
		out.Conflicts = append(out.Conflicts, projectConflictForOutput(c, opts.Detail))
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
		out.ConflictDigest = buildConflictDigest(assessment.Conflicts)
	}
	return nil
}

func buildConflictDigest(conflicts []PromoteConflict) []api.WorkerPromoteConflictDigest {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]api.WorkerPromoteConflictDigest, 0, len(conflicts))
	for _, c := range conflicts {
		tier := ClassifyConflictTier(c)
		branchDelta := BranchDelta(c.Primary, c.Branch)
		out = append(out, tooloutput.BuildConflictDigestRow(
			c.Path,
			digestSummaryForConflict(c, tier),
			c.Hunks,
			shortenDeltaForInline(branchDelta),
			shortenDeltaForInline(c.baseDelta()),
			tier,
		))
	}
	return out
}
