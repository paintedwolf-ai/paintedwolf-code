package submissions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
)

// AdmitPrompt persists a client-authored prompt before coordinator work begins.
func (m *Service) AdmitPrompt(ctx context.Context, sessionID, operationID string, requestIdentity any, in promptinput.Input) (*store.PromptSubmission, bool, error) {
	if m == nil {
		return nil, false, fmt.Errorf("prompt manager unavailable")
	}
	unlock := m.LockAdmission(sessionID)
	defer unlock()
	return m.admitPrompt(ctx, sessionID, operationID, store.PromptSubmissionOriginUser, requestIdentity, in, nil)
}

func (m *Service) admitPrompt(
	ctx context.Context,
	sessionID, operationID string,
	origin store.PromptSubmissionOrigin,
	requestIdentity any,
	in promptinput.Input,
	admission *store.SubmissionAdmission,
) (*store.PromptSubmission, bool, error) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, false, fmt.Errorf("prompt manager unavailable")
	}
	if err := in.Validate(); err != nil {
		return nil, false, err
	}
	parsed, err := uuid.Parse(strings.TrimSpace(operationID))
	if err != nil {
		return nil, false, fmt.Errorf("operation_id must be a UUID")
	}
	operationID = parsed.String()
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	digest, err := Digest(sessionID, operationID, requestIdentity)
	if err != nil {
		return nil, false, err
	}
	// Existing receipts retain their identity even if the ceiling changed later.
	if existing, readErr := m.submissionStore.GetPromptSubmission(ctx, operationID); readErr == nil {
		if existing.SessionID != sessionID || existing.InputDigest != digest {
			return nil, false, &store.PromptSubmissionConflictError{ID: operationID}
		}
		return existing, false, nil
	} else if !errors.Is(readErr, store.ErrPromptSubmissionNotFound) {
		return nil, false, readErr
	}
	modeIntent := in.ModeIntent
	if in.IsRecoveryTurn() {
		in, err = m.Recovery.Prepare(ctx, sessionID, in)
		if err != nil {
			return nil, false, err
		}
	}
	// Reject known limits synchronously so the caller retains its unsent draft.
	// Execution checks again because earlier queued work can consume the runway.
	if err := m.Spend.Check(ctx, sessionID, sess); err != nil {
		if errors.Is(err, spendguard.ErrCeiling) {
			return nil, false, err
		}
		slog.WarnContext(ctx, "check prompt admission spend ceiling", "session_id", sessionID, "error", err)
	}
	in.SubmissionID = operationID
	attachmentBlobIDs := make([]string, 0, len(in.ContentParts))
	for _, part := range in.ContentParts {
		if blobID := strings.TrimSpace(part.BlobID); blobID != "" {
			attachmentBlobIDs = append(attachmentBlobIDs, blobID)
		}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, false, fmt.Errorf("encode prompt input: %w", err)
	}
	submittedBy := ""
	if origin == store.PromptSubmissionOriginUser {
		sender, err := people.Acting(ctx, m.people)
		if err != nil {
			return nil, false, err
		}
		submittedBy = sender.ID
	}
	var row *store.PromptSubmission
	var created bool
	err = m.Gate.WithSessionTreeAdmission(ctx, sessionID, func() error {
		var putErr error
		row, created, putErr = m.submissionStore.PutPromptSubmission(ctx, store.PromptSubmission{
			Admission:         admission,
			Mode:              modeIntent,
			ID:                operationID,
			SessionID:         sessionID,
			ProjectID:         sess.ProjectID,
			InputDigest:       digest,
			InputJSON:         string(raw),
			Origin:            origin,
			AttachmentBlobIDs: attachmentBlobIDs,
			SubmittedBy:       submittedBy,
		})
		return putErr
	})
	return row, created, err
}

// ReplayPromptSubmission checks an operation before request preparation.
func (m *Service) ReplayPromptSubmission(ctx context.Context, sessionID, operationID string, requestIdentity any) (*store.PromptSubmission, bool, error) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, false, fmt.Errorf("prompt manager unavailable")
	}
	digest, err := Digest(sessionID, operationID, requestIdentity)
	if err != nil {
		return nil, false, err
	}
	row, err := m.submissionStore.GetPromptSubmission(ctx, operationID)
	if errors.Is(err, store.ErrPromptSubmissionNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if row.SessionID != sessionID || row.InputDigest != digest {
		return nil, false, &store.PromptSubmissionConflictError{ID: operationID}
	}
	return row, true, nil
}

