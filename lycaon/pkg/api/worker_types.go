package api

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ParseWorkerSummaryStatus returns the settlement status a value names, and
// false for any value outside the WorkerSummaryStatus vocabulary.
func ParseWorkerSummaryStatus(value string) (WorkerSummaryStatus, bool) {
	for _, status := range allWorkerSummaryStatusValues {
		if string(status) == value {
			return status, true
		}
	}
	return "", false
}

// DeclaredStatus returns the settlement status the result declares, and false
// when it declares none the host recognizes.
func (r WorkerResult) DeclaredStatus() (WorkerSummaryStatus, bool) {
	return ParseWorkerSummaryStatus(r.Status)
}

type SpawnReason string

const (
	SpawnReasonInitial      SpawnReason = "initial"
	SpawnReasonRetry        SpawnReason = "retry"
	SpawnReasonHumanRequest SpawnReason = "human_request"
	SpawnReasonCloseout     SpawnReason = "closeout"
)

// WorkerBlockerClass identifies a structured decision boundary.
type WorkerBlockerClass string

const (
	WorkerBlockerDecision   WorkerBlockerClass = "decision"
	WorkerBlockerCheckpoint WorkerBlockerClass = "checkpoint"
	WorkerBlockerSandbox    WorkerBlockerClass = "sandbox"
)

// WorkerCarriesOn reports a settled round that the worker's next round follows.
func WorkerCarriesOn(nextRound int, nextRefused WorkerRoundNextRefused) bool {
	return nextRound > 0 && nextRefused == ""
}

// WorkerTaskCharter is a bounded worker assignment.
type WorkerTaskCharter struct {
	SharedContext string             `json:"shared_context,omitempty"`
	Goal          string             `json:"goal"`
	KnownFacts    []string           `json:"known_facts,omitempty"`
	Constraints   []string           `json:"constraints,omitempty"`
	DoneWhen      []string           `json:"done_when"`
	ContextRefs   []string           `json:"context_refs,omitempty"`
	Supplement    *WorkerTaskCharter `json:"supplement,omitempty"`
}

// ResolveExecutionTarget applies the documented local target only to an
// omitted selection. An unknown target must never schedule a local job.
func ResolveExecutionTarget(target ExecutionTarget) (ExecutionTarget, error) {
	switch target {
	case "", ExecutionTargetLocal:
		return ExecutionTargetLocal, nil
	case ExecutionTargetRunner:
		return target, nil
	}
	return "", fmt.Errorf("unknown execution target %q", target)
}

// Valid reports whether the mode belongs to the declared vocabulary.
func (mode TaskScopeMode) Valid() bool { return slices.Contains(allTaskScopeModeValues, mode) }

func readScope() TaskScope {
	return TaskScope{Mode: TaskScopeModeRead}
}

// TaskScopeFromArgs reads scope out of task() tool args. Absent scope is read mode.
func TaskScopeFromArgs(args map[string]any) (TaskScope, error) {
	raw, ok := args["scope"]
	if !ok || raw == nil {
		return readScope(), nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return TaskScope{}, fmt.Errorf("scope must be an object")
	}
	var scope TaskScope
	if rawMode, present := m["mode"]; present {
		mode, ok := rawMode.(string)
		if !ok {
			return TaskScope{}, fmt.Errorf("scope mode must be a string")
		}
		scope.Mode = TaskScopeMode(strings.TrimSpace(mode))
		if scope.Mode != "" && !scope.Mode.Valid() {
			return TaskScope{}, fmt.Errorf("unknown task scope mode %q", scope.Mode)
		}
	}
	if base, _ := m["base_overlay_id"].(string); strings.TrimSpace(base) != "" {
		scope.BaseOverlayID = strings.TrimSpace(base)
	}
	switch paths := m["paths"].(type) {
	case []any:
		for _, item := range paths {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				scope.Paths = append(scope.Paths, strings.TrimSpace(s))
			}
		}
	case []string:
		for _, s := range paths {
			if strings.TrimSpace(s) != "" {
				scope.Paths = append(scope.Paths, strings.TrimSpace(s))
			}
		}
	}
	return scope.Normalized(), nil
}

