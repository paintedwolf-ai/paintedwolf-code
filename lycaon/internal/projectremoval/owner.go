package projectremoval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrAssessmentChanged = errors.New("project removal evidence changed; review it again")
	ErrInvalidSelection  = errors.New("only extensions assessed as eligible may be selected")
	ErrOperationConflict = errors.New("operation id was already used for another removal request")
	ErrOperationNotFound = errors.New("project removal operation not found")
	ErrCancelTooLate     = errors.New("project removal can no longer be canceled")
	ErrAlreadyFinished   = errors.New("project removal has already ended")
	ErrUserCanceled      = errors.New("project removal canceled by user")
)

const (
	phasePreparing   = "preparing"
	phaseChats       = "chats"
	phaseProjectData = "project_data"
)

type ProjectReader interface {
	Get(context.Context, string) (*project.Project, error)
	List(context.Context) ([]project.Project, error)
}

// Failure carries structured lifecycle blockers.
type Failure struct {
	Code                                   wire.ApiErrorCode
	Message                                string
	Documents, Sessions, Workers, Overlays int
	// FailedOverlays and CanceledOverlays say how the workers of Overlays ended.
	FailedOverlays, CanceledOverlays int
	// MergedFiles adds to what the removal recorded.
	MergedFiles         []string
	DocumentPaths       []string
	SessionTitles       []string
	UnreadableWorkers   []string
	BackgroundProcesses []wire.ProjectBackgroundProcess
	DependentsDigest    string
}

func (f *Failure) Error() string { return f.Message }

// Owner settles a removal before optional cleanup and never replays interrupted effects.
type Owner struct {
	Managed interface {
		Prepare(context.Context, *project.Project, string) error
		Remove(context.Context, string, string, bool) (wire.ManagedFilesState, error)
	}
	Projects         ProjectReader
	Extensions       *extensionstate.Owner
	SuggestionsApply func(project.Project) bool
	// Hold keeps new turns of a project away until release, for the removal and
	// all that it owes. It also returns the wait for the turns already admitted.
	Hold   func(ctx context.Context, projectID string) (drained func(context.Context) error, release func(), err error)
	Delete func(context.Context, Removal) error
	// Tell writes in a chat what a removal did. It can run again after it failed or was cut off.
	Tell func(context.Context, wire.ProjectRemovalResult, FollowUp, ChatNotice) error
	// CleanUp removes what the app kept of the folders. It can run again too.
	CleanUp func(ctx context.Context, result wire.ProjectRemovalResult, paths []string) error
	Run     func(context.Context, func(context.Context))
	Store   *Store
	mu      sync.Mutex
	// owedMu covers one change of what a due record owes.
	owedMu   sync.Mutex
	activeMu sync.RWMutex
	active   map[string]*activeRemoval
}

func (o *Owner) Result(ctx context.Context, projectID, operationID string) (wire.ProjectRemovalResult, error) {
	if result, ok := o.live(projectID, operationID); ok {
		return result, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if result, ok := o.live(projectID, operationID); ok {
		return result, nil
	}
	row, found, err := o.Store.read(ctx, operationID)
	if err != nil {
		return wire.ProjectRemovalResult{}, err
	}
	if !found || row.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, ErrOperationNotFound
	}
	row, err = o.replay(ctx, row)
	return row.Result, err
}

// Remove durably accepts an operation; its work belongs to the server's tracked runner.
func (o *Owner) Remove(ctx context.Context, projectID string, req wire.ProjectRemovalRequest) (wire.ProjectRemovalResult, error) {
	accepted, err := o.accept(ctx, projectID, req)
	if err != nil || !accepted.start {
		return accepted.result, err
	}
	o.Run(ctx, func(runCtx context.Context) {
		opCtx, cancel := context.WithCancelCause(runCtx)
		o.setCancel(req.OperationID, cancel)
		defer func() {
			cancel(nil)
			o.forget(req.OperationID)
		}()
		if _, err := o.execute(opCtx, runCtx, projectID, accepted.request, accepted.assessment, accepted.result); err != nil {
			slog.ErrorContext(runCtx, "project removal could not save outcome", "project_id", projectID, "operation_id", req.OperationID, "err", err)
		}
	})
	return o.Result(context.WithoutCancel(ctx), projectID, req.OperationID)
}

