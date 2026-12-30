package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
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
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	// MergeApplyLapsed reports whether the job's merge lost its owner.
	MergeApplyLapsed(ctx context.Context, jobID string) (bool, error)
	ListMergeApplying(ctx context.Context) ([]string, error)
	SetMergeStatuses(ctx context.Context, updates []MergeStatusUpdate) error
	// WorkerBusy reports whether the job's worker has a later round that has not settled.
	WorkerBusy(ctx context.Context, jobID string) (bool, error)
	CommitPromotion(ctx context.Context, jobID, claimToken string, commit PromotionCommit) error
	ClearWorkerWorkspace(ctx context.Context, jobID string) error
}

type MergeStatusUpdate struct {
	JobID  string
	Status api.WorkerMergeStatus
	// ClaimToken ends the merge that holds the job under this claim.
	ClaimToken string
}

type PromotionCommit struct {
	Plan     obligation.Plan
	Recorder sourceledger.BatchRecorder
	// Documents writes staged editor imports before Records, whose text states reference them.
	Documents     PromotedDocumentWriter
	Records       []sourceledger.RecordInput
	Changes       []sourcefeed.Change
	ChildStatuses []MergeStatusUpdate
	// Carried names the results whose changes this promotion landed with its own.
	Carried []string
}

// PromotedDocumentWriter joins the promotion transaction with staged editor document imports.
type PromotedDocumentWriter interface {
	CommitTx(ctx context.Context, tx *sql.Tx) error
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
	Branches  WorkerBranches
	Store     MergeStore
	Reports   ChangeReportDeps
	Evidence  SourceEvidenceContext
	Workspace WorkerWorkspaceManager
	Reject    *guidance.StaticRejectFormatter
	// Results names the worker and result a refused job belongs to.
	Names         JobNamer
	Sessions      MergeSessionLister
	Reconcile     MergeReconcileRegistrar
	Captures      PromoteCapture
	Coord         WorkerCoordinationCleanup
	OnPromoted    func(ctx context.Context, task api.WorkerTask)
	Projects      ProjectStore
	SessionRoots  SessionRootsResolver
	Scans         OverlayScanHook
	SourceLedger  sourceledger.PromoteRecorder
	SourceHistory sourceledger.JobHistory
	Documents     OverlayDocumentSynchronizer
	DataDir       string
	// Accounted hears of the result a rejection accounted for, so the
	// checklist latch can release it.
	Accounted func(sessionID string, jobIDs []string)
	// Lanes keeps a worker's lane through landing and rejection; its next
	// round refreshes or resets it.
	Lanes   *WorkerLanes
	reviews checkpointReviews
}

// PreviewForSession assesses one overlay without changing state.
func (s *MergeService) PreviewForSession(ctx context.Context, sessionID, jobID, detail string, paths []string) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	out, err := s.previewForSession(ctx, sessionID, jobID, detail, paths)
	err = s.refuseUnreadableResult(ctx, jobID, err)
	s.nameOverlaps(ctx, &out)
	return out, err
}