// Normalized returns scope with default read mode and trimmed paths.
func (s TaskScope) Normalized() TaskScope {
	result := readScope()
	if s.Mode != "" {
		result.Mode = s.Mode
	}
	paths := make([]string, 0, len(s.Paths))
	for _, p := range s.Paths {
		p = strings.TrimSpace(p)
		if p != "" {
			paths = append(paths, p)
		}
	}
	result.Paths = paths
	result.BaseOverlayID = strings.TrimSpace(s.BaseOverlayID)
	return result
}

// IsWrite reports whether task mode uses a write overlay.
func (s TaskScope) IsWrite() bool {
	return s.Normalized().Mode == TaskScopeModeWrite
}

// Summary renders task mode and focus for roster lines.
func (s TaskScope) Summary() string {
	s = s.Normalized()
	mode := string(s.Mode)
	if len(s.Paths) == 0 {
		return mode
	}
	if len(s.Paths) == 1 {
		return mode + " · focus: " + s.Paths[0]
	}
	return mode + " · focus: " + s.Paths[0] + " (+ " + strconv.Itoa(len(s.Paths)-1) + " more)"
}

// WorkerPromotePathOutcome tracks one observed path through promotion.
type WorkerPromotePathOutcome string

const (
	WorkerPromotePathOutcomeClean    WorkerPromotePathOutcome = "clean"
	WorkerPromotePathOutcomeConflict WorkerPromotePathOutcome = "conflict"
	WorkerPromotePathOutcomeApplied  WorkerPromotePathOutcome = "applied"
	WorkerPromotePathOutcomeDropped  WorkerPromotePathOutcome = "dropped"
)

// Worker overlay promote conflict reason codes (promote_overlay JSON).
const (
	WorkerPromoteReasonThreeWayUnresolved = "three_way_unresolved"
	WorkerPromoteReasonBranchMissing      = "overlay_branch_missing"
	WorkerPromoteReasonArtifact           = "artifact_opaque"
	WorkerPromoteReasonEncodingChanged    = "encoding_changed"
	WorkerPromoteReasonSharedTarget       = "shared_target"
	WorkerPromoteReasonUnreadable         = "unreadable"
)

// Clone gives the recipient its own list of worker names.
func (u *WorkerUnknownOverlap) Clone() *WorkerUnknownOverlap {
	if u == nil {
		return nil
	}
	out := *u
	out.Workers = slices.Clone(u.Workers)
	return &out
}

// WorkerPromoteConflictTier classifies why a path conflicts (language-agnostic).
type WorkerPromoteConflictTier string

const (
	// WorkerPromoteConflictTierLineShift — high hunk_count from offset drift after siblings landed.
	WorkerPromoteConflictTierLineShift WorkerPromoteConflictTier = "line_shift"
	// WorkerPromoteConflictTierOverlappingEdit — few hunks with distinct primary vs branch bodies.
	WorkerPromoteConflictTierOverlappingEdit WorkerPromoteConflictTier = "overlapping_edit"
	// WorkerPromoteConflictTierArtifact — binary or opaque bytes; host proposes keep_ours or drop.
	WorkerPromoteConflictTierArtifact WorkerPromoteConflictTier = "artifact"
)

// WorkerPromoteResolutionAction names host-resolved merge intents for promote_overlay.
type WorkerPromoteResolutionAction string

const (
	// Plain-language merge verbs the coordinator picks per conflicting path.
	WorkerPromoteResolutionActionDrop       WorkerPromoteResolutionAction = "drop"        // don't land this path
	WorkerPromoteResolutionActionKeepTheirs WorkerPromoteResolutionAction = "keep_theirs" // take the worker's version
	WorkerPromoteResolutionActionKeepOurs   WorkerPromoteResolutionAction = "keep_ours"   // keep primary's version
	WorkerPromoteResolutionActionKeepBoth   WorkerPromoteResolutionAction = "keep_both"   // take the host's reconciled union
)

// WorkerPromoteResolution resolves one conflicting promotion path.
type WorkerPromoteResolution struct {
	Path    string                        `json:"path"`
	Action  WorkerPromoteResolutionAction `json:"action,omitempty"`
	Content string                        `json:"content,omitempty"`
	Hunks   []WorkerPromoteHunkResolution `json:"hunks,omitempty"`
}

