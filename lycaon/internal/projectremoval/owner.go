package projectremoval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrAssessmentChanged = errors.New("project removal evidence changed; review it again")
	ErrInvalidSelection  = errors.New("only extensions assessed as eligible may be selected")
	ErrOperationConflict = errors.New("operation id was already used for another removal request")
	ErrOperationNotFound = errors.New("project removal operation not found")
	ErrCancelTooLate     = errors.New("project deletion has already started")
	ErrAlreadyFinished   = errors.New("this deletion has already ended")
	ErrUserCanceled      = errors.New("project deletion canceled by user")
)

const (
	// PartialDeletionRetainedReason is recorded when deletion fails after the
	// point of no return while the project row itself still exists.
	PartialDeletionRetainedReason = "Some or all chats are already deleted, but the project itself is still there. Delete the project again to finish."
	// PartialDeletionInterruptedReason is recorded on replay after a crash or
	// restart past the point of no return while the project row still exists.
	PartialDeletionInterruptedReason = "Deletion was interrupted after it started. Some or all chats are already deleted, but the project itself is still there. Delete the project again to finish."
)

type ProjectReader interface {
	Get(context.Context, string) (*project.Project, error)
	List(context.Context) ([]project.Project, error)
}

// CancelGate coordinates user cancellation with the point of no return under
// the same lock so exactly one of cancel or commit wins.
type CancelGate struct {
	owner             *Owner
	operationID       string
	commitCtx         context.Context
	mu                sync.Mutex
	workStopped       bool
	overlaysDiscarded int
	pointPassed       bool
}

type cancelGateKey struct{}

// WithCancelGate attaches gate to ctx for a removal execution.
func WithCancelGate(ctx context.Context, gate *CancelGate) context.Context {
	return context.WithValue(ctx, cancelGateKey{}, gate)
}

// CancelGateFromContext returns the removal cancel gate on ctx, if any.
func CancelGateFromContext(ctx context.Context) *CancelGate {
	if ctx == nil {
		return nil
	}
	gate, _ := ctx.Value(cancelGateKey{}).(*CancelGate)
	return gate
}

// RecordWorkStopped notes that in-flight work was already stopped before cancel.
func (g *CancelGate) RecordWorkStopped() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.workStopped = true
	g.mu.Unlock()
}

// RecordOverlayDiscarded notes that one unmerged worker result was discarded.
func (g *CancelGate) RecordOverlayDiscarded() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.overlaysDiscarded++
	g.mu.Unlock()
}

// SetCommitContext updates the post-commit context (for example, to carry
// the operation's database work tally).
func (g *CancelGate) SetCommitContext(commitCtx context.Context) {
	if g == nil || commitCtx == nil {
		return
	}
	g.mu.Lock()
	g.commitCtx = commitCtx
	g.mu.Unlock()
}

// WorkMayHaveBeenStopped reports whether any stop call has already begun.
func (g *CancelGate) WorkMayHaveBeenStopped() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.workStopped
}

// PassedPointOfNoReturn reports whether the point of no return was durably passed.
func (g *CancelGate) PassedPointOfNoReturn() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pointPassed
}

// IsUserCanceled reports whether ctx ended due to user cancellation rather than
// server shutdown or another error.
func (g *CancelGate) IsUserCanceled(ctx context.Context) bool {
	if g == nil || ctx == nil {
		return false
	}
	return errors.Is(context.Cause(ctx), ErrUserCanceled)
}

// CanceledMessage describes what had already been stopped or discarded when the
// cancellation took effect.
func (g *CancelGate) CanceledMessage() string {
	if g == nil {
		return "Project deletion was canceled."
	}
	g.mu.Lock()
	stopped := g.workStopped
	overlays := g.overlaysDiscarded
	g.mu.Unlock()
	switch {
	case stopped && overlays > 0:
		unit := "unmerged worker results"
		if overlays == 1 {
			unit = "unmerged worker result"
		}
		return fmt.Sprintf("Project deletion was canceled. In-flight work may already have been stopped and %d %s were discarded.", overlays, unit)
	case stopped:
		return "Project deletion was canceled. In-flight work may already have been stopped."
	case overlays > 0:
		unit := "unmerged worker results"
		if overlays == 1 {
			unit = "unmerged worker result"
		}
		return fmt.Sprintf("Project deletion was canceled. %d %s were discarded.", overlays, unit)
	default:
		return "Project deletion was canceled. No work was stopped and no unmerged results were discarded."
	}
}

