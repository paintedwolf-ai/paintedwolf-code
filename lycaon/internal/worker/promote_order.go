package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromotePathOrder is per-path merge ordering relative to pending sibling overlays.
type PromotePathOrder struct {
	Path             string
	Order            api.WorkerPromoteOrderKind
	PromoteAfter     []string
	BlockedBy        []string
	PromoteOrderNote string
}

func (s *MergeService) pendingOverlayByID(ctx context.Context, chat ChatResults, jobID string) *api.WorkerTask {
	tasks, err := s.openTasks(ctx, chat)
	if err != nil {
		return nil
	}
	jobID = strings.TrimSpace(jobID)
	for _, task := range tasks {
		if task.ID == jobID {
			cp := task
			return &cp
		}
	}
	return nil
}

// landSibling returns what a file would hold once a pending result had landed on
// project. It reports false when the result cannot be read or does not merge.
func (s *MergeService) landSibling(ctx context.Context, chat ChatResults, jobID, rel string, project checkpoint.FileVersion) (checkpoint.FileVersion, bool) {
	task := s.pendingOverlayByID(ctx, chat, jobID)
	if task == nil {
		return checkpoint.FileVersion{}, false
	}
	files, done, err := s.openResultFiles(ctx, chat, task, "")
	if err != nil {
		slog.WarnContext(ctx, "read another result to order a landing", "job_id", jobID, "error", err)
		return checkpoint.FileVersion{}, false
	}
	defer done()
	merge, err := files.land(ctx, rel, project)
	return merge.Result, err == nil && merge.Conflict == ""
}

// apart leaves out the jobs that share changes with task by building on each
// other: what it carries, and what carries it.
func (c ChatResults) apart(ctx context.Context, jobID string, jobIDs []string) []string {
	shared := []string{jobID}
	if line, err := c.Of(jobID); err != nil {
		slog.WarnContext(ctx, "read what a result carries to order its landing", "job_id", jobID, "error", err)
	} else {
		for _, r := range line.Unlanded {
			shared = append(shared, r.JobID)
		}
	}
	carriers, _ := c.CarriedBy(jobID)
	for _, r := range carriers {
		shared = append(shared, r.JobID)
	}
	return slices.DeleteFunc(slices.Clone(jobIDs), func(id string) bool { return slices.Contains(shared, id) })
}

func computePathPromoteOrder(
	ctx context.Context,
	svc *MergeService,
	chat ChatResults,
	task *api.WorkerTask,
	rel string,
	files resultFiles,
	conflicts bool,
	siblingIDs []string,
) PromotePathOrder {
	snapshot, err := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task)).projectSnapshot(task, rel)
	if err != nil {
		return undecidedPathOrder(rel)
	}
	project := snapshot.version()
	siblingIDs = idset.UnionSorted(nil, siblingIDs)
	current, err := files.land(ctx, rel, project)
	switch {
	case err != nil || conflicts && current.Conflict == "":
		return undecidedPathOrder(rel)
	case current.Conflict != "":
		return orderConflictingPath(ctx, svc, chat, files, rel, project, siblingIDs)
	}

	var blockedBy []string
	undecided := false
	for _, sibID := range siblingIDs {
		landed, ok := svc.landSibling(ctx, chat, sibID, rel, project)
		if !ok {
			undecided = true
			continue
		}
		if landed.Equal(project) {
			continue
		}
		after, err := files.land(ctx, rel, landed)
		undecided = undecided || err != nil
		if after.Conflict != "" {
			blockedBy = append(blockedBy, sibID)
		}
	}
	if len(blockedBy) > 0 {
		return PromotePathOrder{
			Path: rel, Order: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: blockedBy,
			PromoteOrderNote: "clean vs current primary; promote before the results in blocked_by or re-preview after they land",
		}
	}
	if undecided {
		return undecidedPathOrder(rel)
	}
	return PromotePathOrder{
		Path: rel, Order: api.WorkerPromoteOrderIndependent,
		PromoteOrderNote: "clean vs current primary; sibling order does not change outcome",
	}
}