// PromoteOverlayInput is the host promote_overlay request beyond overlay_id.
type PromoteOverlayInput struct {
	Detail      string                    `json:"detail,omitempty"`
	Resolutions []WorkerPromoteResolution `json:"resolutions,omitempty"`
	// ToolCallID links landed ledger rows to their promotion.
	ToolCallID string `json:"-"`
	// UserTurn stamps landed rows with their turn ordinal.
	UserTurn int `json:"-"`
}

type overlayChangedEntry struct {
	Path    string `json:"-"`
	Kind    string `json:"-"`
	Deleted bool   `json:"-"`
}

// LandedText is one file that a promotion wrote, with its content before and
// after.
type LandedText struct {
	Path    string `json:"-"`
	Before  []byte `json:"-"`
	Existed bool   `json:"-"`
	After   []byte `json:"-"`
	// BeforeLarge means that the earlier content is too large to be here.
	BeforeLarge bool `json:"-"`
}

// WorkerMergeResult is the promote_overlay / preview_overlay tool response.
type WorkerMergeResult struct {
	// OverlayPromotion is host-only transcript metadata.
	OverlayPromotion *OverlayPromotion `json:"-"`
	LandedTexts      []LandedText      `json:"-"`
	// LandedPaths are the absolute paths of what the landing changed.
	LandedPaths []string `json:"-"`
	// Repositories says where commits are that the landing could not bring into the project.
	Repositories string `json:"-"`
	// PathDeltas are the changes of each path, for the readers that show a whole path.
	PathDeltas map[string]WorkerPathDelta `json:"-"`
	// Host-only projection inputs (never serialized on the Den API).
	ChangedEntries []overlayChangedEntry `json:"-"`
	SuggestedPaths []string              `json:"-"`
	FilterFolder   string                `json:"-"`
	SpillHostDir   string                `json:"-"`
	SpillID        string                `json:"-"`
	SpillMaxBytes  int                   `json:"-"`
	// JobID is host identity; the coordinator addresses the result by handle.
	JobID        string                    `json:"-"`
	ResultHandle string                    `json:"result_handle"`
	Mode         string                    `json:"mode"`
	Status       WorkerMergeStatus         `json:"merge_status,omitempty"`
	AgentType    string                    `json:"agent_type,omitempty"`
	Paths        []string                  `json:"paths,omitempty"`
	ChangedPaths []string                  `json:"changed_paths,omitempty"`
	CleanPaths   []string                  `json:"clean_paths,omitempty"`
	Applied      []string                  `json:"applied,omitempty"`
	PathStatus   []WorkerPromotePathStatus `json:"path_status,omitempty"`
	// OverlapOverlayIDs are the result handles of pending siblings that share paths.
	OverlapOverlayIDs []string                      `json:"overlap_overlay_ids,omitempty"`
	UnknownOverlap    *WorkerUnknownOverlap         `json:"unknown_overlap,omitempty"`
	ConflictDigest    []WorkerPromoteConflictDigest `json:"conflict_digest,omitempty"`
	Conflicts         []WorkerMergeConflict         `json:"conflicts,omitempty"`
	OverlayIntent     *WorkerOverlayIntent          `json:"overlay_intent,omitempty"`
	SpillPath         string                        `json:"spill_path,omitempty"` // host-data-relative (promote-spills/…); never absolute ~/.config/paintedwolf
	ReadyResolutions  []WorkerReadyResolution       `json:"ready_resolutions,omitempty"`
	Error             string                        `json:"error,omitempty"`
	// Rebased lists children rebased after this overlay lands.
	Rebased []OverlayRebaseOutcome `json:"rebased,omitempty"`
	// CarriedJobIDs are the earlier pending jobs of the same worker landed with this result.
	CarriedJobIDs []string `json:"-"`
	// CarriedResults are the earlier result handles of the same worker landed with this result.
	CarriedResults []string `json:"carried_results,omitempty"`
	// SourceEvidence describes current verification requirements.
	SourceEvidence *WorkerSourceEvidence `json:"source_evidence,omitempty"`
}