// EnterPointOfNoReturn atomically checks whether user cancellation already won,
// durably records in the stored operation that the point of no return was passed,
// and returns a context unreachable by user cancel (still bound to server shutdown).
func (g *CancelGate) EnterPointOfNoReturn(ctx context.Context) (context.Context, error) {
	if g == nil || g.owner == nil {
		return ctx, nil
	}
	g.mu.Lock()
	commitCtx := g.commitCtx
	g.mu.Unlock()
	if commitCtx == nil {
		commitCtx = ctx
	}
	resCtx, err := g.owner.commitOperation(g.operationID, commitCtx)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.pointPassed = true
	g.mu.Unlock()
	return resCtx, nil
}

// Failure carries structured lifecycle blockers.
type Failure struct {
	Code                                   wire.ApiErrorCode
	Message                                string
	Details                                map[string]any
	Documents, Sessions, Workers, Overlays int
	DocumentPaths                          []string
	SessionTitles                          []string
	UnreadableWorkers                      []string
	BackgroundProcesses                    []wire.ProjectBackgroundProcess
	DependentsDigest                       string
}

func (f *Failure) Error() string { return f.Message }

// Owner settles deletion before optional cleanup and never replays interrupted effects.
type Owner struct {
	Managed interface {
		Prepare(context.Context, string, string) error
		Remove(context.Context, string, string, bool) (wire.ManagedFilesState, error)
	}
	Projects         ProjectReader
	Extensions       *extensionstate.Owner
	SuggestionsApply func(project.Project) bool
	Delete           func(context.Context, string, bool, string, func(wire.ProjectRemovalProgress)) error
	Run              func(context.Context, func(context.Context))
	Store            *Store
	mu               sync.Mutex
	activeMu         sync.RWMutex
	active           map[string]wire.ProjectRemovalResult
	cancels          map[string]context.CancelCauseFunc
	canceled         map[string]bool
	committed        map[string]bool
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
	return o.replay(ctx, row)
}

// Remove durably accepts an operation; its work belongs to the server's tracked runner.
func (o *Owner) Remove(ctx context.Context, projectID string, req wire.ProjectRemovalRequest) (wire.ProjectRemovalResult, error) {
	accepted, err := o.accept(ctx, projectID, req)
	if err != nil || !accepted.start {
		return accepted.result, err
	}
	o.Run(ctx, func(runCtx context.Context) {
		opCtx, cancel := context.WithCancelCause(runCtx)
		gate := &CancelGate{owner: o, operationID: req.OperationID, commitCtx: runCtx}
		o.setCancel(req.OperationID, cancel)
		defer func() {
			cancel(nil)
			o.forget(req.OperationID)
		}()
		if _, err := o.execute(WithCancelGate(opCtx, gate), runCtx, projectID, accepted.request, accepted.assessment, accepted.result); err != nil {
			slog.ErrorContext(runCtx, "project removal could not save outcome", "project_id", projectID, "operation_id", req.OperationID, "err", err)
		}
	})
	return o.Result(context.WithoutCancel(ctx), projectID, req.OperationID)
}

