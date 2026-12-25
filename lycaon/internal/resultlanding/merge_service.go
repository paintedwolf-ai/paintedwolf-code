// Package resultlanding tries, orders and lands the finished results of workers.
// The life of a worker's job, with every write to its record, is in package worker.
package resultlanding

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// mergeHostPurpose names the Git a merge operation runs: the coordinator
// chose the operation inside its tool call, not the commands that carry it out.
const mergeHostPurpose = "worker_merge"

// MergeQueue loads worker jobs and materializes their branches.
type MergeQueue interface {
	Get(jobID string) (*api.WorkerTask, bool)
}

// MergeStore persists leased promotion state.
type MergeStore interface {
	BeginMergeApply(ctx context.Context, jobID string) (claimToken string, ok bool, err error)
	RenewMergeApply(ctx context.Context, jobID, claimToken string) (bool, error)
	ReleaseMergeApply(ctx context.Context, jobID, claimToken string) error
	ReclaimExpiredMergeApply(ctx context.Context, jobID string) (claimToken string, ok bool, err error)
	ListMergeApplying(ctx context.Context) ([]string, error)
	SetMergeStatus(ctx context.Context, jobID string, status api.WorkerMergeStatus) error
	SetMergeStatuses(ctx context.Context, updates []worker.MergeStatusUpdate) error
	// WorkerBusy reports whether the job's worker has a later round that has not settled.
	WorkerBusy(ctx context.Context, jobID string) (bool, error)
	CommitPromotion(ctx context.Context, jobID, claimToken string, commit worker.PromotionCommit) error
	ClearWorkerWorkspace(ctx context.Context, jobID string) error
}

// MergeSessionLister supplies pending and live overlay sets.
type MergeSessionLister interface {
	ListPendingOverlayPromote(ctx context.Context, sessionID string) ([]api.WorkerTask, error)
	ListLiveOverlaysForSession(ctx context.Context, sessionID string) ([]api.WorkerTask, error)
}

// WorkerCoordinationCleanup releases landed worker coordination state.
type WorkerCoordinationCleanup interface {
	ReleaseReservations(ctx context.Context, parentSessionID, jobID string) error
}

// OverlayScanHook runs promotion scan obligations.
type OverlayScanHook interface {
	PrepareOverlayPromotion(ctx context.Context, task api.WorkerTask, appliedPaths, deletedPaths []string) (obligation.Plan, error)
	PublishObligation(ctx context.Context, plan obligation.Plan) error
}

// OverlayDocumentSynchronizer holds open editor documents across a promotion so
// their imports commit atomically with it.
type OverlayDocumentSynchronizer interface {
	HoldPromotedDocuments(ctx context.Context, p *project.Project, refs []editordoc.PathRef) (editordoc.PromotedDocumentHold, error)
}

// MergeService applies coordinator merge tools to worker branches.
type MergeService struct {
	Queue     MergeQueue
	Branches  worker.WorkerBranches
	Store     MergeStore
	Reports   worker.ChangeReportDeps
	Evidence  worker.SourceEvidenceContext
	Workspace worker.WorkerWorkspaceManager
	Reject    *guidance.StaticRejectFormatter
	// Names gives the worker and result a refused job belongs to.
	Names      worker.JobNamer
	Sessions   MergeSessionLister
	Captures   PromoteCapture
	Coord      WorkerCoordinationCleanup
	OnPromoted func(ctx context.Context, task api.WorkerTask)
	Projects   worker.ProjectStore
	Scans      OverlayScanHook
	Sources    PromotionSources
	DataDir    string
	// Accounted hears of the result a rejection accounted for, so the
	// checklist latch can release it.
	Accounted func(sessionID string, jobIDs []string)
	// Lanes keeps a worker's lane through landing and rejection; its next
	// round refreshes or resets it.
	Lanes *worker.WorkerLanes
	// Orders says how a result lands among the other open ones of its chat.
	Orders interface {
		Judged(ctx context.Context, sessionID, jobID string) (judged overlayplan.Judged, ok bool, err error)
	}
	reviews checkpointReviews
}