// AddChangedEntry records host-only manifest entry metadata on r for bounded
// model-facing summaries and .paths manifests without exposing an internal
// type on the wire.
func (r *WorkerMergeResult) AddChangedEntry(path, kind string, deleted bool) {
	if r == nil {
		return
	}
	r.ChangedEntries = append(r.ChangedEntries, overlayChangedEntry{
		Path:    path,
		Kind:    kind,
		Deleted: deleted,
	})
}

// OverlayRejectOutcome reports the result of explicitly rejecting an overlay,
// with the later results and stacked children the rejection reached.
type OverlayRejectOutcome struct {
	OverlayID string `json:"overlay_id"`
	Reason    string `json:"reason,omitempty"`
	// Later names the worker's later results rejected with it, whose rounds
	// carried these changes.
	Later []string `json:"later_overlay_ids,omitempty"`
	// Orphaned names the stacked results the rejection orphaned.
	Orphaned []string `json:"orphaned_overlay_ids,omitempty"`
	// Unchecked names open results whose lineage could not be read, so the
	// rejection left them open.
	Unchecked      []string `json:"unchecked_overlay_ids,omitempty"`
	CleanupPending bool     `json:"cleanup_pending,omitempty"`
	// MergedFiles names files that an interrupted merge of these changes left
	// changed and that could not be restored.
	MergedFiles []string `json:"merged_files,omitempty"`
	ResultWorkerState
}

// ResultWorkerState tells a coordinator that acted on a result whether its worker stopped before
// finishing. WorkerStateUnavailable means that the worker could not be read.
type ResultWorkerState struct {
	Worker                    string `json:"worker,omitempty"`
	WorkerStoppedWithWorkLeft bool   `json:"worker_stopped_with_work_left,omitempty"`
	WorkerStateUnavailable    bool   `json:"worker_state_unavailable,omitempty"`
}

// WorkspaceProvisionStrategy is selected from successful clone operations.
type WorkspaceProvisionStrategy string

const (
	WorkspaceProvisionDirectCoW  WorkspaceProvisionStrategy = "direct_cow"
	WorkspaceProvisionDirectCopy WorkspaceProvisionStrategy = "direct_copy"
)

// WorkerSourceCall identifies the originating tool call for idempotent enqueue.
type WorkerSourceCall struct {
	ID         string `json:"-"`
	ArgsDigest string `json:"-"`
}

// WorkerFolders is where the host keeps a worker's branch: its folder, the installation that
// holds its records, and the records themselves. IsolatedWorkspace is the request at admission.
type WorkerFolders struct {
	WorkspaceStateRoot string `json:"-"`
	WorkspaceRoot      string `json:"-"`
	IsolatedWorkspace  bool   `json:"-"`
	// WorkspaceBaselinePath is the project as the branch began. WorkspaceOverlayPath is the
	// sealed record of a completed write worker's changes; together they rebuild the branch tree.
	WorkspaceBaselinePath string `json:"-"`
	WorkspaceOverlayPath  string `json:"-"`
}

// WorkerJobRoot records one resolved folder captured when a worker job is created.
type WorkerJobRoot struct {
	ID        string `json:"id"`
	Label     string `json:"label,omitempty"`
	Variable  string `json:"variable,omitempty"`
	Path      string `json:"path"`
	IsPrimary bool   `json:"is_primary,omitempty"`
	External  bool   `json:"external,omitempty"`
	Outside   bool   `json:"outside,omitempty"`
}