func Digest(sessionID, operationID string, requestIdentity any) (string, error) {
	_, err := uuid.Parse(strings.TrimSpace(operationID))
	if err != nil {
		return "", fmt.Errorf("operation_id must be a UUID")
	}
	raw, err := json.Marshal(struct {
		SessionID string `json:"session_id"`
		Request   any    `json:"request"`
	}{strings.TrimSpace(sessionID), requestIdentity})
	if err != nil {
		return "", fmt.Errorf("encode prompt identity: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

// ErrInFlight reports a replay without a terminal result.
var ErrInFlight = errors.New("prompt submission is still running")

type promptSubmissionDispatchContextKey struct{}
type promptSubmissionDispatchLoopContextKey struct{}
type userPromptReceiptContextKey struct{}

func DispatchHeld(ctx context.Context, sessionID string) bool {
	heldSessionID, _ := ctx.Value(promptSubmissionDispatchContextKey{}).(string)
	return heldSessionID == sessionID
}

func UserReceiptOpen(ctx context.Context) bool {
	open, _ := ctx.Value(userPromptReceiptContextKey{}).(bool)
	return open
}

func DispatchLoopActive(ctx context.Context) bool {
	active, _ := ctx.Value(promptSubmissionDispatchLoopContextKey{}).(bool)
	return active
}

func (m *Service) LockDispatch(ctx context.Context, sessionID string) (context.Context, func()) {
	if DispatchHeld(ctx, sessionID) {
		return ctx, func() {}
	}
	dispatch := m.dispatch.Acquire(sessionID)
	dispatch.Lock()
	return context.WithValue(ctx, promptSubmissionDispatchContextKey{}, sessionID), dispatch.Unlock
}

// RunPromptSubmission dispatches one admitted receipt in admission order.
func (m *Service) RunPromptSubmission(ctx context.Context, submissionID string) (*promptresult.Result, error) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, fmt.Errorf("prompt manager unavailable")
	}
	row, err := m.submissionStore.GetPromptSubmission(ctx, submissionID)
	if err != nil {
		return nil, err
	}
	if row.Status != store.PromptSubmissionQueued {
		return Result(row)
	}
	var in promptinput.Input
	if err := in.ReadJournal(row.InputJSON); err != nil {
		ctx, unlock := m.LockDispatch(ctx, row.SessionID)
		defer unlock()
		return m.dispatchPromptSubmissions(ctx, row.SessionID, row.ID)
	}
	drafts, err := m.Drafts.WaitsAsDraft(ctx, row)
	if err != nil {
		return nil, err
	}
	held := DispatchHeld(ctx, row.SessionID)
	var dispatch *promptstate.Lock
	if !held {
		dispatch = m.dispatch.Acquire(row.SessionID)
	}
	if drafts && !held && !dispatch.TryLock() {
		if err := m.RouteDraft(ctx, row, in.Text); err != nil {
			return nil, err
		}
		return m.waitingPromptSubmissionResult(ctx, row.ID)
	}
	if !held && !drafts {
		dispatch.Lock()
	}
	if !held {
		defer dispatch.Unlock()
		ctx = context.WithValue(ctx, promptSubmissionDispatchContextKey{}, row.SessionID)
	}
	return m.dispatchPromptSubmissions(ctx, row.SessionID, row.ID)
}

// DrainPromptSubmissions resumes queued receipts in admission order.
func (m *Service) DrainPromptSubmissions(ctx context.Context, sessionID string) error {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return fmt.Errorf("prompt manager unavailable")
	}
	ctx, unlock := m.LockDispatch(ctx, sessionID)
	defer unlock()
	_, err := m.dispatchPromptSubmissions(ctx, sessionID, "")
	return err
}

