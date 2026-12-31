package submissions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// Prompt admits a person's message and runs its turn.
func (m *Service) Prompt(ctx context.Context, id string, text string) (*promptresult.Result, error) {
	in := promptinput.Input{TurnKind: turnkind.User, Text: text}
	row, _, err := m.AdmitPrompt(ctx, id, uuid.NewString(), in, in)
	if err != nil {
		return nil, err
	}
	ctx, unlockDispatch := m.LockDispatch(ctx, id)
	defer unlockDispatch()
	lock := m.promptLocks.Acquire(id)
	lock.Lock()
	return m.RunClaimedLocked(ctx, row.ID, lock)
}

// PromptWorker runs a worker job's turn. A non-empty assignment is written as
// the job's assignment row; an empty one continues the child's history.
func (m *Service) PromptWorker(ctx context.Context, id, jobID, assignment string) (*promptresult.Result, error) {
	ctx, unlockDispatch := m.LockDispatch(ctx, id)
	defer unlockDispatch()
	jobID = strings.TrimSpace(jobID)
	if receiptID, owed := m.owedResumes.Load(jobID); owed {
		resp, err := m.ResumeHostTurn(ctx, id, receiptID.(string))
		var unbegun *loopwake.UnbegunTurnError
		if !errors.As(err, &unbegun) {
			m.owedResumes.Delete(jobID)
		}
		return resp, err
	}
	// Assignment, when present, is the coordinator's instruction for this round.
	resp, err := m.Input(ctx, id, promptinput.Input{
		TurnKind: turnkind.User, Text: assignment, WorkerJobID: jobID,
		WorkerAssignment: strings.TrimSpace(assignment) != "",
	})
	if drainErr := m.DrainPromptSubmissions(context.WithoutCancel(ctx), id); drainErr != nil {
		return nil, errors.Join(err, drainErr)
	}
	return resp, err
}

// PromptWorkerContinuation runs a continuation round's turn. The host opens it
// with text; without any, the turn continues the child's history.
func (m *Service) PromptWorkerContinuation(ctx context.Context, id, jobID, text string) (*promptresult.Result, error) {
	ctx, unlockDispatch := m.LockDispatch(ctx, id)
	defer unlockDispatch()
	jobID = strings.TrimSpace(jobID)
	in := promptinput.Input{TurnKind: turnkind.User, Text: text, WorkerJobID: jobID}
	if strings.TrimSpace(text) != "" {
		in.TurnKind = turnkind.HostSignal
		in.HostSignal = &promptinput.HostSignal{
			Kind: api.MessageKindWorkerContinuation,
			ID:   "worker_continuation:" + jobID,
		}
	}
	resp, err := m.Input(ctx, id, in)
	if drainErr := m.DrainPromptSubmissions(context.WithoutCancel(ctx), id); drainErr != nil {
		return nil, errors.Join(err, drainErr)
	}
	return resp, err
}

func (m *Service) PromptWorkerResume(ctx context.Context, id, jobID, leaseID string, winner awaitstore.Condition, onAdmitted func() error) (*promptresult.Result, error) {
	ctx, release := m.LockDispatch(ctx, id)
	defer release()
	winner, err := m.WatchStore.PresentWait(ctx, id, jobID, winner)
	if err != nil {
		return nil, err
	}
	return m.HostTurnWithAdmission(ctx, id, store.PromptSubmissionOriginLoopWake, promptinput.Input{
		TurnKind:     turnkind.HostSignal,
		SubmissionID: strings.TrimSpace(leaseID), WorkerJobID: strings.TrimSpace(jobID), Text: loopwake.WaitEndedText(winner), ShowsResults: loopwake.WaitShows(winner),
		HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: string(anchor.LoopWake)},
	}, m.waitObservation(ctx, id, strings.TrimSpace(leaseID), winner, onAdmitted))
}