type WorkerTask struct {
	Label             string                  `json:"label"`
	Dependencies      []WorkerDependency      `json:"dependencies,omitempty"`
	AfterWorkers      []string                `json:"after_workers,omitempty"`
	ID                string                  `json:"id"`
	WorkerRecordID    string                  `json:"worker_record_id,omitempty"`
	WorkerName        string                  `json:"worker_name,omitempty"`
	ParentWorkerName  string                  `json:"parent_worker_name,omitempty"`
	Round             int                     `json:"round,omitempty"`
	ResultHandle      string                  `json:"result_handle,omitempty"`
	ResultDisposition WorkerResultDisposition `json:"result_disposition,omitempty"`
	ShelveReason      string                  `json:"shelve_reason,omitempty"`
	ReviewOf          string                  `json:"review_of,omitempty"`
	ParkedReason      string                  `json:"parked_reason,omitempty"`
	ParkedUntilAt     string                  `json:"parked_until_at,omitempty"`
	ChildSessionID    string                  `json:"child_session_id,omitempty"`
	ProjectID         string                  `json:"project_id,omitempty"`
	WorkspaceRootID   string                  `json:"workspace_root_id,omitempty"`
	WorkspacePath     string                  `json:"workspace_path,omitempty"`
	WorkspaceKind     WorkerWorkspaceKind     `json:"workspace_kind,omitempty"`
	WorkspaceRoots    []WorkerJobRoot         `json:"-"`
	DelegationID      string                  `json:"delegation_id,omitempty"`
	LegID             string                  `json:"leg_id,omitempty"`
	ParentSessionID   string                  `json:"parent_session_id,omitempty"`
	SourceCall        WorkerSourceCall        `json:"-"`
	WorkflowRunID     string                  `json:"workflow_run_id,omitempty"`
	WorkflowPhase     string                  `json:"workflow_phase,omitempty"`
	WorkflowWorkID    string                  `json:"workflow_work_id,omitempty"`
	AgentType         string                  `json:"agent_type"`
	Status            WorkerStatus            `json:"status"`
	// HoldReason is a workerstate.HoldReason.
	HoldReason      string          `json:"-"`
	ExecutionTarget ExecutionTarget `json:"execution_target,omitempty"`
	RunnerID        string          `json:"runner_id,omitempty"`
	ClaimedBy       string          `json:"claimed_by,omitempty"`
	// Claim metadata binds updates to one durable attempt.
	ClaimToken     string      `json:"-"`
	Attempt        int         `json:"-"`
	LeaseExpiresAt *time.Time  `json:"-"`
	SpawnReason    SpawnReason `json:"spawn_reason,omitempty"`
	Prompt         string      `json:"-"`
	// Brief is the worker card title.
	Brief string     `json:"brief,omitempty"`
	Scope *TaskScope `json:"scope,omitempty"`
	Files []string   `json:"files,omitempty"`

	WorkerFolders `json:"-"`
	// KeptWorkspace is the folder that still holds a failed or stopped round's changes.
	KeptWorkspace string `json:"kept_workspace,omitempty"`

	MergeStatus WorkerMergeStatus `json:"merge_status,omitempty"`
	// MergeStatusUnreadable is set when a stored merge status is not a known one. MergeStatus is then empty.
	MergeStatusUnreadable bool           `json:"-"`
	Result                *WorkerResult  `json:"result,omitempty"`
	Failure               *WorkerFailure `json:"failure,omitempty"`
	Error                 string         `json:"error,omitempty"`
	// OverlayID identifies a write overlay and its stacked children.
	OverlayID     string `json:"overlay_id,omitempty"`
	ToolLoopsUsed int    `json:"tool_loops_used,omitempty"`
	// ToolCallsUsed counts settled calls across all rounds.
	ToolCallsUsed int `json:"tool_calls_used,omitempty"`
	// TurnToolCalls and TurnToolsDone describe the active batch.
	TurnToolCalls int `json:"turn_tool_calls,omitempty"`
	TurnToolsDone int `json:"turn_tools_done,omitempty"`
	// TurnTools and TurnStartedAt name the active batch and when it began.
	TurnTools     []string   `json:"turn_tools,omitempty"`
	TurnStartedAt *time.Time `json:"turn_started_at,omitempty"`
	// ContextUsage is the worker's live context occupancy.
	ContextUsage         *WorkerContextUsage   `json:"context_usage,omitempty"`
	WorkspacePreparation *WorkspacePreparation `json:"workspace_preparation,omitempty"`
	TouchedPaths         []string              `json:"touched_paths,omitempty"`
	CreatedAt            time.Time             `json:"created_at"`
	StartedAt            *time.Time            `json:"started_at,omitempty"`
	CompletedAt          *time.Time            `json:"completed_at,omitempty"`
}