// undecidedPathOrder names no result to land first, because none is known to help.
func undecidedPathOrder(rel string) PromotePathOrder {
	return PromotePathOrder{
		Path:  rel,
		Order: api.WorkerPromoteOrderSequential,
		PromoteOrderNote: fmt.Sprintf("shares `%s` with pending siblings, and what their landing would change could not be worked out — "+
			"promote sequentially and re-preview after each landing", rel),
	}
}

// orderConflictingPath lands the siblings on project one after the other until
// the conflicting result merges. A sibling that does not merge is left out.
func orderConflictingPath(
	ctx context.Context,
	svc *MergeService,
	chat ChatResults,
	files resultFiles,
	rel string,
	project checkpoint.FileVersion,
	siblingIDs []string,
) PromotePathOrder {
	var landed []string
	undecided := false
	for _, sibID := range siblingIDs {
		next, ok := svc.landSibling(ctx, chat, sibID, rel, project)
		undecided = undecided || !ok
		if !ok || next.Equal(project) {
			continue
		}
		project, landed = next, append(landed, sibID)
		after, err := files.land(ctx, rel, project)
		undecided = undecided || err != nil
		if err == nil && after.Conflict == "" {
			return PromotePathOrder{
				Path: rel, Order: api.WorkerPromoteOrderCleanAfter, PromoteAfter: landed,
				PromoteOrderNote: "conflict vs current primary; clean once the results in promote_after land",
			}
		}
	}
	// Of several siblings, only this one order was tried.
	if undecided || len(landed) > 0 && len(siblingIDs) > 1 {
		return undecidedPathOrder(rel)
	}
	return PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
}

func enrichAssessmentPromoteOrders(
	ctx context.Context,
	svc *MergeService,
	chat ChatResults,
	task *api.WorkerTask,
	assessment *PromoteAssessment,
) {
	if assessment == nil || task == nil || svc == nil {
		return
	}
	files, done, err := svc.openResultFiles(ctx, chat, task, assessment.checkpointID)
	if err != nil {
		// Its order then reads as undecided, never as independent.
		slog.WarnContext(ctx, "read a result to order its landing", "job_id", task.ID, "error", err)
	} else {
		defer done()
	}
	assessment.PathOrders = nil

	addOrder := func(rel string, siblings []string, conflicts bool) {
		if len(siblings) == 0 {
			siblings = svc.overlapJobsForPath(ctx, chat, rel, task.ID)
		}
		if siblings = chat.apart(ctx, task.ID, siblings); len(siblings) > 0 {
			order := undecidedPathOrder(rel)
			if err == nil {
				order = computePathPromoteOrder(ctx, svc, chat, task, rel, files, conflicts, siblings)
			}
			assessment.PathOrders = append(assessment.PathOrders, order)
		}
	}
	for _, rel := range assessment.CleanPaths {
		addOrder(rel, nil, false)
	}
	for _, c := range assessment.Conflicts {
		addOrder(c.Path, c.OverlapJobIDs, true)
	}
	conflicts := conflictPaths(*assessment)
	assessment.Order = orderResult(*assessment, func(rel string, siblings []string) bool {
		return svc.mergesAfter(ctx, chat, task, files, rel, siblings, slices.Contains(conflicts, rel))
	})
}

func pathOrderByPath(orders []PromotePathOrder) map[string]PromotePathOrder {
	out := map[string]PromotePathOrder{}
	for _, row := range orders {
		if row.Path == "" {
			continue
		}
		out[row.Path] = row
	}
	return out
}

// ResultOrder is how landing a whole result relates to the pending siblings.
type ResultOrder struct {
	Kind api.WorkerPromoteOrderKind
	// After are the siblings after which the whole result merges, and Before
	// those after which a file of it no longer does.
	After, Before []string
}