// PreviewForSession assesses one overlay without changing state.
func (s *MergeService) PreviewForSession(ctx context.Context, sessionID, jobID, detail string, paths []string) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	tried, err := s.tryPreview(ctx, sessionID, jobID, paths)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	out := tried.out
	if err := s.orderAmongOthers(ctx, tried.task.ParentSessionID, out.JobID, &tried.assessment); err != nil {
		return api.WorkerMergeResult{}, err
	}
	if err := fillMergeResult(ctx, &out, tried.assessment, promoteOutputOpts{Detail: detail}); err != nil {
		return api.WorkerMergeResult{}, err
	}
	s.attachPromoteSpill(out.SpillHostDir, out.JobID, &out, tried.assessment)
	enrichMergeChangedPaths(&out, *tried.task, s.reports(), ctx)
	EnrichOverlayIntent(&out, tried.task)
	out.Status = api.WorkerMergeStatusPending
	if tried.uninspected != nil {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Worker changes could not be inspected."}
	} else {
		s.attachSourceEvidence(ctx, tried.task, &out, tried.entries)
	}
	s.nameOverlaps(ctx, &out)
	return out, nil
}

// triedPreview is one result merged with the project, without the other results.
type triedPreview struct {
	task       *api.WorkerTask
	out        api.WorkerMergeResult
	assessment PromoteAssessment
	entries    []workercompletion.ChangedEntry
	// uninspected is why entries are not known.
	uninspected error
}