// Cancel stops an in-flight removal operation before the point of no return.
// Calling Cancel after the point of no return returns ErrCancelTooLate; calling
// it after the operation has settled returns ErrAlreadyFinished.
func (o *Owner) Cancel(ctx context.Context, projectID, operationID string) (wire.ProjectRemovalResult, error) {
	result, cancel, status := o.liveCancel(projectID, operationID)
	switch status {
	case cancelStatusActive:
		if cancel != nil {
			cancel(ErrUserCanceled)
		}
		return result, nil
	case cancelStatusCommitted:
		return wire.ProjectRemovalResult{}, ErrCancelTooLate
	case cancelStatusNotLive:
	}
	row, found, err := o.Store.read(ctx, operationID)
	if err != nil {
		return wire.ProjectRemovalResult{}, err
	}
	if !found || row.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, ErrOperationNotFound
	}
	return wire.ProjectRemovalResult{}, ErrAlreadyFinished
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
			// A finishing run saves its settled result before calling forget, so re-read
			// once the operation is no longer live to avoid replaying stale unsettled state.
			fresh, ok, err := o.Store.read(ctx, req.OperationID)
			if err != nil {
				return acceptedRemoval{}, err
			}
			if ok {
				row = fresh
			}
		}
		replay, err := o.replay(ctx, row)
		return acceptedRemoval{result: replay}, err
	}
	// A running operation keeps the project's lifecycle; a new id is refused, not recorded as a failure.
	if o.liveForProject(projectID) {
		return acceptedRemoval{}, fmt.Errorf("project removal already running: %w", project.ErrProjectBusy)
	}
	assessment, err := o.reviewSelection(ctx, projectID, req)
	if err != nil {
		return acceptedRemoval{}, err
	}
	result := wire.ProjectRemovalResult{OperationID: req.OperationID, ProjectID: projectID, ProjectState: "unknown", CleanupState: "not_requested", Extensions: append([]string{}, req.RemoveExtensions...)}
	if o.Managed != nil {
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

func (o *Owner) execute(ctx, postCommitCtx context.Context, projectID string, req wire.ProjectRemovalRequest, assessment wire.ProjectRemovalAssessment, result wire.ProjectRemovalResult) (wire.ProjectRemovalResult, error) {
	// Receipts outlive runner cancellation: a run stopped by shutdown still records the observed state.
	receiptCtx := context.WithoutCancel(postCommitCtx)
	if o.Managed != nil {
		if err := o.Managed.Prepare(ctx, projectID, req.OperationID); err != nil {
			if gate := CancelGateFromContext(ctx); gate != nil && gate.IsUserCanceled(ctx) {
				err = &Failure{Code: wire.ApiErrorCodeProjectRemovalCanceled, Message: gate.CanceledMessage()}
			}
			result = o.deletionFailure(receiptCtx, result, err, false)
			result.ManagedFilesState = wire.ManagedFilesStateRetained
			return result, o.Store.save(receiptCtx, result, true)
		}
	}
	var work db.WorkTally
	if gate := CancelGateFromContext(ctx); gate != nil {
		gate.SetCommitContext(db.WithWorkTally(postCommitCtx, &work))
	}
	if err := o.Delete(db.WithWorkTally(ctx, &work), projectID, req.Force, req.DependentsDigest, func(progress wire.ProjectRemovalProgress) { o.progress(req.OperationID, progress) }); err != nil {
		slog.WarnContext(ctx, "project removal did not complete", "project_id", projectID, "operation_id", req.OperationID, "err", err)
		passedPoint := CancelGateFromContext(ctx).PassedPointOfNoReturn()
		result = o.deletionFailure(receiptCtx, result, err, passedPoint)
		o.settleManagedFiles(receiptCtx, &result)
		return result, o.Store.save(receiptCtx, result, true)
	}
	observability.RecordWork("project.remove", work.Work().Counters())
	result.ProjectState = "deleted"
	o.settleManagedFiles(receiptCtx, &result)
	if len(req.RemoveExtensions) == 0 {
		return result, o.Store.save(receiptCtx, result, true)
	}
	result.CleanupState = "interrupted"
	if err := o.Store.save(receiptCtx, result, false); err != nil {
		return result, err
	}
	o.progress(req.OperationID, wire.ProjectRemovalProgress{Phase: "extensions"})
	result = o.cleanup(postCommitCtx, assessment, req, result)
	return result, o.Store.save(receiptCtx, result, true)
}

func (o *Owner) deletionFailure(ctx context.Context, result wire.ProjectRemovalResult, cause error, passedPoint bool) wire.ProjectRemovalResult {
	result.CleanupState, result.FailureCode = "retained", string(wire.ApiErrorCodeProjectRemovalFailed)
	_, err := project.GetForRemoval(ctx, o.Projects, result.ProjectID)
	switch {
	case errors.Is(err, project.ErrNotFound):
		result.ProjectState = "deleted"
		result.Reason = "The project is no longer registered. Extensions were kept because this removal did not complete."
	case err != nil:
		result.ProjectState = "unknown"
		result.Reason = "The project removal outcome could not be confirmed. Extensions were kept."
	default:
		result.ProjectState = "retained"
		if passedPoint {
			result.Reason = PartialDeletionRetainedReason
		} else {
			result.Reason = "The project could not be deleted. Extensions were kept."
		}
		var failure *Failure
		if errors.As(cause, &failure) {
			result.FailureCode, result.Reason = string(failure.Code), failure.Message
			result.Documents, result.Sessions, result.Workers, result.Overlays = failure.Documents, failure.Sessions, failure.Workers, failure.Overlays
			result.DependentsDigest = failure.DependentsDigest
			if len(failure.DocumentPaths) > 0 {
				result.DocumentPaths = append([]string(nil), failure.DocumentPaths...)
			}
			if len(failure.SessionTitles) > 0 {
				result.SessionTitles = append([]string(nil), failure.SessionTitles...)
			}
			if len(failure.UnreadableWorkers) > 0 {
				result.UnreadableWorkers = append([]string(nil), failure.UnreadableWorkers...)
			}
			if len(failure.BackgroundProcesses) > 0 {
				result.BackgroundProcesses = append([]wire.ProjectBackgroundProcess(nil), failure.BackgroundProcesses...)
			}
		}
	}
	return result
}

func (o *Owner) reviewSelection(ctx context.Context, projectID string, req wire.ProjectRemovalRequest) (wire.ProjectRemovalAssessment, error) {
	if len(req.RemoveExtensions) > 256 {
		return wire.ProjectRemovalAssessment{}, ErrInvalidSelection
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