// orderResult takes the orders of a result's files together. Siblings that
// settle one file count only when no other file conflicts once they landed.
func orderResult(assessment PromoteAssessment, mergesAfter func(rel string, siblings []string) bool) ResultOrder {
	out := ResultOrder{Kind: api.WorkerPromoteOrderIndependent}
	for _, row := range assessment.PathOrders {
		out.After = idset.UnionSorted(out.After, row.PromoteAfter)
		out.Before = idset.UnionSorted(out.Before, row.BlockedBy)
		switch {
		case row.Order == api.WorkerPromoteOrderIndependent:
		case row.Order == api.WorkerPromoteOrderCleanIfFirst && len(assessment.Conflicts) == 0:
			out.Kind = row.Order
		case out.Kind == api.WorkerPromoteOrderIndependent:
			out.Kind = api.WorkerPromoteOrderSequential
		}
	}
	if len(out.After) == 0 {
		return out
	}
	files := slices.Concat(assessment.CleanPaths, conflictPaths(assessment))
	if slices.ContainsFunc(files, func(rel string) bool { return !mergesAfter(rel, out.After) }) {
		out.After = nil
		return out
	}
	out.Kind = api.WorkerPromoteOrderCleanAfter
	out.Before = slices.DeleteFunc(out.Before, func(id string) bool { return slices.Contains(out.After, id) })
	return out
}

// mergesAfter reports whether a file of a result merges once those of the
// siblings that change it landed in turn. conflicts says whether it does now.
func (s *MergeService) mergesAfter(ctx context.Context, chat ChatResults, task *api.WorkerTask, files resultFiles, rel string, siblings []string, conflicts bool) bool {
	changing := s.overlapJobsForPath(ctx, chat, rel, task.ID)
	siblings = slices.DeleteFunc(slices.Clone(siblings), func(id string) bool { return !slices.Contains(changing, id) })
	if len(siblings) == 0 {
		return !conflicts
	}
	snapshot, err := PromoteRootsForTask(task, s.taskRootRefs(ctx, task)).projectSnapshot(task, rel)
	if err != nil {
		return false
	}
	project := snapshot.version()
	for _, id := range siblings {
		landed, ok := s.landSibling(ctx, chat, id, rel, project)
		if !ok {
			return false
		}
		project = landed
	}
	merge, err := files.land(ctx, rel, project)
	return err == nil && merge.Conflict == ""
}

func applyPathOrderToStatus(row api.WorkerPromotePathStatus, order PromotePathOrder) api.WorkerPromotePathStatus {
	if order.Order == "" || order.Order == api.WorkerPromoteOrderIndependent {
		if order.PromoteOrderNote != "" {
			row.PromoteOrder = order.Order
			row.PromoteOrderNote = order.PromoteOrderNote
		}
		return row
	}
	row.PromoteOrder = order.Order
	row.PromoteAfter = append([]string(nil), order.PromoteAfter...)
	row.BlockedBy = append([]string(nil), order.BlockedBy...)
	row.PromoteOrderNote = order.PromoteOrderNote
	return row
}

var errNotAFile = errors.New("not a regular file")

// resultFiles reads the files a result changes, however the host stores it.
type resultFiles interface {
	// versions is a file as the result was given it and as the result leaves it.
	versions(ctx context.Context, rel string) (base, left checkpoint.FileVersion, err error)
	// land is what landing the result's change to a file on project does.
	land(ctx context.Context, rel string, project checkpoint.FileVersion) (checkpoint.FileMerge, error)
}

// openResultFiles opens a job's result: its checkpoint, composed with the
// unlanded results it builds on, or its workspace against the stored baseline.
func (s *MergeService) openResultFiles(ctx context.Context, chat ChatResults, task *api.WorkerTask, checkpointID string) (resultFiles, func(), error) {
	keep := chat.open != nil && (checkpointID == "" || chat.open.judging)
	if keep {
		if files, ok := chat.open.stored[task.ID]; ok {
			return files, func() {}, nil
		}
	}
	var roots []projectroot.RootRef
	if s != nil {
		roots = s.taskRootRefs(ctx, task)
	}
	result, err := chat.openCheckpoint(task, roots, checkpointID)
	if err != nil {
		return nil, nil, err
	}
	store, manifest, promoter := result.store, result.manifest, result.promoter
	if !result.stored {
		return openWorkspaceFiles(ctx, PromoteRootsForTask(task, roots), task)
	}
	if len(manifest.ParentCheckpoints) > 0 {
		plan, err := s.stackedPromotionPlan(ctx, chat, task, roots, manifest, promoter)
		if err != nil {
			return nil, nil, err
		}
		manifest = plan.EffectiveManifest
	}
	files := storedFiles{store: store, entries: make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))}
	for _, entry := range manifest.Entries {
		files.entries[session.QualifyCheckpointPath(entry.Path, roots)] = entry
	}
	if keep {
		if chat.open.stored == nil {
			chat.open.stored = map[string]resultFiles{}
		}
		chat.open.stored[task.ID] = files
	}
	return files, func() {}, nil
}