// EffectiveScope returns the job scope or default read scope when unset.
func (t WorkerTask) EffectiveScope() TaskScope {
	if t.Scope != nil {
		return t.Scope.Normalized()
	}
	return readScope()
}

// SameStart reports whether both jobs come from one request of one tool call. A
// command can start several workers, so the call alone does not say it.
func (t WorkerTask) SameStart(other WorkerTask) bool {
	return t.SourceCall.ID != "" && t.SourceCall.ID == other.SourceCall.ID &&
		t.SourceCall.ArgsDigest == other.SourceCall.ArgsDigest && t.ParentSessionID == other.ParentSessionID
}

// PrimaryRootPath returns the active workspace root path denormalized on the job row.
func (t WorkerTask) PrimaryRootPath() string {
	return strings.TrimSpace(t.WorkspacePath)
}

// Empty reports whether the summary carries no changed entries or manifest reference.
func (s ChangedPathSummary) Empty() bool {
	return s.Files == 0 && s.Deleted == 0 && s.Directories == 0 &&
		len(s.Groups) == 0 && s.GroupsOmitted == 0 && s.GroupsOmittedFiles == 0 &&
		len(s.Sample) == 0 && s.Omitted == 0 && s.PathsRef == ""
}

// Clone returns a deep copy of s.
func (s ChangedPathSummary) Clone() *ChangedPathSummary {
	cp := s
	if s.Groups != nil {
		cp.Groups = make([]ChangedPathGroup, len(s.Groups))
		copy(cp.Groups, s.Groups)
	}
	if s.Sample != nil {
		cp.Sample = make([]string, len(s.Sample))
		copy(cp.Sample, s.Sample)
	}
	return &cp
}

// ValidateWorkerMergeStatus refuses unrecognized non-empty merge statuses
// while preserving empty status for read-only workers.
func ValidateWorkerMergeStatus(status WorkerMergeStatus) error {
	if status == "" || slices.Contains(allWorkerMergeStatusValues, status) {
		return nil
	}
	return fmt.Errorf("unknown worker merge status %q", status)
}

// HasLandableOverlay reports whether an ended write worker has a folder and
// pending changes that can still be landed (whether or not a disposition has
// shelved them). It mirrors the landable_worker_overlays SQL view.
func (t WorkerTask) HasLandableOverlay() bool {
	return t.Status.IsTerminal() &&
		t.EffectiveScope().IsWrite() &&
		strings.TrimSpace(t.WorkspaceRoot) != "" &&
		t.MergeStatus == WorkerMergeStatusPending
}

// ChangesCanLand reports whether the job still works or has left changes that
// can land: a result that waits, or a folder that alone holds them. Otherwise
// nothing of it can meet the changes of another worker.
func (t WorkerTask) ChangesCanLand() bool {
	return !t.Status.IsTerminal() || t.MergeStatusUnreadable || t.MergeStatus.IsInFlight() ||
		t.Result != nil && t.Result.ChangeReport != nil && t.Result.ChangeReport.ChangesInWorkspace != ""
}

// HasUnreadableChange reports an ended job that cannot be read in full and whose
// changes are not known to be decided.
func (t WorkerTask) HasUnreadableChange() bool {
	return t.Status.IsTerminal() &&
		t.WorkspaceKind == WorkerWorkspaceKindUnreadable &&
		(t.MergeStatusUnreadable || t.MergeStatus.IsUnclaimed())
}

// WorkerTaskOverlayOpen reports ended write workers whose branch changes are
// not yet decided on primary, however the round ended.
func WorkerTaskOverlayOpen(task *WorkerTask) bool {
	if task == nil || !task.Status.IsTerminal() {
		return false
	}
	// Omitted means no overlay. An unfamiliar nonempty phase is not proof
	// of settlement, so a full host grade alone cannot approve this review.
	return task.MergeStatus != "" && (!slices.Contains(allWorkerMergeStatusValues, task.MergeStatus) || task.MergeStatus.IsInFlight())
}

