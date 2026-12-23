package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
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

func (s *MergeService) pendingOverlayByID(ctx context.Context, sessionID, jobID string) *api.WorkerTask {
	if s == nil || s.Sessions == nil {
		return nil
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, sessionID)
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

func siblingVerdictForPath(ctx context.Context, svc *MergeService, task *api.WorkerTask, rel string) (promotePathVerdict, bool) {
	if task == nil {
		return promotePathVerdict{}, false
	}
	text, done, err := svc.openResultText(ctx, task, "")
	if err != nil {
		return promotePathVerdict{}, false
	}
	defer done()
	return text.verdict(ctx, rel), true
}

// apart leaves out the jobs whose changes task already carries: the results it
// builds on, and other rounds of its own worker.
func (s *MergeService) apart(ctx context.Context, task *api.WorkerTask, jobIDs []string) []string {
	carried := map[string]bool{task.ID: true}
	for at := task; at != nil && s.Queue != nil; {
		base := strings.TrimSpace(at.EffectiveScope().BaseOverlayID)
		if base == "" || carried[base] {
			break
		}
		carried[base] = true
		at, _ = s.Queue.Get(base)
	}
	worker := s.workerOf(ctx, task.ID)
	return slices.DeleteFunc(slices.Clone(jobIDs), func(id string) bool {
		return carried[id] || worker != "" && s.workerOf(ctx, id) == worker
	})
}

// workerOf names the worker a job was a round of, or is empty.
func (s *MergeService) workerOf(ctx context.Context, jobID string) string {
	if s.Names == nil {
		return ""
	}
	names, ok, err := s.Names.NamesByJob(ctx, jobID)
	if err != nil || !ok {
		return ""
	}
	return names.Worker
}

func computePathPromoteOrder(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	rel string,
	text resultText,
	verdict promotePathVerdict,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	siblingIDs = idset.UnionSorted(nil, siblingIDs)
	if len(siblingIDs) == 0 {
		return out
	}
	branch, present, err := text.left(rel)
	if err != nil || !present {
		return tierAPathOrder(rel, siblingIDs)
	}

	if verdict.isConflict {
		return simulateCleanAfter(ctx, svc, sessionID, task, rel, text, branch, siblingIDs)
	}
	if verdict.noop {
		return out
	}

	var blockedBy []string
	inconclusive := false
	for _, sibID := range siblingIDs {
		sibTask := svc.pendingOverlayByID(ctx, sessionID, sibID)
		sibVerdict, ok := siblingVerdictForPath(ctx, svc, sibTask, rel)
		if !ok {
			inconclusive = true
			continue
		}
		if sibVerdict.noop {
			continue
		}
		if sibVerdict.isConflict {
			inconclusive = true
			continue
		}
		after := assessPromotePathWithContent(ctx, sibVerdict.merged, branch, rel, text, true, true)
		if after.isConflict {
			blockedBy = append(blockedBy, sibID)
		}
	}
	blockedBy = idset.UnionSorted(nil, blockedBy)
	if len(blockedBy) > 0 {
		out.Order = api.WorkerPromoteOrderCleanIfFirst
		out.BlockedBy = blockedBy
		out.PromoteOrderNote = "clean vs current primary; promote before the results in blocked_by or re-preview after they land"
		return out
	}
	if inconclusive {
		return tierAPathOrder(rel, siblingIDs)
	}
	out.PromoteOrderNote = "clean vs current primary; sibling order does not change outcome"
	return out
}

func tierAPathOrder(rel string, siblingIDs []string) PromotePathOrder {
	return PromotePathOrder{
		Path:             rel,
		Order:            api.WorkerPromoteOrderSequential,
		PromoteAfter:     append([]string(nil), siblingIDs...),
		PromoteOrderNote: fmt.Sprintf("shares `%s` with pending siblings — promote sequentially and re-preview after each landing", rel),
	}
}

func simulateCleanAfter(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	rel string,
	text baseText,
	branch string,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	simulated, err := projectText(PromoteRootsForTask(task, svc.taskRootRefs(ctx, task)), task, rel)
	if err != nil {
		return out
	}
	var promoteAfter []string
	for _, sibID := range siblingIDs {
		sibTask := svc.pendingOverlayByID(ctx, sessionID, sibID)
		sibVerdict, ok := siblingVerdictForPath(ctx, svc, sibTask, rel)
		if !ok || sibVerdict.noop || sibVerdict.isConflict {
			continue
		}
		simulated = sibVerdict.merged
		promoteAfter = append(promoteAfter, sibID)
	}
	if len(promoteAfter) == 0 {
		return out
	}
	after := assessPromotePathWithContent(ctx, simulated, branch, rel, text, true, true)
	if after.isConflict || after.noop {
		return out
	}
	out.Order = api.WorkerPromoteOrderCleanAfter
	out.PromoteAfter = idset.UnionSorted(nil, promoteAfter)
	out.PromoteOrderNote = "conflict vs current primary; clean once the results in promote_after land"
	return out
}

func enrichAssessmentPromoteOrders(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	assessment *PromoteAssessment,
) {
	if assessment == nil || task == nil || svc == nil {
		return
	}
	text, done, err := svc.openResultText(ctx, task, assessment.checkpointID)
	if err != nil {
		slog.WarnContext(ctx, "read a result to order its landing", "job_id", task.ID, "error", err)
		return
	}
	defer done()
	assessment.PathOrders = nil

	addOrder := func(rel string, siblings []string, verdict func() promotePathVerdict) {
		if siblings = svc.apart(ctx, task, siblings); len(siblings) > 0 {
			assessment.PathOrders = append(assessment.PathOrders, computePathPromoteOrder(ctx, svc, sessionID, task, rel, text, verdict(), siblings))
		}
	}
	for _, rel := range assessment.CleanPaths {
		addOrder(rel, svc.overlapJobsForPath(ctx, sessionID, rel, task.ID), func() promotePathVerdict { return text.verdict(ctx, rel) })
	}
	for _, c := range assessment.Conflicts {
		siblings := c.OverlapJobIDs
		if len(siblings) == 0 {
			siblings = svc.overlapJobsForPath(ctx, sessionID, c.Path, task.ID)
		}
		addOrder(c.Path, siblings, func() promotePathVerdict { return promotePathVerdict{isConflict: true, conflict: c} })
	}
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

func aggregateOverlayPromoteOrder(orders []PromotePathOrder) (api.WorkerPromoteOrderKind, []string, []string, string) {
	if len(orders) == 0 {
		return api.WorkerPromoteOrderIndependent, nil, nil, ""
	}
	rank := map[api.WorkerPromoteOrderKind]int{
		api.WorkerPromoteOrderIndependent:  0,
		api.WorkerPromoteOrderSequential:   1,
		api.WorkerPromoteOrderCleanAfter:   2,
		api.WorkerPromoteOrderCleanIfFirst: 3,
	}
	best := api.WorkerPromoteOrderIndependent
	var promoteAfter, blockedBy []string
	var notes []string
	for _, row := range orders {
		if rank[row.Order] > rank[best] {
			best = row.Order
		}
		promoteAfter = idset.UnionSorted(promoteAfter, row.PromoteAfter)
		blockedBy = idset.UnionSorted(blockedBy, row.BlockedBy)
		if note := strings.TrimSpace(row.PromoteOrderNote); note != "" {
			notes = append(notes, note)
		}
	}
	sort.Strings(notes)
	note := strings.Join(notes, "; ")
	if len(notes) > 2 {
		note = notes[0] + "; …"
	}
	return best, promoteAfter, blockedBy, note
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

var errNotMergeableText = errors.New("not mergeable text")

// baseText reads a file as a result started from it.
type baseText interface {
	Content(ctx context.Context, rel string) (content string, existed bool, err error)
}

// resultText reads the text files a result changes, however the host stores it.
type resultText interface {
	baseText
	// left is the file as the result leaves it; present is false when it deletes it.
	left(rel string) (content string, present bool, err error)
	// verdict is what landing the file now would do.
	verdict(ctx context.Context, rel string) promotePathVerdict
}

// openResultText opens a job's result: its checkpoint, composed with the
// unlanded results it builds on, or its workspace against the stored baseline.
func (s *MergeService) openResultText(ctx context.Context, task *api.WorkerTask, checkpointID string) (resultText, func(), error) {
	var roots []projectroot.RootRef
	if s != nil {
		roots = s.taskRootRefs(ctx, task)
	}
	promote := PromoteRootsForTask(task, roots)
	store, manifest, promoter, stored, err := session.NewTaskCheckpointPromoter(task, roots, checkpointID)
	if err != nil {
		return nil, nil, err
	}
	if !stored {
		baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
		if err != nil {
			return nil, nil, err
		}
		return workspaceText{Reader: baseline, promote: promote, task: task}, func() { _ = baseline.Close() }, nil
	}
	if len(manifest.ParentCheckpoints) > 0 {
		plan, _, err := s.stackedPromotionPlan(ctx, task, roots, manifest, promoter)
		if err != nil {
			return nil, nil, err
		}
		manifest = plan.EffectiveManifest
	}
	files := make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		files[session.QualifyCheckpointPath(entry.Path, roots)] = entry
	}
	return checkpointText{store: store, files: files, promote: promote, task: task}, func() {}, nil
}

// workspaceText is a result still in its workspace.
type workspaceText struct {
	*workspacebaseline.Reader
	promote PromoteRoots
	task    *api.WorkerTask
}

func (w workspaceText) left(rel string) (string, bool, error) {
	_, raw, present, err := w.promote.ReadPairBytes(w.task, rel)
	if err != nil || !present {
		return "", false, err
	}
	return mergeableText(rel, raw)
}

func (w workspaceText) verdict(ctx context.Context, rel string) promotePathVerdict {
	return assessPromotePath3Way(ctx, w.promote, w.task, rel, w.Reader)
}

// checkpointText is a result stored as a checkpoint.
type checkpointText struct {
	store   *checkpoint.Store
	files   map[string]checkpoint.ManifestEntry
	promote PromoteRoots
	task    *api.WorkerTask
}

func (c checkpointText) Content(_ context.Context, rel string) (string, bool, error) {
	entry, ok := c.files[rel]
	if !ok {
		return "", false, fmt.Errorf("the result does not change %s", rel)
	}
	return c.blob(rel, entry.Base.Kind, entry.Base.SHA256)
}

func (c checkpointText) left(rel string) (string, bool, error) {
	entry, ok := c.files[rel]
	if !ok {
		return "", false, fmt.Errorf("the result does not change %s", rel)
	}
	if entry.Deleted {
		return "", false, nil
	}
	return c.blob(rel, entry.Kind, entry.Final.SHA256)
}

func (c checkpointText) blob(rel string, kind layeredfs.EntryKind, sha string) (string, bool, error) {
	switch kind {
	case layeredfs.EntryAbsent:
		return "", false, nil
	case layeredfs.EntryRegular:
		raw, err := c.store.ReadBlob(sha)
		if err != nil {
			return "", true, err
		}
		return mergeableText(rel, raw)
	default:
		return "", true, fmt.Errorf("%s: %w", rel, errNotMergeableText)
	}
}

func (c checkpointText) verdict(ctx context.Context, rel string) promotePathVerdict {
	unreadable := promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: "unreadable merge inputs"}}
	now, err := projectText(c.promote, c.task, rel)
	if err != nil {
		return unreadable
	}
	left, present, err := c.left(rel)
	if err != nil {
		return unreadable
	}
	return assessPromotePathWithContent(ctx, now, left, rel, c, present, true)
}

// projectText is the project's file now, empty when there is none.
func projectText(promote PromoteRoots, task *api.WorkerTask, rel string) (string, error) {
	identity, err := promote.locateIdentity(task, rel)
	if err != nil {
		return "", err
	}
	raw, _, _, err := readOptionalPromoteFile(identity.Primary)
	if err != nil {
		return "", err
	}
	content, _, err := mergeableText(rel, raw)
	return content, err
}

func mergeableText(rel string, raw []byte) (string, bool, error) {
	text, ok := openPromoteText(raw)
	if !ok {
		return "", true, fmt.Errorf("%s: %w", rel, errNotMergeableText)
	}
	return text.content, true, nil
}