// tryPreview merges the result while nothing lands, and holds a landing to it.
func (s *MergeService) tryPreview(ctx context.Context, sessionID, jobID string, paths []string) (triedPreview, error) {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil {
		return triedPreview{}, fmt.Errorf("overlay promote service not configured")
	}
	task, ok := s.Queue.Get(jobID)
	if !ok || task == nil {
		return triedPreview{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": jobID})
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
	if err != nil {
		return triedPreview{}, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	task, ok = s.Queue.Get(jobID)
	if !ok || task == nil {
		return triedPreview{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": jobID})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return triedPreview{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": jobID})
	}
	if strings.TrimSpace(task.WorkspaceRoot) == "" && session.CheckpointStoreDirForTask(task) == "" {
		return triedPreview{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{"job_id": jobID, "reason": "no isolated branch"})
	}
	if task.MergeStatus != api.WorkerMergeStatusPending {
		return triedPreview{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
			"job_id":       jobID,
			"merge_status": string(task.MergeStatus),
		})
	}
	chat, err := s.landableResults(ctx, task)
	if err != nil {
		return triedPreview{}, err
	}
	lease, err := s.holdBranch(ctx, jobID)
	if err != nil {
		return triedPreview{}, err
	}
	defer lease.Release()
	out := api.WorkerMergeResult{
		JobID:     jobID,
		Mode:      "preview",
		AgentType: task.AgentType,
	}
	checkpointID, err := promotionCheckpointID(task, nil)
	if err != nil {
		return triedPreview{}, err
	}
	roots := s.reader().taskRootRefs(ctx, task)
	composed, err := s.reader().resolveComposedResult(ctx, chat, task, roots, checkpointID)
	if err != nil {
		return triedPreview{}, err
	}
	mergePaths, err := s.resolvePreviewMergePaths(ctx, jobID, task, roots, paths, checkpointID, composed.paths)
	if err != nil {
		return triedPreview{}, err
	}
	out.Paths = mergePaths
	out.SpillHostDir = s.hostDataDirFor(task)
	out.SuggestedPaths = taskSuggestedPaths(task)
	out.FilterFolder = detectPreviewFilterFolder(paths, mergePaths)
	entries := composed.entries
	var entriesErr error
	if !composed.hasCheckpoint {
		entries, entriesErr = session.InspectOverlayChangedEntries(ctx, task, roots, checkpointID)
	}
	if entriesErr == nil {
		attachOverlayChangedEntries(&out, entries, mergePaths)
	}
	assessment, err := s.reader().assessMerge(ctx, chat, task, mergePaths, checkpointID)
	if err != nil {
		return triedPreview{}, err
	}
	s.reviews.replace(jobID, assessment.checkpointPreview)
	return triedPreview{task: task, out: out, assessment: assessment, entries: entries, uninspected: entriesErr}, nil
}

func (s *MergeService) resolvePreviewMergePaths(ctx context.Context, jobID string, task *api.WorkerTask, roots []projectroot.RootRef, paths []string, checkpointID string, changed []string) ([]string, error) {
	var mergePaths []string
	if len(paths) > 0 {
		mergePaths = normalizeMergePaths(ctx, paths, *task, roots, checkpointID)
		validated, err := validatePromotePaths(task, roots, changed, mergePaths)
		if err != nil {
			return nil, err
		}
		mergePaths = validated
	} else {
		mergePaths = changed
	}
	if len(mergePaths) == 0 {
		sample, _ := BoundRejectPathList(changed)
		return nil, s.reject(ctx, policycode.OverlayPromoteNoPaths, map[string]any{"job_id": jobID, "remaining_overlay_paths": sample})
	}
	return mergePaths, nil
}

func (s *MergeService) overlayMessages(ctx context.Context, task *api.WorkerTask) []api.Message {
	if s == nil || task == nil || s.Reports.Messages == nil {
		return nil
	}
	childID := strings.TrimSpace(task.ChildSessionID)
	if childID == "" {
		return nil
	}
	msgs, err := s.Reports.Messages(ctx, childID)
	if err != nil {
		return nil
	}
	return msgs
}

func (s *MergeService) attachSourceEvidence(ctx context.Context, task *api.WorkerTask, out *api.WorkerMergeResult, entries []workercompletion.ChangedEntry) {
	if s == nil || out == nil || task == nil {
		return
	}
	if s.Evidence.Workspaces == nil {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Workspace observations are unavailable."}
		return
	}
	var runs []workercompletion.WorkerInvocationReceipt
	if s.Reports.SourceRuns != nil {
		var err error
		runs, err = s.Reports.SourceRuns(ctx, task.ChildSessionID)
		if err != nil {
			out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Validation evidence could not be loaded."}
			return
		}
	}
	proof, err := session.OverlaySourceProofForEntries(s.Evidence.Workspaces, task, entries, s.overlayMessages(ctx, task), runs, s.Evidence.Command(ctx, task), s.Evidence.Revision(ctx, task))
	if err != nil {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Workspace changes could not be summarized."}
		return
	}
	status, reason, refs := workercompletion.SourceEvidenceView(proof)
	ev := &api.WorkerSourceEvidence{
		Kind:             "source_validation",
		Status:           status,
		SourceRevision:   proof.SourceRevision,
		SourceRootDigest: proof.SourceRootDigest,
	}
	if status != workercompletion.EvidenceStatusSatisfied {
		ev.Status = workercompletion.EvidenceStatusUnmet
		ev.Reason = reason
	} else {
		ev.EvidenceRefs = refs
	}
	out.SourceEvidence = ev
}

func (r resultReader) assessMerge(ctx context.Context, chat ChatResults, task *api.WorkerTask, mergePaths []string, checkpointID string) (PromoteAssessment, error) {
	if task == nil {
		return PromoteAssessment{}, nil
	}
	if assessment, ok, err := r.assessCheckpointTask(ctx, chat, task, mergePaths, checkpointID); ok || err != nil {
		return assessment, err
	}
	return r.assessWorkspaceFiles(ctx, chat, task, mergePaths)
}

func (s *MergeService) hostDataDirFor(task *api.WorkerTask) string {
	if task == nil {
		return ""
	}
	dataDir := ""
	if s != nil {
		dataDir = s.DataDir
	}
	if id := strings.TrimSpace(task.ProjectID); id != "" {
		dir, err := project.EnsureHostDataDir(dataDir, id)
		if err == nil {
			return dir
		}
	}
	if dir := project.PathKeyedHostDataDir(dataDir, task.WorkspacePath); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
		return dir
	}
	return strings.TrimSpace(task.WorkspacePath)
}

