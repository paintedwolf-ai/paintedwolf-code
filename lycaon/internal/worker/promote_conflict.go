package worker

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteConflictMaxFileBytes bounds the text that a conflict compares and
// shows. A larger file still lands.
const promoteConflictMaxFileBytes = 2 << 20 // 2 MiB

// PromoteConflict explains why a path needs coordinator reconcile.
type PromoteConflict struct {
	Path          string `json:"path"`
	Reason        string `json:"reason"`
	Base          string `json:"base,omitempty"`
	Primary       string `json:"primary,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Hunks         []api.WorkerMergeHunk
	OverlapJobIDs []string `json:"overlap_job_ids,omitempty"`
	Summary       []string `json:"summary,omitempty"`
	// comparable means Primary and Branch are the content of files that were
	// read, and Base is that of the file they started from, or there was none.
	// Only such a conflict may be merged by itself: an empty string also stands
	// for a deleted file, a link and a version that was too large or not readable.
	comparable bool
	// baseUnknown means Base is empty because no base is known.
	baseUnknown bool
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
type PromoteMergeResult struct {
	Path     string
	Content  string
	Encoding string
}

type promotePrimarySnapshot struct {
	place   layeredfs.QualifiedPath
	fresh   bool
	content []byte
	exists  bool
	mode    os.FileMode
	// unread means the file could not be read, so the other fields say nothing.
	unread bool
}

// PromoteAssessment classifies every path as clean or conflicting.
type PromoteAssessment struct {
	Conflicts         []PromoteConflict `json:"conflicts,omitempty"`
	CleanPaths        []string          `json:"clean_paths,omitempty"`
	DeletedPaths      []string          `json:"deleted_paths,omitempty"`
	MergeResults      []PromoteMergeResult
	OverlapJobIDs     []string                  `json:"overlap_job_ids,omitempty"`
	UnknownOverlap    *api.WorkerUnknownOverlap `json:"unknown_overlap,omitempty"`
	PathOrders        []PromotePathOrder        `json:"-"`
	checkpointID      string
	checkpointPreview *checkpoint.PromotionPreview
	worker            map[string]workerVersion
	primary           map[string]promotePrimarySnapshot
}

func (a PromoteAssessment) review() *session.TaskCheckpointReview {
	if a.checkpointPreview == nil {
		return nil
	}
	return &session.TaskCheckpointReview{CheckpointID: a.checkpointID, Preview: a.checkpointPreview}
}

type promotionSibling struct {
	reclaimed bool
	task      *api.WorkerTask
	promote   PromoteRoots
}

// Each assessment uses the same pending jobs and files for overlap and order.
type promotionSiblings struct {
	unknown     *api.WorkerUnknownOverlap
	byID        map[string]promotionSibling
	exact       map[layeredfs.QualifiedPath][]string
	descendants map[layeredfs.QualifiedPath][]string
}

func (s *MergeService) promotionSiblings(ctx context.Context, sessionID, skip string) (promotionSiblings, error) {
	if s == nil || s.Sessions == nil {
		return promotionSiblings{}, nil
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		return promotionSiblings{}, err
	}
	out := promotionSiblings{byID: make(map[string]promotionSibling), exact: make(map[layeredfs.QualifiedPath][]string), descendants: make(map[layeredfs.QualifiedPath][]string)}
	for i := range tasks {
		task := &tasks[i]
		if task.ID == skip {
			continue
		}
		sibling := promotionSibling{task: task}
		// Publish a sibling only after its entire listing succeeds.
		var paths []layeredfs.QualifiedPath
		err := sibling.readChanges(ctx, func(q layeredfs.QualifiedPath) { paths = append(paths, q) })
		if err != nil {
			if ctx.Err() != nil {
				return promotionSiblings{}, ctx.Err()
			}
			if out.unknown == nil {
				out.unknown = &api.WorkerUnknownOverlap{}
			}
			if task.WorkerName == "" {
				out.unknown.UnnamedCount++
			} else {
				out.unknown.Workers = append(out.unknown.Workers, task.WorkerName)
			}
			continue
		}
		for _, q := range paths {
			out.exact[q] = append(out.exact[q], task.ID)
			for q.Rel = slashParent(q.Rel); q.Rel != ""; q.Rel = slashParent(q.Rel) {
				out.descendants[q] = append(out.descendants[q], task.ID)
			}
		}
		out.byID[task.ID] = sibling
	}
	if out.unknown != nil {
		slices.Sort(out.unknown.Workers)
		out.unknown.Workers = slices.Compact(out.unknown.Workers)
	}
	return out, nil
}

func (s *promotionSibling) readChanges(ctx context.Context, add func(layeredfs.QualifiedPath)) error {
	task := s.task
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	if err != nil {
		return err
	}
	s.promote = PromoteRootsForTask(task, roots)
	// Retention and archived installations can keep just the sealed change set.
	// A sibling read must not rebuild or overwrite another worker's folder.
	if task.Status == api.WorkerStatusComplete && task.MergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		if _, err := os.Lstat(task.WorkspaceRoot); os.IsNotExist(err) {
			s.reclaimed = true
			return workspacebaseline.EachOverlayChange(ctx, task.WorkspaceBaselinePath, task.WorkspaceOverlayPath, roots, func(ch workspacebaseline.OverlayChange) error {
				if ch.Rel != strings.TrimSpace(ch.Rel) {
					return fmt.Errorf("ambiguous worker path %q", ch.Rel)
				}
				if !promotionstate.OmitOverlayPromotePath(ch.Rel) {
					add(layeredfs.QualifiedPath{RootID: ch.RootID, Rel: ch.Rel})
				}
				return nil
			})
		} else if err != nil {
			return err
		}
	}
	inspection, err := session.InspectOverlayChanges(ctx, task, roots, "")
	if err != nil {
		return err
	}
	for _, rel := range inspection.Paths {
		identity, err := s.promote.locateIdentity(task, rel)
		if err != nil {
			return err
		}
		add(layeredfs.QualifiedPath{RootID: identity.RootID, Rel: identity.ScopeRel})
	}
	return nil
}

// A directory removal or replacement also overlaps a file below it.
// Inventory includes deletions, which no walk of the remaining tree can see.
func (s promotionSiblings) overlap(identity promoteIdentity) (ids []string, nested bool) {
	q := layeredfs.QualifiedPath{RootID: identity.RootID, Rel: identity.ScopeRel}
	ids = idset.UnionSorted(s.exact[q], s.descendants[q])
	nested = len(s.descendants[q]) > 0
	for q.Rel = slashParent(q.Rel); q.Rel != ""; q.Rel = slashParent(q.Rel) {
		if parents := s.exact[q]; len(parents) > 0 {
			nested = true
			ids = idset.UnionSorted(ids, parents)
		}
	}
	return ids, nested
}

func readPromoteFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, os.ErrNotExist
	}
	return os.ReadFile(path)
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
	out.OverlapJobIDs = allOverlapJobIDs(assessment)
	if len(assessment.Conflicts) > 0 {
		out.ConflictDigest = buildConflictDigest(assessment.Conflicts)
	}
	if assessment.UnknownOverlap != nil {
		out.UnknownOverlap = assessment.UnknownOverlap
		out.PromoteOrder = api.WorkerPromoteOrderUnknown
		for i := range out.PathStatus {
			out.PathStatus[i].PromoteOrder = out.PromoteOrder
		}
		return nil
	}
	order, promoteAfter, blockedBy, _ := aggregateOverlayPromoteOrder(assessment.PathOrders)
	if order != api.WorkerPromoteOrderIndependent || len(promoteAfter) > 0 || len(blockedBy) > 0 {
		out.PromoteOrder = order
		out.PromoteAfter = promoteAfter
		out.BlockedBy = blockedBy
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