type acceptedRemoval struct {
	result     wire.ProjectRemovalResult
	assessment wire.ProjectRemovalAssessment
	request    wire.ProjectRemovalRequest
	start      bool
}

func (o *Owner) accept(ctx context.Context, projectID string, req wire.ProjectRemovalRequest) (acceptedRemoval, error) {
	if o.Run == nil {
		return acceptedRemoval{}, errors.New("project removal runner unavailable")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, err := uuid.Parse(req.OperationID); err != nil {
		return acceptedRemoval{}, fmt.Errorf("invalid operation id: %w", err)
	}
	req.RemoveExtensions = append([]string{}, req.RemoveExtensions...)
	req.DependentsDigest = strings.TrimSpace(req.DependentsDigest)
	sort.Strings(req.RemoveExtensions)
	encoded, err := json.Marshal(req)
	if err != nil {
		return acceptedRemoval{}, err
	}
	row, found, err := o.Store.read(ctx, req.OperationID)
	if err != nil {
		return acceptedRemoval{}, err
	}
	if found {
		if row.ProjectID != projectID || row.Request != string(encoded) {
			return acceptedRemoval{}, ErrOperationConflict
		}
		if live, ok := o.live(projectID, req.OperationID); ok {
			return acceptedRemoval{result: live}, nil
		}
		if !row.Settled {
			// A run saves its outcome before it is forgotten, so what was read while
			// it was live may be out of date.
			if row, found, err = o.Store.read(ctx, req.OperationID); err != nil {
				return acceptedRemoval{}, err
			}
			if !found {
				return acceptedRemoval{}, ErrOperationNotFound
			}
		}
		row, err = o.replay(ctx, row)
		return acceptedRemoval{result: row.Result}, err
	}
	// A client that forgot its operation finds it again by asking for the same
	// removal, with the same extensions. Any other one is refused while the project
	// changes, and not recorded.
	if running, ok := o.liveForProject(projectID); ok {
		if running.RootID == req.RootID && slices.Equal(running.Extensions, req.RemoveExtensions) {
			return acceptedRemoval{result: running}, nil
		}
		return acceptedRemoval{}, fmt.Errorf("project removal already running: %w", project.ErrProjectBusy)
	}
	assessment, err := o.reviewSelection(ctx, projectID, req)
	if err != nil {
		return acceptedRemoval{}, err
	}
	result := wire.ProjectRemovalResult{OperationID: req.OperationID, ProjectID: projectID, ProjectState: "unknown", CleanupState: "not_requested", Extensions: append([]string{}, req.RemoveExtensions...)}
	if req.RootID != "" {
		result.RootID, result.RootState = req.RootID, "unknown"
	} else if o.Managed != nil {
		result.ManagedFilesState = wire.ManagedFilesStatePending
	}
	if len(req.RemoveExtensions) > 0 {
		result.Assessment = &assessment
	}
	if err := o.Store.begin(ctx, record{ProjectID: projectID, Request: string(encoded), Result: result}); err != nil {
		return acceptedRemoval{}, err
	}
	o.track(result)
	return acceptedRemoval{result: result, assessment: assessment, request: req, start: true}, nil
}

// execute runs an accepted removal. Until the point of no return a cancel ends
// ctx; hostCtx ends only with the host.
func (o *Owner) execute(ctx, hostCtx context.Context, projectID string, req wire.ProjectRemovalRequest, assessment wire.ProjectRemovalAssessment, accepted wire.ProjectRemovalResult) (wire.ProjectRemovalResult, error) {
	// Receipts outlive runner cancellation: a run stopped by shutdown still records the observed state.
	receiptCtx := context.WithoutCancel(ctx)
	row := record{ProjectID: projectID, Result: accepted}
	gate := &CancelGate{folder: req.RootID != ""}
	fail := func(err error) (wire.ProjectRemovalResult, error) {
		slog.WarnContext(ctx, "project removal did not complete", "project_id", projectID, "operation_id", req.OperationID, "err", err)
		row.Result = o.deletionFailure(receiptCtx, row.Result, gate.refusal(ctx, err), gate.passed())
		o.settleManagedFiles(receiptCtx, &row.Result)
		return o.finish(hostCtx, row)
	}
	var released []func()
	drained, release, err := o.Hold(ctx, projectID)
	if err != nil {
		return fail(err)
	}
	defer func() {
		release()
		for _, then := range released {
			then()
		}
	}()
	var work db.WorkTally
	gate.commit = func() (context.Context, error) {
		// Work that has now stopped may have created the folder until here.
		if row.Result.ManagedFilesState == wire.ManagedFilesStatePending {
			subject, err := project.GetForRemoval(ctx, o.Projects, projectID)
			if err == nil {
				err = o.Managed.Prepare(ctx, subject, req.OperationID)
			}
			if err != nil {
				row.Result.ManagedFilesState = wire.ManagedFilesStateRetained
				return nil, err
			}
		}
		if err := o.commitLive(req.OperationID); err != nil {
			return nil, err
		}
		reached := wire.ProjectRemovalProgress{Phase: phaseChats}
		if req.RootID != "" {
			reached.Phase = phaseProjectData
		}
		row.Result.Progress = &reached
		if err := o.Store.save(receiptCtx, row); err != nil {
			return nil, fmt.Errorf("record the point of no return: %w", err)
		}
		// Shown only once stored, so a restart never contradicts what was shown.
		o.progress(req.OperationID, reached)
		return db.WithWorkTally(hostCtx, &work), nil
	}
	err = o.Delete(db.WithWorkTally(ctx, &work), Removal{
		ProjectID: projectID, RootID: req.RootID, Force: req.Force, DependentsDigest: req.DependentsDigest, Gate: gate,
		Drained: drained, Released: func(then func()) { released = append(released, then) },
		Progress: func(progress wire.ProjectRemovalProgress) { o.progress(req.OperationID, progress) },
		LeavesChanged: func(files []string) error {
			all := projectroot.UnionPaths(row.Result.MergedFiles, files)
			if slices.Equal(row.Result.MergedFiles, all) {
				return nil
			}
			row.Result.MergedFiles = all
			return o.Store.save(receiptCtx, row)
		},
		Owes: func(owed FollowUp) error {
			row.FollowUp = &owed
			return o.Store.save(receiptCtx, row)
		},
	})
	row.Result.Progress = nil
	if err != nil {
		return fail(err)
	}
	if req.RootID != "" {
		row.Result.ProjectState, row.Result.RootState = "retained", "removed"
		return o.finish(hostCtx, row)
	}
	observability.RecordWork("project.remove", work.Work().Counters())
	row.Result.ProjectState = "deleted"
	o.settleManagedFiles(receiptCtx, &row.Result)
	if len(req.RemoveExtensions) == 0 {
		return o.finish(hostCtx, row)
	}
	row.Result.CleanupState = "interrupted"
	if err := o.Store.save(receiptCtx, row); err != nil {
		return row.Result, err
	}
	o.progress(req.OperationID, wire.ProjectRemovalProgress{Phase: "extensions"})
	row.Result = o.cleanup(hostCtx, assessment, req, row.Result)
	return o.finish(hostCtx, row)
}

func (o *Owner) deletionFailure(ctx context.Context, result wire.ProjectRemovalResult, cause error, passedPoint bool) wire.ProjectRemovalResult {
	reasons := reasonsFor(result.RootID != "")
	result.FailureCode = string(wire.ApiErrorCodeProjectRemovalFailed)
	if result.RootID == "" {
		result.CleanupState = "retained"
	}
	if err := o.observe(ctx, &result); err != nil {
		result.Reason = reasons.unknown
		return result
	}
	failure, structured := errors.AsType[*Failure](cause)
	if removed(result) {
		result.Reason = reasons.removed
		if structured {
			result.Reason = failure.Message
		}
		return result
	}
	result.Reason = reasons.retained
	if passedPoint {
		result.Reason = reasons.partial
	}
	if structured {
		result.FailureCode, result.Reason = string(failure.Code), failure.Message
		result.Documents, result.Sessions, result.Workers, result.Overlays = failure.Documents, failure.Sessions, failure.Workers, failure.Overlays
		result.FailedOverlays, result.CanceledOverlays = failure.FailedOverlays, failure.CanceledOverlays
		result.MergedFiles = projectroot.UnionPaths(result.MergedFiles, failure.MergedFiles)
		result.DocumentPaths, result.SessionTitles = failure.DocumentPaths, failure.SessionTitles
		result.UnreadableWorkers = failure.UnreadableWorkers
		if len(failure.BackgroundProcesses) > 0 {
			result.BackgroundProcesses = append([]wire.ProjectBackgroundProcess(nil), failure.BackgroundProcesses...)
		}
		if failure.DependentsDigest != "" {
			result.DependentsDigest = failure.DependentsDigest
		}
	}
	return result
}

func (o *Owner) reviewSelection(ctx context.Context, projectID string, req wire.ProjectRemovalRequest) (wire.ProjectRemovalAssessment, error) {
	if len(req.RemoveExtensions) > 256 {
		return wire.ProjectRemovalAssessment{}, ErrInvalidSelection
	}
	if req.RootID != "" {
		return wire.ProjectRemovalAssessment{}, o.reviewRoot(ctx, projectID, req)
	}
	if _, err := project.GetForRemoval(ctx, o.Projects, projectID); err != nil {
		return wire.ProjectRemovalAssessment{}, err
	}
	if len(req.RemoveExtensions) == 0 {
		return wire.ProjectRemovalAssessment{}, nil
	}
	assessment, err := o.assess(ctx, projectID)
	if err != nil {
		return assessment, err
	}
	if assessment.AssessmentToken != req.AssessmentToken {
		return assessment, ErrAssessmentChanged
	}
	eligible := map[string]bool{}
	for _, pack := range assessment.Extensions {
		eligible[pack.PackID] = pack.Disposition == "eligible"
	}
	for _, id := range req.RemoveExtensions {
		if !eligible[id] {
			return assessment, ErrInvalidSelection
		}
		delete(eligible, id)
	}
	return assessment, nil
}

func (o *Owner) cleanup(ctx context.Context, assessment wire.ProjectRemovalAssessment, req wire.ProjectRemovalRequest, result wire.ProjectRemovalResult) wire.ProjectRemovalResult {
	// Reference evidence and device publication have separate revisions.
	refs, err := o.referenceEvidence(ctx, result.ProjectID)
	if err == nil {
		expected := digest(result.ProjectID, assessment.ExtensionRevision, refs.Revision)
		if expected != req.AssessmentToken || !refs.Complete {
			err = ErrAssessmentChanged
		}
	}
	var applied extensionstate.Result
	if err == nil {
		applied, err = o.Extensions.Apply(ctx, extensionstate.Intent{Scope: extensionstate.Scope{Kind: wire.ExtensionsScopeDevice}, ExpectedRevision: assessment.ExtensionRevision, Op: extensionstate.RemoveReviewedOp{
			PackIDs: req.RemoveExtensions,
			Revalidate: func(ctx context.Context) error {
				current, readErr := o.referenceEvidence(ctx, result.ProjectID)
				if readErr != nil {
					return readErr
				}
				if current.Revision != refs.Revision || !current.Complete {
					return ErrAssessmentChanged
				}
				return nil
			},
		}})
	}
	if err == nil {
		result.CleanupState = "removed"
		result.Reason = strings.Join(applied.Warnings, "\n")
		return result
	}
	slog.WarnContext(ctx, "project extension cleanup did not complete", "project_id", result.ProjectID, "operation_id", result.OperationID, "err", err)
	result.CleanupState, result.Reason = "failed", "The project was deleted, but extension cleanup did not complete. Review extension settings before retrying cleanup."
	var stale *extensionstate.StaleError
	if errors.Is(err, ErrAssessmentChanged) || errors.As(err, &stale) {
		result.CleanupState, result.Reason = "retained", "The project was deleted. Extension evidence changed, so extensions were kept."
	}
	return result
}
