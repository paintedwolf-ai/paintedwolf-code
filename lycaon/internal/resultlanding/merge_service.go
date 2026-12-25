// Package resultlanding tries, orders and lands the finished results of workers.
// The life of a worker's job, with every write to its record, is in package worker.
package resultlanding

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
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
	Lanes   *worker.WorkerLanes
	reviews checkpointReviews
}

// PreviewForSession assesses one overlay without changing state.
func (s *MergeService) PreviewForSession(ctx context.Context, sessionID, jobID, detail string, paths []string) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	out, err := s.previewForSession(ctx, sessionID, jobID, detail, paths)
	s.nameOverlaps(ctx, &out)
	return out, err
}

func (s *MergeService) previewForSession(ctx context.Context, sessionID, jobID, detail string, paths []string) (api.WorkerMergeResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil {
		return api.WorkerMergeResult{}, fmt.Errorf("overlay promote service not configured")
	}
	task, ok := s.Queue.Get(jobID)
	if !ok || task == nil {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": jobID})
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
	if err != nil {
		return api.WorkerMergeResult{}, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	task, ok = s.Queue.Get(jobID)
	if !ok || task == nil {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": jobID})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": jobID})
	}
	if strings.TrimSpace(task.WorkspaceRoot) == "" && session.CheckpointStoreDirForTask(task) == "" {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{"job_id": jobID, "reason": "no isolated branch"})
	}
	if task.MergeStatus != api.WorkerMergeStatusPending {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
			"job_id":       jobID,
			"merge_status": string(task.MergeStatus),
		})
	}
	chat, err := s.landableResults(ctx, task)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	lease, err := s.holdBranch(ctx, jobID)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer lease.Release()
	out := api.WorkerMergeResult{
		JobID:     jobID,
		Mode:      "preview",
		AgentType: task.AgentType,
	}
	opts := promoteOutputOpts{Detail: detail}
	checkpointID, err := promotionCheckpointID(task, nil)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	roots := s.reader().taskRootRefs(ctx, task)
	composed, err := s.reader().resolveComposedResult(ctx, chat, task, roots, checkpointID)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	mergePaths, err := s.resolvePreviewMergePaths(ctx, jobID, task, roots, paths, checkpointID, composed.paths)
	if err != nil {
		return api.WorkerMergeResult{}, err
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
		return api.WorkerMergeResult{}, err
	}
	if err := fillMergeResult(ctx, &out, assessment, opts); err != nil {
		return api.WorkerMergeResult{}, err
	}
	s.attachPromoteSpill(out.SpillHostDir, jobID, &out, assessment)
	s.reviews.replace(jobID, assessment.checkpointPreview)
	enrichMergeChangedPaths(&out, *task, s.reports(), ctx)
	EnrichOverlayIntent(&out, task)
	out.Status = api.WorkerMergeStatusPending
	if entriesErr != nil {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Worker changes could not be inspected."}
	} else {
		s.attachSourceEvidence(ctx, task, &out, entries)
	}
	return out, nil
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
	projects worker.ProjectStore
	open     interface {
		ListPendingOverlayPromote(ctx context.Context, sessionID string) ([]api.WorkerTask, error)
	}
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
	r := resultReader{projects: s.Projects}
	if s.Sessions != nil {
		r.open = s.Sessions
	}
	if s.Workspace != nil {
		r.stacks = func() (stackedManifests, error) { return s.Workspace.CheckpointCoordinator() }
	}
	return r
}

func (r resultReader) taskRootRefs(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
	return worker.TaskRootRefs(ctx, task, r.projects)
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
	out.OverlapOverlayIDs = worker.OverlayHandles(ctx, s.Names, out.OverlapJobIDs)
	out.PromoteAfter = worker.OverlayHandles(ctx, s.Names, out.PromoteAfter)
	out.BlockedBy = worker.OverlayHandles(ctx, s.Names, out.BlockedBy)
	out.PathStatus = slices.Clone(out.PathStatus)
	for i := range out.PathStatus {
		out.PathStatus[i].PromoteAfter = worker.OverlayHandles(ctx, s.Names, out.PathStatus[i].PromoteAfter)
		out.PathStatus[i].BlockedBy = worker.OverlayHandles(ctx, s.Names, out.PathStatus[i].BlockedBy)
	}
	out.Rebased = slices.Clone(out.Rebased)
	for i := range out.Rebased {
		if handles := worker.OverlayHandles(ctx, s.Names, []string{out.Rebased[i].OverlayID}); len(handles) == 1 {
			out.Rebased[i].OverlayID = handles[0]
		}
	}
}