func (m *Service) WaitResume(ctx context.Context, id string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
	// Asynchronous delivery acquires its own dispatch lane.
	ctx = context.WithValue(ctx, promptSubmissionDispatchContextKey{}, "")
	ctx = context.WithValue(ctx, promptSubmissionDispatchLoopContextKey{}, false)
	ctx = context.WithValue(ctx, userPromptReceiptContextKey{}, false)
	ctx, release := m.LockDispatch(ctx, id)
	defer release()
	if !delivery.Pending() {
		return nil, nil
	}
	if delivery.Condition.Outcome == awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown) {
		if delivery.Admitted != nil {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
		}
		return nil, &workeroutcomes.ReadUnknownError{
			Kind:      workeroutcomes.ReadUnknownReadFailed,
			SessionID: strings.TrimSpace(id),
			Detail:    delivery.Condition.Report,
		}
	}
	winner, err := m.WatchStore.PresentWait(ctx, id, "", delivery.Condition)
	if err != nil {
		return nil, err
	}
	delivery.Condition = winner
	return m.HostTurnWithAdmission(ctx, id, store.PromptSubmissionOriginLoopWake, promptinput.Input{
		TurnKind:     turnkind.HostSignal,
		SubmissionID: strings.TrimSpace(delivery.LeaseID), Text: loopwake.WaitEndedText(delivery.Condition), ShowsResults: loopwake.WaitShows(delivery.Condition),
		HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: string(anchor.LoopWake)},
	}, m.waitObservation(ctx, id, strings.TrimSpace(delivery.LeaseID), delivery.Condition, delivery.Admitted))
}

func (m *Service) waitObservation(ctx context.Context, sessionID, leaseID string, winner awaitstore.Condition, acknowledge func() error) *store.SubmissionAdmission {
	return &store.SubmissionAdmission{AfterCommit: func() error {
		if acknowledge != nil {
			if err := acknowledge(); err != nil {
				return err
			}
		}
		var handle string
		if len(winner.Handles) > 0 {
			handle = winner.Handles[0]
		}
		awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
			SessionID: sessionID,
			LeaseID:   leaseID,
			Handle:    handle,
			Tool:      "wait",
			Phase:     "transcript_result_admitted",
			Outcome:   string(winner.Outcome),
		})
		return nil
	}}
}

func (m *Service) LoopWake(ctx context.Context, id string) (*promptresult.Result, error) {
	return m.HostTurnWithAdmission(ctx, id, store.PromptSubmissionOriginLoopWake, promptinput.Input{
		TurnKind: turnkind.HostSignal,
		Text:     surface.HostLoopWakeSentinel,
		HostSignal: &promptinput.HostSignal{
			Kind: api.MessageKindHostLoopWake,
			ID:   string(anchor.LoopWake),
		},
	}, nil)
}

// AmbientWakeEligible checks session lifecycle, human input, stop/spend gates, and worker exclusion.
func (m *Service) AmbientWakeEligible(ctx context.Context, id string) (eligible bool, retryable bool) {
	if m == nil || m.sessionStore == nil || m.submissionStore == nil {
		return false, false
	}
	sess, err := m.sessionStore.Get(ctx, id)
	if err != nil {
		return false, !errors.Is(err, store.ErrSessionNotFound)
	}
	if sess == nil || sess.ArchivedAt != nil || sess.IsWorkerChild() {
		return false, false
	}
	if sess.Status != api.SessionStatusIdle {
		return false, sess.Status.IsWorking()
	}
	if m.hostBlocked != nil {
		if blocked, err := m.hostBlocked(ctx, id); err != nil || blocked {
			return false, err != nil
		}
	}
	if m.Gate != nil && m.Gate.Stopping(tree.Root(sess)) {
		return false, false
	}
	if queued, err := m.submissionStore.ListRunnablePromptSubmissions(ctx, id); err != nil || len(queued) > 0 {
		return false, true
	}
	if m.queue != nil && len(m.queue.Snapshot(id).QueueItems) > 0 {
		return false, true
	}
	if m.Spend != nil {
		if err := m.Spend.Check(ctx, id, sess); err != nil {
			return false, false
		}
	}
	return true, false
}