// refuseUnreadableResult says what is left of a result whose saved copy is gone.
func (s *MergeService) refuseUnreadableResult(ctx context.Context, jobID string, err error) error {
	var unreadable *session.ResultUnreadableError
	if !errors.As(err, &unreadable) {
		return err
	}
	slog.WarnContext(ctx, "worker result cannot be read", "job_id", jobID, "err", err)
	data := map[string]any{"job_id": strings.TrimSpace(jobID)}
	if info, statErr := os.Stat(unreadable.WorkspaceRoot); statErr == nil && info.IsDir() {
		data["path"] = unreadable.WorkspaceRoot
	}
	return s.reject(ctx, policycode.OverlayResultUnreadable, data)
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
	checkpointID, err := promotionCheckpointID(ctx, task, nil)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	roots := s.taskRootRefs(ctx, task)
	composed, err := s.resolveComposedResult(ctx, chat, task, roots, checkpointID)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	mergePaths, err := s.resolvePreviewMergePaths(ctx, jobID, task, roots, paths, checkpointID, composed.paths)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	out.Paths = mergePaths
	out.SpillHostDir = s.hostDataDirFor(task)
	out.SuggestedPaths = workercompletion.SuggestedPaths(task)
	out.FilterFolder = detectPreviewFilterFolder(paths, mergePaths)
	entries := composed.entries
	var entriesErr error
	if !composed.hasCheckpoint {
		entries, entriesErr = session.InspectOverlayChangedEntries(ctx, task, roots, checkpointID)
	}
	if entriesErr == nil {
		attachOverlayChangedEntries(&out, entries, mergePaths)
	}
	assessment, err := s.assessMerge(ctx, chat, task, mergePaths, checkpointID, nil)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	if err := fillMergeResult(ctx, &out, assessment, opts); err != nil {
		return api.WorkerMergeResult{}, err
	}
	s.attachPromoteSpill(out.SpillHostDir, jobID, &out, assessment)
	s.registerReconcilePaths(sessionID, assessment)
	enrichMergeChangedPaths(&out, *task, s.reports(), ctx)
	EnrichOverlayIntent(&out, task)
	out.Status = api.WorkerMergeStatusPending
	if entriesErr != nil {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Worker changes could not be inspected."}
	} else {
		s.attachSourceEvidence(ctx, task, &out, entries, checkpointID)
	}
	s.reviews.replace(jobID, assessment.checkpointPreview, assessment.shownFiles())
	s.recordPromoteOutput(sessionID, jobID, &out)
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

func (s *MergeService) attachSourceEvidence(ctx context.Context, task *api.WorkerTask, out *api.WorkerMergeResult, entries []workercompletion.ChangedEntry, checkpointID string) {
	if s == nil || out == nil || task == nil {
		return
	}
	if s.Evidence.Workspaces == nil || s.Evidence.JobMessages == nil || s.Evidence.SourceRuns == nil || task.ChildSessionID == "" {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Workspace observations are unavailable."}
		return
	}
	messages, err := s.Evidence.JobMessages(ctx, task.ChildSessionID, task.ID)
	var runs []workercompletion.WorkerInvocationReceipt
	if err == nil {
		runs, err = s.Evidence.SourceRuns(ctx, task.ChildSessionID)
	}
	if err != nil {
		out.SourceEvidence = &api.WorkerSourceEvidence{Kind: "source_validation", Status: workercompletion.EvidenceStatusUnmet, Reason: "Validation evidence could not be loaded."}
		return
	}
	proof, err := session.OverlaySourceProofForEntries(s.Evidence.Workspaces, task, entries, messages, runs, s.Evidence.command(ctx, task), checkpointID)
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

// assessMerge assesses mergePaths, given the choices already made for a checkpoint's paths.
func (s *MergeService) assessMerge(ctx context.Context, chat ChatResults, task *api.WorkerTask, mergePaths []string, checkpointID string, choices map[string]checkpoint.ConflictResolution) (PromoteAssessment, error) {
	if task == nil {
		return PromoteAssessment{}, nil
	}
	if assessment, ok, err := assessCheckpointTask(ctx, s, chat, task, mergePaths, checkpointID, choices); ok || err != nil {
		return assessment, err
	}
	return AssessPromotePaths3Way(ctx, s, chat, task, mergePaths)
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

func (s *MergeService) reports() ChangeReportDeps {
	if s == nil {
		return ChangeReportDeps{}
	}
	return s.Reports
}

func (s *MergeService) reject(ctx context.Context, code policycode.Code, data map[string]any) error {
	var formatter *guidance.StaticRejectFormatter
	var refs JobNamer
	if s != nil {
		formatter, refs = s.Reject, s.Names
	}
	return toolrejection.FormatDecisionReject(code, withResultRef(ctx, refs, data), formatter)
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
	if changed, err := session.InspectOverlayChanges(ctx, &task, roots, checkpointID); err == nil {
		for _, p := range changed {
			add(p)
		}
	}
	return out
}

func (s *MergeService) taskRootRefs(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
	var projects ProjectStore
	if s != nil {
		projects = s.Projects
	}
	return TaskRootRefs(ctx, task, projects)
}

type MergeReconcileRegistrar interface {
	SetMergeReconcilePaths(sessionID string, paths []string)
	ClearMergeReconcilePaths(sessionID string)
	RecordPromotePathStatus(sessionID, jobID string, statuses []api.WorkerPromotePathStatus)
	RecordOverlayPreviewSummary(sessionID, jobID string, out *api.WorkerMergeResult)
	ClearPromotePathStatus(sessionID, jobID string)
}
type PromoteCapture interface {
	RecordPromotedPrimaryPaths(context.Context, string, []tools.PrimaryMutation)
}