func (s *MergeService) reports() worker.ChangeReportDeps {
	if s == nil {
		return worker.ChangeReportDeps{}
	}
	return s.Reports
}

func (s *MergeService) reject(ctx context.Context, code policycode.Code, data map[string]any) error {
	var formatter *guidance.StaticRejectFormatter
	var refs worker.JobNamer
	if s != nil {
		formatter, refs = s.Reject, s.Names
	}
	return toolrejection.FormatDecisionReject(code, worker.WithResultRef(ctx, refs, data), formatter)
}

func normalizeMergePaths(ctx context.Context, paths []string, task api.WorkerTask, roots []projectroot.RootRef, checkpointID string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range paths {
		add(p)
	}
	if len(out) > 0 {
		return out
	}
	for _, p := range session.OverlayWorkspaceChangedPaths(ctx, &task, roots, checkpointID) {
		add(p)
	}
	return out
}

// resultReader reads what the open results of a chat change and tries how they
// merge, for the board, for a preview and for a landing. Nothing it holds can
// write to the project, to a store or to a job.
type resultReader struct {
	// roots are the roots a job's paths are spelled against.
	roots  func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef
	stacks func() (stackedManifests, error)
}

// stackedManifests composes what a result changes with the unlanded results it builds on.
type stackedManifests interface {
	EffectiveManifest(ctx context.Context, checkpointID string, unlanded []string) (checkpoint.Manifest, []string, error)
}

func (s *MergeService) reader() resultReader {
	if s == nil {
		return resultReader{}
	}
	r := resultReader{roots: func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
		return worker.TaskRootRefs(ctx, task, s.Projects)
	}}
	if s.Workspace != nil {
		r.stacks = func() (stackedManifests, error) { return s.Workspace.CheckpointCoordinator() }
	}
	return r
}

func (r resultReader) taskRootRefs(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
	if r.roots == nil {
		return nil
	}
	return r.roots(ctx, task)
}

type PromoteCapture interface {
	RecordPromotedPrimaryPaths(context.Context, string, []tools.PrimaryMutation)
}

// nameOverlaps names the sibling and stacked results a merge result refers to by
// their handles. Rows are copied first: the promotion cache keeps their jobs.
func (s *MergeService) nameOverlaps(ctx context.Context, out *api.WorkerMergeResult) {
	if s == nil || out == nil {
		return
	}
	out.OverlapOverlayIDs = overlayHandles(ctx, s.Names, out.OverlapJobIDs)
	out.PromoteAfter = overlayHandles(ctx, s.Names, out.PromoteAfter)
	out.BlockedBy = overlayHandles(ctx, s.Names, out.BlockedBy)
	out.PathStatus = slices.Clone(out.PathStatus)
	for i := range out.PathStatus {
		out.PathStatus[i].PromoteAfter = overlayHandles(ctx, s.Names, out.PathStatus[i].PromoteAfter)
		out.PathStatus[i].BlockedBy = overlayHandles(ctx, s.Names, out.PathStatus[i].BlockedBy)
	}
	out.Rebased = slices.Clone(out.Rebased)
	for i := range out.Rebased {
		if handles := overlayHandles(ctx, s.Names, []string{out.Rebased[i].OverlayID}); len(handles) == 1 {
			out.Rebased[i].OverlayID = handles[0]
		}
	}
}

// overlayHandles maps jobs to their result handles; a job without a settled
// worker result has none and is left out.
func overlayHandles(ctx context.Context, refs worker.JobNamer, jobIDs []string) []string {
	if refs == nil {
		return nil
	}
	var out []string
	for _, id := range jobIDs {
		names, ok, err := refs.NamesByJob(ctx, id)
		if err != nil {
			slog.WarnContext(ctx, "name an overlapping job", "job_id", id, "error", err)
			continue
		}
		if ok && names.Handle != "" {
			out = append(out, names.Handle)
		}
	}
	return out
}