func (m *Service) dispatchPromptSubmissions(ctx context.Context, sessionID, targetID string) (*promptresult.Result, error) {
	ctx = context.WithValue(ctx, promptSubmissionDispatchLoopContextKey{}, true)
	var targetFailure error
	for {
		queued, err := m.submissionStore.ListRunnablePromptSubmissions(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		if len(queued) == 0 {
			if targetID == "" {
				return nil, nil
			}
			if targetFailure != nil {
				return nil, targetFailure
			}
			row, getErr := m.submissionStore.GetPromptSubmission(ctx, targetID)
			if getErr != nil {
				return nil, getErr
			}
			return Result(row)
		}
		drafts := queued[1:]
		if m.queueHeld(ctx, sessionID) {
			drafts = queued
		}
		if err := m.routeWaitingQueueableSubmissions(ctx, drafts); err != nil {
			return nil, err
		}
		force := m.queue != nil && m.queue.Snapshot(sessionID).Sending
		head := &queued[0]
		if !force && !m.roundComplete(ctx, sessionID) {
			// A host turn that a restart cut off is part of the open round, which may
			// wait for what that turn does. Only what the person sent waits for the
			// round.
			host := slices.IndexFunc(queued, func(row store.PromptSubmission) bool { return row.Origin.HostInitiated() })
			if host < 0 {
				if err := m.routeWaitingQueueableSubmissions(ctx, queued); err != nil {
					return nil, err
				}
				return m.waitingPromptSubmissionResult(ctx, targetID)
			}
			head = &queued[host]
		}
		if m.queue != nil && m.queue.Has(sessionID, head.ID) {
			dispatchable, dispatchErr := m.HeadDispatchable(ctx, sessionID)
			if dispatchErr != nil {
				return nil, dispatchErr
			}
			if !dispatchable {
				return m.waitingPromptSubmissionResult(ctx, targetID)
			}
			progressed, drainErr := m.DrainNext(ctx, sessionID)
			if drainErr != nil {
				return nil, drainErr
			}
			if progressed {
				continue
			}
			return m.waitingPromptSubmissionResult(ctx, targetID)
		}
		_, deferred, runErr := m.runOrderedPromptSubmission(ctx, head)
		if runErr != nil {
			if head.ID == targetID {
				targetFailure = runErr
			}
			stored, getErr := m.submissionStore.GetPromptSubmission(ctx, head.ID)
			if getErr != nil {
				return nil, errors.Join(runErr, getErr)
			}
			if !stored.Status.IsTerminal() {
				return nil, runErr
			}
			continue
		}
		if deferred {
			return &promptresult.Result{}, nil
		}
	}
}

func (m *Service) waitingPromptSubmissionResult(ctx context.Context, targetID string) (*promptresult.Result, error) {
	if targetID == "" {
		return nil, nil
	}
	row, err := m.submissionStore.GetPromptSubmission(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if row.Status == store.PromptSubmissionQueued {
		return &promptresult.Result{}, nil
	}
	return Result(row)
}

// queueHeld reports whether the session's drafts wait for the person. A hold
// that cannot be read holds them, and the draft shows it.
func (m *Service) queueHeld(ctx context.Context, sessionID string) bool {
	if m.queue == nil {
		return false
	}
	held, err := m.queue.Held(sessionID, func() (queue.HoldState, error) {
		state, readErr := m.submissionStore.QueueHold(ctx, sessionID)
		return queue.HoldState{Paused: state.Paused, ArrangingClients: state.ArrangingClients}, readErr
	})
	if err != nil {
		slog.ErrorContext(ctx, "the stored hold of a queue is unreadable; the queue waits", "session_id", sessionID, "error", err)
	}
	return held
}

func (m *Service) routeWaitingQueueableSubmissions(ctx context.Context, rows []store.PromptSubmission) error {
	for i := range rows {
		row := &rows[i]
		if m.queue != nil && m.queue.Has(row.SessionID, row.ID) {
			continue
		}
		var in promptinput.Input
		if err := in.ReadJournal(row.InputJSON); err != nil {
			continue
		}
		drafts, err := m.Drafts.WaitsAsDraft(ctx, row)
		if err != nil {
			return err
		}
		if !drafts {
			continue
		}
		if err := m.RouteDraft(ctx, row, in.Text); err != nil {
			return err
		}
	}
	return nil
}

func (m *Service) runOrderedPromptSubmission(ctx context.Context, row *store.PromptSubmission) (*promptresult.Result, bool, error) {
	var in promptinput.Input
	if err := in.ReadJournal(row.InputJSON); err != nil {
		return nil, false, m.failUndecodableSubmission(ctx, row.ID, err)
	}
	opened, err := m.submissionStore.OpenedReceipts(ctx, row.SessionID, row.ID)
	if err != nil {
		return nil, false, err
	}
	if len(opened) > 1 {
		return nil, false, m.rerunLinkedTurn(ctx, row.SessionID, opened)
	}
	lock := m.promptLocks.Acquire(row.SessionID)
	if in.RidesQueue() && len(opened) == 0 {
		if !lock.TryLock() {
			if err := m.RouteDraft(ctx, row, in.Text); err != nil {
				return nil, false, err
			}
			return nil, true, nil
		}
	} else {
		lock.Lock()
	}
	resp, err := m.RunClaimedLocked(ctx, row.ID, lock)
	return resp, false, err
}

// rerunLinkedTurn runs an interrupted turn again with all the prompts that were
// linked into its message, so none of them is asked a second time.
func (m *Service) rerunLinkedTurn(ctx context.Context, sessionID string, receipts []string) error {
	var claimed []store.PromptSubmission
	var all bool
	turn, err := m.claimFromDraft(ctx, sessionID, receipts, func() (ok bool, err error) {
		claimed, all, err = m.submissionStore.ClaimPromptSubmissions(ctx, receipts)
		return all, err
	})
	if err != nil {
		return err
	}
	if !all {
		return fmt.Errorf("the prompts of an interrupted turn are no longer claimable")
	}
	return m.runQueuedTurn(ctx, turn, sessionID, claimed)
}

// claimPrompt takes one waiting prompt for a turn, out of the draft too.
func (m *Service) claimPrompt(ctx context.Context, submissionID string) (row *store.PromptSubmission, turn lifecycle.Turn, claimed bool, err error) {
	waiting, err := m.submissionStore.GetPromptSubmission(ctx, submissionID)
	if err != nil {
		return nil, turn, false, err
	}
	turn, err = m.claimFromDraft(ctx, waiting.SessionID, []string{submissionID}, func() (bool, error) {
		row, claimed, err = m.submissionStore.ClaimPromptSubmission(ctx, submissionID)
		return claimed, err
	})
	return row, turn, claimed, err
}

// claimFromDraft claims behind the gate that a stop closes: a stop that has
// begun leaves the prompts where they wait.
func (m *Service) claimFromDraft(ctx context.Context, sessionID string, ids []string, claim func() (bool, error)) (lifecycle.Turn, error) {
	var removed bool
	turn, err := m.Gate.Take(ctx, sessionID, func() (err error) {
		if m.queue == nil {
			_, err = claim()
			return err
		}
		removed, err = m.queue.Claim(sessionID, ids, claim)
		return err
	})
	if removed {
		m.Drafts.Publish(ctx, sessionID, m.queue.Snapshot(sessionID).Revision)
	}
	return turn, err
}

// leftToStop reports a claimed prompt whose turn a stop refused before it
// opened. The stop began after the claim, so it settles the receipt itself.
func (m *Service) leftToStop(turn lifecycle.Turn, dispatch *submissionstate.Dispatch, runErr error) bool {
	return runErr != nil && !dispatch.Began() && !dispatch.StopsItself() && !m.Gate.MayDrain(turn)
}

// RunClaimedLocked releases the held session lock on every return path.
func (m *Service) RunClaimedLocked(ctx context.Context, submissionID string, lock *promptstate.Lock) (*promptresult.Result, error) {
	row, turn, claimed, err := m.claimPrompt(ctx, submissionID)
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	if !claimed {
		lock.Unlock()
		return Result(row)
	}
	return m.runClaimed(ctx, turn, row, lock)
}

// runClaimed runs a claimed receipt and closes it. The receipt of a wake stays
// claimed if its turn did not begin although nothing refused it.
func (m *Service) runClaimed(ctx context.Context, turn lifecycle.Turn, row *store.PromptSubmission, lock *promptstate.Lock) (*promptresult.Result, error) {
	var in promptinput.Input
	if err := in.ReadJournal(row.InputJSON); err != nil {
		lock.Unlock()
		finishErr := m.submissionStore.FinishPromptSubmission(context.WithoutCancel(ctx), row.ID, row.ClaimToken, store.PromptSubmissionFailed, "", store.PromptSubmissionFailure{Message: "stored prompt input is invalid: " + err.Error()})
		if finishErr != nil {
			return nil, errors.Join(err, finishErr)
		}
		m.publishClosedWithoutTurn(context.WithoutCancel(ctx), row)
		var drainErr error
		if !DispatchLoopActive(ctx) {
			drainErr = m.DrainPromptSubmissions(actionoutcome.IndependentWork(context.WithoutCancel(ctx)), row.SessionID)
		}
		return nil, errors.Join(err, drainErr)
	}
	if row.SubmittedBy != "" {
		in.AuthorPersonID = row.SubmittedBy
	} else if in.IsHostTurn() && in.HostSignal.TranscriptVisible {
		in.AuthorPersonID = strings.TrimSpace(in.HostSignal.AuthorPersonID)
	}
	runCtx := ctx
	if row.Origin == store.PromptSubmissionOriginUser {
		runCtx = context.WithValue(ctx, userPromptReceiptContextKey{}, true)
	}
	runCtx, dispatch := submissionstate.WithDispatch(runCtx, row.ID)
	if owesTurn(row) {
		dispatch.OweTurn()
	}
	resp, runErr := m.execute(runCtx, turn, row.SessionID, in, lock)
	if m.leftToStop(turn, dispatch, runErr) {
		return resp, runErr
	}
	var unbegun *loopwake.UnbegunTurnError
	if submissionstate.TurnOwed(runCtx) {
		runErr = loopwake.UnbegunTurn(row.ID, runErr)
	}
	if !errors.As(runErr, &unbegun) {
		if closeErr := m.finishSubmission(ctx, row, resp, runErr); closeErr != nil {
			return nil, errors.Join(runErr, closeErr)
		}
		if !dispatch.Began() {
			m.publishClosedWithoutTurn(context.WithoutCancel(ctx), row)
		}
	}
	if !DispatchLoopActive(ctx) && (row.Origin == store.PromptSubmissionOriginUser || !UserReceiptOpen(ctx)) {
		if drainErr := m.DrainPromptSubmissions(actionoutcome.IndependentWork(context.WithoutCancel(ctx)), row.SessionID); drainErr != nil {
			return nil, errors.Join(runErr, drainErr)
		}
	}
	return resp, runErr
}

// owesTurn reports whether a receipt stands for a wake.
func owesTurn(row *store.PromptSubmission) bool {
	return row.Origin == store.PromptSubmissionOriginLoopWake
}

// Prompts closed before a turn starts have no lifecycle event.
func (m *Service) publishClosedWithoutTurn(ctx context.Context, row *store.PromptSubmission) {
	if row.Origin == store.PromptSubmissionOriginUser {
		m.SubmissionState.Publish(ctx, row.SessionID)
	}
}

// AbandonPromptSubmission fails only unclaimed receipts.
func (m *Service) AbandonPromptSubmission(ctx context.Context, submissionID string, cause error) error {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return fmt.Errorf("prompt manager unavailable")
	}
	row, _, claimed, err := m.claimPrompt(ctx, submissionID)
	if err != nil || !claimed {
		return err
	}
	failure := store.PromptSubmissionFailure{Message: cause.Error()}
	if code, ok := noticeerr.CodeOf(cause); ok {
		failure.Code = string(code)
	}
	hostCtx := context.WithoutCancel(ctx)
	if err := m.submissionStore.FinishPromptSubmission(hostCtx, row.ID, row.ClaimToken, store.PromptSubmissionFailed, "", failure); err != nil {
		return err
	}
	m.publishClosedWithoutTurn(hostCtx, row)
	return nil
}

// failUndecodableSubmission prevents recovery from retrying invalid stored input.
func (m *Service) failUndecodableSubmission(ctx context.Context, submissionID string, decodeErr error) error {
	row, _, claimed, err := m.claimPrompt(ctx, submissionID)
	if err != nil {
		return errors.Join(decodeErr, err)
	}
	if !claimed {
		return decodeErr
	}
	finishErr := m.submissionStore.FinishPromptSubmission(context.WithoutCancel(ctx), row.ID, row.ClaimToken, store.PromptSubmissionFailed, "", store.PromptSubmissionFailure{Message: "stored prompt input is invalid: " + decodeErr.Error()})
	if finishErr == nil {
		m.publishClosedWithoutTurn(context.WithoutCancel(ctx), row)
	}
	return errors.Join(decodeErr, finishErr)
}

// RecoverPromptSubmissions resolves work interrupted by host exit. The chat of
// each prompt comes with it, so that none has to be read before its turn.
func (m *Service) RecoverPromptSubmissions(ctx context.Context) ([]store.QueuedPrompt, error) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, fmt.Errorf("prompt manager unavailable")
	}
	queued, err := m.submissionStore.RecoverPromptSubmissions(ctx)
	if err != nil {
		return nil, err
	}
	for _, prompt := range queued {
		m.Gate.Know(prompt.SessionID, prompt.ChatID)
	}
	return queued, nil
}

func (m *Service) GetPromptSubmission(ctx context.Context, id string) (*store.PromptSubmission, error) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, fmt.Errorf("prompt manager unavailable")
	}
	return m.submissionStore.GetPromptSubmission(ctx, id)
}