// AmbientWatchWake admits and executes an ambient watch turn behind a stable batch receipt.
// Without text, the opening of the turn tells what it is for.
func (m *Service) AmbientWatchWake(ctx context.Context, id, submissionID, text string, admission *store.SubmissionAdmission) (*promptresult.Result, error) {
	if !DispatchHeld(ctx, id) {
		lock := m.dispatch.Acquire(id)
		if err := lock.LockContext(ctx); err != nil {
			return nil, err
		}
		defer lock.Unlock()
		ctx = context.WithValue(ctx, promptSubmissionDispatchContextKey{}, id)
	}
	if eligible, _ := m.AmbientWakeEligible(ctx, id); !eligible {
		return nil, nil
	}
	if text = strings.TrimSpace(text); text == "" {
		text = surface.HostLoopWakeSentinel
	}
	return m.HostTurnWithAdmission(ctx, id, store.PromptSubmissionOriginLoopWake, promptinput.Input{
		TurnKind:     turnkind.HostSignal,
		SubmissionID: strings.TrimSpace(submissionID),
		Text:         text,
		HostSignal:   &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: string(anchor.LoopWake)},
	}, admission)
}

func (m *Service) Input(ctx context.Context, id string, in promptinput.Input) (*promptresult.Result, error) {
	ctx, unlockDispatch := m.LockDispatch(ctx, id)
	defer unlockDispatch()
	lock := m.promptLocks.Acquire(id)
	lock.Lock()
	turn, err := m.Gate.Capture(ctx, id)
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	return m.execute(ctx, turn, id, in, lock)
}

// RouteDraft places a prompt in the editable draft while it still waits.
func (m *Service) RouteDraft(ctx context.Context, row *store.PromptSubmission, userPrompt string) error {
	if m == nil || m.queue == nil || row == nil {
		return nil
	}
	if err := m.Gate.WithSessionTreeAdmission(ctx, row.SessionID, func() error {
		var readErr error
		draft := m.queue.AppendOrdered(row.SessionID, row.ID, row.SubmittedBy, strings.TrimSpace(userPrompt), row.AdmissionSeq, row.CreatedAt, func() bool {
			var current *store.PromptSubmission
			current, readErr = m.submissionStore.GetPromptSubmission(ctx, row.ID)
			return readErr == nil && current.Status == store.PromptSubmissionQueued
		})
		if readErr != nil {
			return readErr
		}
		m.Drafts.Publish(ctx, row.SessionID, draft.Revision)
		return nil
	}); err != nil {
		return err
	}
	m.SubmissionState.Publish(context.WithoutCancel(ctx), row.SessionID)
	return nil
}

func (m *Service) HeadDispatchable(ctx context.Context, sessionID string) (bool, error) {
	queued, err := m.submissionStore.ListRunnablePromptSubmissions(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("read queued prompt order before draft drain: %w", err)
	}
	if len(queued) > 0 && !m.queue.Has(sessionID, queued[0].ID) {
		// The dispatcher settles the earlier draft-ineligible receipt.
		return false, nil
	}
	return true, nil
}

func (m *Service) DrainNext(ctx context.Context, id string) (bool, error) {
	if m == nil || m.queue == nil {
		return false, nil
	}
	var claimed []store.PromptSubmission
	var ok bool
	turn, err := m.Gate.Take(ctx, id, func() (err error) {
		_, ok, err = m.queue.TakeNextTurn(id, func(pending []api.QueueItem) error {
			ids := make([]string, len(pending))
			for i := range pending {
				ids[i] = pending[i].ID
			}
			rows, allClaimed, claimErr := m.submissionStore.ClaimPromptSubmissions(ctx, ids)
			if claimErr != nil {
				return claimErr
			}
			if !allClaimed {
				return fmt.Errorf("queued prompt turn is no longer claimable")
			}
			claimed = rows
			return nil
		})
		return err
	})
	if err != nil {
		return false, fmt.Errorf("claim queued prompt turn: %w", err)
	}
	if !ok {
		return false, nil
	}
	m.Drafts.Publish(ctx, id, m.queue.Snapshot(id).Revision)
	if err := m.runQueuedTurn(context.WithoutCancel(ctx), turn, id, claimed); err != nil {
		return true, err
	}
	return true, nil
}