// WorkerCancelResult is the worker_cancel tool and HTTP cancel response body.
type WorkerCancelResult struct {
	JobID     string             `json:"job_id"`
	Status    WorkerStatus       `json:"status"`
	AgentType string             `json:"agent_type,omitempty"`
	Report    WorkerChangeReport `json:"change_report"`
	Result    WorkerResult       `json:"result"`
}

type OverlayRebaseOutcome struct {
	OverlayID string            `json:"overlay_id"`
	Status    WorkerMergeStatus `json:"status"`
	Conflicts []string          `json:"conflicts,omitempty"`
}

// WorkerPathDelta says line by line what a worker and the project changed in a
// path since the version that the worker started from.
type WorkerPathDelta struct{ Worker, Project string }

type WorkerMergeConflict struct {
	Path              string                    `json:"path"`
	Reason            string                    `json:"reason"`
	Base              string                    `json:"base,omitempty"`
	Primary           string                    `json:"primary,omitempty"`
	Branch            string                    `json:"branch,omitempty"`
	BranchDelta       string                    `json:"branch_delta,omitempty"`
	BaseDelta         string                    `json:"base_delta,omitempty"`
	Summary           []string                  `json:"summary,omitempty"`
	Hunks             []WorkerMergeHunk         `json:"hunks,omitempty"`
	OverlapOverlayIDs []string                  `json:"overlap_overlay_ids,omitempty"`
	ConflictTier      WorkerPromoteConflictTier `json:"conflict_tier,omitempty"`
}

type WorkerMergeHunk struct {
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Base      string `json:"base,omitempty"`
	Primary   string `json:"primary,omitempty"`
	Branch    string `json:"branch,omitempty"`
}

type WorkerOverlayIntent struct {
	Summary    string   `json:"summary,omitempty"`
	ScopePaths []string `json:"scope_paths,omitempty"`
}

type WorkerPromoteConflictDigest struct {
	Path         string                    `json:"path"`
	Summary      []string                  `json:"summary,omitempty"`
	BranchDelta  string                    `json:"branch_delta,omitempty"`
	BaseDelta    string                    `json:"base_delta,omitempty"`
	ConflictTier WorkerPromoteConflictTier `json:"conflict_tier,omitempty"`
}

type WorkerPromoteHunkResolution struct {
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Content   string `json:"content"`
}

type WorkerReadyResolution struct {
	Path               string                        `json:"path"`
	Status             WorkerPromotePathOutcome      `json:"status"`
	PathClass          string                        `json:"path_class,omitempty"`
	ConflictTier       WorkerPromoteConflictTier     `json:"conflict_tier,omitempty"`
	Action             WorkerPromoteResolutionAction `json:"action,omitempty"`
	ProposedContent    string                        `json:"proposed_content,omitempty"`
	ProposedReconciled bool                          `json:"proposed_reconciled,omitempty"`
	SuggestedHunks     []WorkerPromoteHunkResolution `json:"suggested_hunks,omitempty"`
	NeedsReview        bool                          `json:"needs_review,omitempty"`
	Advisory           string                        `json:"advisory,omitempty"`
}

type WorkerSourceEvidence struct {
	Kind             string   `json:"kind"`
	Status           string   `json:"status"`
	SourceRevision   string   `json:"source_revision,omitempty"`
	SourceRootDigest string   `json:"source_root_digest,omitempty"`
	Reason           string   `json:"reason,omitempty"`
	EvidenceRefs     []string `json:"evidence_refs,omitempty"`
}

// WorkerAssignmentFacts holds the facts that decide whether a producer's
// assignment is ready for its dependents.
type WorkerAssignmentFacts struct {
	LatestJob            *WorkerTask `json:"-"`
	LatestRoundUnsettled bool        `json:"-"`
	HasUnlandedChanges   bool        `json:"-"`
	// LatestChangedState is the change state of the producer's latest settled
	// result that changed anything: "", "landed", "open", "shelved", or "rejected".
	LatestChangedState string `json:"-"`
}