// workspaceFiles is a result still in its workspace.
type workspaceFiles struct {
	baseline *workspacebaseline.Reader
	promote  PromoteRoots
	task     *api.WorkerTask
}

func openWorkspaceFiles(ctx context.Context, promote PromoteRoots, task *api.WorkerTask) (resultFiles, func(), error) {
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return nil, nil, err
	}
	return workspaceFiles{baseline: baseline, promote: promote, task: task}, func() { _ = baseline.Close() }, nil
}

func (w workspaceFiles) versions(ctx context.Context, rel string) (base, left checkpoint.FileVersion, err error) {
	identity, err := w.promote.locateIdentity(w.task, rel)
	if err != nil {
		return base, left, err
	}
	base.Body, base.Exists, err = w.baseline.Bytes(ctx, projectroot.BaselineDisplayPath(w.promote.Roots, identity.RootID, identity.ScopeRel))
	if err != nil {
		return base, left, err
	}
	left.Body, err = readPromoteFile(identity.Branch)
	left.Exists = err == nil
	if os.IsNotExist(err) {
		err = nil
	}
	return base, left, err
}

func (w workspaceFiles) land(ctx context.Context, rel string, project checkpoint.FileVersion) (checkpoint.FileMerge, error) {
	base, left, err := w.versions(ctx, rel)
	if err != nil {
		return checkpoint.FileMerge{}, err
	}
	// A path without a change, or a workspace that is gone, asks for nothing.
	if left.Equal(base) || project.Equal(base) && !session.OverlayWorkspaceAvailable(w.task) {
		return checkpoint.FileMerge{Result: project}, nil
	}
	return checkpoint.MergeFile(base, project, left), nil
}

// storedFiles is a result stored as a checkpoint.
type storedFiles struct {
	store   *checkpoint.Store
	entries map[string]checkpoint.ManifestEntry
}

func (f storedFiles) versions(_ context.Context, rel string) (base, left checkpoint.FileVersion, err error) {
	entry, ok := f.entries[rel]
	if !ok {
		return base, left, fmt.Errorf("the result does not change %s", rel)
	}
	if len(entry.CandidateBases) > 0 {
		return base, left, fmt.Errorf("%s has more than one possible earlier version", rel)
	}
	if entry.DirectoryReplaced {
		return base, left, fmt.Errorf("%s: %w", rel, errNotAFile)
	}
	if base, err = f.version(rel, entry.Base.Kind, entry.Base.SHA256); err != nil || entry.Deleted {
		return base, left, err
	}
	left, err = f.version(rel, entry.Kind, entry.Final.SHA256)
	return base, left, err
}

func (f storedFiles) version(rel string, kind layeredfs.EntryKind, sha string) (checkpoint.FileVersion, error) {
	switch kind {
	case layeredfs.EntryAbsent:
		return checkpoint.FileVersion{}, nil
	case layeredfs.EntryRegular:
		body, err := f.store.ReadBlob(sha)
		return checkpoint.FileVersion{Exists: err == nil, Body: body}, err
	default:
		return checkpoint.FileVersion{}, fmt.Errorf("%s: %w", rel, errNotAFile)
	}
}

func (f storedFiles) land(ctx context.Context, rel string, project checkpoint.FileVersion) (checkpoint.FileMerge, error) {
	base, left, err := f.versions(ctx, rel)
	if err != nil {
		return checkpoint.FileMerge{}, err
	}
	return checkpoint.MergeFile(base, project, left), nil
}