func (m *Service) TakeSend(ctx context.Context, id string) ([]api.Message, error) {
	if m == nil || m.queue == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, nil
	}
	var applied api.Message
	_, ok, err := m.queue.TakeSendTurn(id, func(items []api.QueueItem) error {
		inputs := make([]promptinput.Input, 0, len(items))
		queuedIDs := make([]string, 0, len(items))
		for _, item := range items {
			row, getErr := m.submissionStore.GetPromptSubmission(ctx, item.ID)
			if getErr != nil {
				return getErr
			}
			in, decodeErr := promptinput.FromSubmission(row)
			if decodeErr != nil {
				return decodeErr
			}
			inputs = append(inputs, in)
			switch row.Status {
			case store.PromptSubmissionQueued:
				queuedIDs = append(queuedIDs, row.ID)
			case store.PromptSubmissionComplete:
				// The message is stored; only what follows it is repeated.
			default:
				return fmt.Errorf("queued send receipt %s is %s", row.ID, row.Status)
			}
		}
		in := promptinput.Coalesce(inputs)
		var settle func(*sql.Tx) error
		if len(queuedIDs) > 0 {
			settle = func(tx *sql.Tx) error {
				return m.submissionStore.SettleSentPromptsTx(ctx, tx, queuedIDs)
			}
		}
		var appendErr error
		applied, appendErr = m.continueUser(ctx, id, in, settle)
		if appendErr != nil {
			return appendErr
		}
		for _, item := range items {
			m.SubmissionState.Forget(item.ID)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("apply queued send: %w", err)
	}
	if !ok {
		return nil, nil
	}
	draft := m.queue.Snapshot(id)
	m.Drafts.Publish(ctx, id, draft.Revision)
	return []api.Message{applied}, nil
}

func (m *Service) runQueuedTurn(ctx context.Context, turn lifecycle.Turn, id string, claimedRows []store.PromptSubmission) error {
	ctx, unlockDispatch := m.LockDispatch(ctx, id)
	defer unlockDispatch()
	claimed := make([]*store.PromptSubmission, 0, len(claimedRows))
	inputs := make([]promptinput.Input, 0, len(claimedRows))
	var closeErr error
	for i := range claimedRows {
		row := &claimedRows[i]
		in, decodeErr := promptinput.FromSubmission(row)
		if decodeErr != nil {
			slog.ErrorContext(ctx, "queued prompt receipt input unusable; receipt failed",
				"session_id", id, "submission_id", row.ID, "err", decodeErr)
			if finishErr := m.submissionStore.FinishPromptSubmission(context.WithoutCancel(ctx), row.ID, row.ClaimToken,
				store.PromptSubmissionFailed, "", store.PromptSubmissionFailure{Message: decodeErr.Error()}); finishErr != nil {
				closeErr = errors.Join(closeErr, finishErr)
				slog.ErrorContext(ctx, "queued prompt receipt close failed",
					"session_id", id, "submission_id", row.ID, "err", finishErr)
			}
			continue
		}
		claimed = append(claimed, row)
		inputs = append(inputs, in)
	}
	if len(inputs) == 0 {
		m.SubmissionState.Publish(context.WithoutCancel(ctx), id)
		return closeErr
	}
	runCtx := context.WithValue(ctx, userPromptReceiptContextKey{}, true)
	ids := make([]string, len(claimed))
	for i, row := range claimed {
		ids[i] = row.ID
	}
	runCtx, dispatch := submissionstate.WithDispatch(runCtx, ids...)
	in := promptinput.Coalesce(inputs)
	lock := m.promptLocks.Acquire(id)
	lock.Lock()
	resp, err := m.execute(runCtx, turn, id, in, lock)
	if m.leftToStop(turn, dispatch, err) {
		return errors.Join(closeErr, err)
	}
	for _, row := range claimed {
		if finishErr := m.finishSubmission(ctx, row, resp, err); finishErr != nil {
			closeErr = errors.Join(closeErr, finishErr)
			if lifecycle.CancellationSource(finishErr) == "" {
				slog.ErrorContext(ctx, "queued prompt receipt close failed",
					"session_id", id, "submission_id", row.ID, "err", finishErr)
			}
		}
	}
	if !dispatch.Began() {
		m.SubmissionState.Publish(context.WithoutCancel(ctx), id)
	}
	return closeErr
}