// WorkerAssignmentReady reports whether a producer's assignment is complete
// and all of its changes have landed, including when its final round changed
// nothing. A producer whose latest result that changed anything was not landed
// (for example, rejected) is not ready even if a later round changed nothing.
func WorkerAssignmentReady(facts WorkerAssignmentFacts) bool {
	if facts.LatestRoundUnsettled || facts.HasUnlandedChanges {
		return false
	}
	if facts.LatestChangedState != "" && facts.LatestChangedState != "landed" {
		return false
	}
	return WorkerOutputReady(facts.LatestJob)
}

// WorkerAssignmentState distinguishes ready, waiting, and blocked producers.
func WorkerAssignmentState(facts WorkerAssignmentFacts) WorkerDependencyState {
	if WorkerAssignmentReady(facts) {
		return WorkerDependencyStateReady
	}
	if facts.LatestRoundUnsettled {
		return WorkerDependencyStateWaiting
	}
	state := WorkerOutputState(facts.LatestJob)
	if state == WorkerDependencyStateReady {
		if facts.LatestChangedState == "rejected" {
			return WorkerDependencyStateBlocked
		}
		if facts.HasUnlandedChanges || (facts.LatestChangedState != "" && facts.LatestChangedState != "landed") {
			return WorkerDependencyStateWaiting
		}
	}
	return state
}

// WorkerOutputReady reports a successful result whose writes are available on
// primary, including a completed write round that changed nothing.
func WorkerOutputReady(task *WorkerTask) bool {
	if task == nil || task.WorkspaceKind == WorkerWorkspaceKindUnreadable || task.Status != WorkerStatusComplete || task.Result == nil {
		return false
	}
	if !WorkerSummaryStatus(task.Result.Status).IsSucceeded() {
		return false
	}
	return !task.EffectiveScope().IsWrite() || task.MergeStatus.IsAvailable()
}

// WorkerOutputState distinguishes work in progress from outcomes requiring intervention.
func WorkerOutputState(task *WorkerTask) WorkerDependencyState {
	if WorkerOutputReady(task) {
		return WorkerDependencyStateReady
	}
	if task == nil || task.WorkspaceKind == WorkerWorkspaceKindUnreadable || !slices.Contains(AllWorkerStatusValues(), task.Status) {
		return WorkerDependencyStateBlocked
	}
	if task.Status.IsTerminal() && task.Status != WorkerStatusComplete {
		return WorkerDependencyStateBlocked
	}
	if task.Status == WorkerStatusComplete {
		if task.Result == nil || !WorkerSummaryStatus(task.Result.Status).IsSucceeded() {
			return WorkerDependencyStateBlocked
		}
		if task.MergeStatus.IsRefused() {
			return WorkerDependencyStateBlocked
		}
	}
	return WorkerDependencyStateWaiting
}

// WorkerTaskLegStatus is the host-graded leg outcome, or the lifecycle state while unfinished.
func WorkerTaskLegStatus(task WorkerTask) string {
	if !task.Status.IsTerminal() {
		return string(task.Status)
	}
	if task.Status != WorkerStatusComplete {
		return string(task.Status)
	}
	if task.Result == nil || task.Result.CompletionReport == nil || task.Result.CompletionReport.LegStatus == "" {
		return WorkerLegUnreported
	}
	return string(task.Result.CompletionReport.LegStatus)
}

// WorkerLegUnreported is the leg status of a completed worker that returned
// no completion report, or one without a status.
const WorkerLegUnreported = "unreported"

// WorkerLegOutcomes lists every leg status WorkerTaskLegStatus gives a
// terminal task: the declared completion leg statuses, the terminal worker
// statuses other than complete, then unreported.
func WorkerLegOutcomes() []string {
	var out []string
	for _, status := range AllCompletionLegStatusValues() {
		out = append(out, string(status))
	}
	for _, status := range AllWorkerStatusValues() {
		if status.IsTerminal() && status != WorkerStatusComplete {
			out = append(out, string(status))
		}
	}
	return append(out, WorkerLegUnreported)
}

// WorkerReviewSucceeded requires a completed review and its accepted full closeout,
// read from an undamaged job.
func WorkerReviewSucceeded(task WorkerTask) bool {
	return task.WorkspaceKind != WorkerWorkspaceKindUnreadable && WorkerTaskLegStatus(task) == string(CompletionLegStatusComplete) && !WorkerTaskOverlayOpen(&task)
}
