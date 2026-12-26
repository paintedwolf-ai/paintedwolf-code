package submissions

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromptHostTurn runs a host-initiated turn behind a durable receipt.
func (m *Service) PromptHostTurn(ctx context.Context, sessionID string, origin store.PromptSubmissionOrigin, text string) (*promptresult.Result, error) {
	in := promptinput.Input{TurnKind: turnkind.HostSignal, Text: text, HostSignal: hostSignalForOrigin(origin), WorkerJobID: workercontext.Job(ctx)}
	if origin == store.PromptSubmissionOriginWorkerCloseout {
		in.ProseFinish = true
	}
	return m.HostTurnWithAdmission(ctx, sessionID, origin, in, nil)
}

func hostSignalForOrigin(origin store.PromptSubmissionOrigin) *promptinput.HostSignal {
	switch origin {
	case store.PromptSubmissionOriginWorkerCloseout:
		return &promptinput.HostSignal{Kind: api.MessageKindHostKick, ID: string(anchor.WorkerCloseout)}
	case store.PromptSubmissionOriginGroundingRetry:
		return &promptinput.HostSignal{Kind: api.MessageKindHostKick, ID: string(anchor.WorkerCitationGrounding)}
	default:
		return nil
	}
}

// The validated payload determines the kind. Shadow it only in receipt bytes.
type hostReceipt struct {
	promptinput.Input
	TurnKind *turnkind.Kind `json:"turn_kind,omitempty"`
}

// HostTurnWithAdmission admits and executes one host receipt.
func (m *Service) HostTurnWithAdmission(
	ctx context.Context,
	sessionID string,
	origin store.PromptSubmissionOrigin,
	in promptinput.Input,
	admission *store.SubmissionAdmission,
) (*promptresult.Result, error) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil || m.people == nil) {
		return nil, fmt.Errorf("prompt manager unavailable")
	}
	if !origin.HostInitiated() {
		return nil, fmt.Errorf("host turn requires a host origin, got %q", origin)
	}
	if !in.IsHostTurn() {
		return nil, fmt.Errorf("host turn requires a host turn kind, got %q", in.TurnKind)
	}
	ctx, unlockDispatch := m.LockDispatch(ctx, sessionID)
	defer unlockDispatch()
	if origin == store.PromptSubmissionOriginLoopWake {
		if blocked, err := m.hostBlocked(ctx, sessionID); err != nil {
			return nil, loopwake.UnbegunTurn("", err)
		} else if blocked {
			return nil, nil
		}
	}
	operationID := strings.TrimSpace(in.SubmissionID)
	if operationID == "" {
		operationID = uuid.NewString()
	}
	if admission != nil && admission.Eligible != nil && !admission.Eligible(ctx) {
		return nil, nil
	}
	row, created, err := m.admitPrompt(ctx, sessionID, operationID, origin, hostReceipt{Input: in}, in, admission)
	if err != nil {
		return nil, loopwake.UnbegunTurn("", err)
	}
	if admission != nil && admission.BeforeCommit != nil && !created {
		return nil, nil
	}
	if admission != nil && admission.AfterCommit != nil {
		if err := admission.AfterCommit(); err != nil {
			return nil, err
		}
	}
	resp, err := m.runHostReceipt(ctx, row, false)
	var unbegun *loopwake.UnbegunTurnError
	if job := in.WorkerJobID; job != "" && errors.As(err, &unbegun) && unbegun.ReceiptID != "" {
		m.owedResumes.Store(job, unbegun.ReceiptID)
	}
	return resp, err
}

// ResumeHostTurn runs a stored receipt whose turn did not begin.
func (m *Service) ResumeHostTurn(ctx context.Context, sessionID, receiptID string) (*promptresult.Result, error) {
	ctx, unlockDispatch := m.LockDispatch(ctx, sessionID)
	defer unlockDispatch()
	row, err := m.submissionStore.GetPromptSubmission(ctx, receiptID)
	if err != nil {
		return nil, loopwake.UnbegunTurn(receiptID, err)
	}
	return m.runHostReceipt(ctx, row, true)
}

// runHostReceipt runs a host turn from its receipt. A receipt that an earlier
// run claimed is run again only if resumed says that its turn did not begin.
func (m *Service) runHostReceipt(ctx context.Context, row *store.PromptSubmission, resumed bool) (*promptresult.Result, error) {
	lock := m.promptLocks.Acquire(row.SessionID)
	if err := lock.LockContext(ctx); err != nil {
		var unbegun *loopwake.UnbegunTurnError
		if kept := loopwake.UnbegunTurn(row.ID, err); owesTurn(row) && errors.As(kept, &unbegun) {
			return nil, kept
		}
		// Stop holds the prompt lock while canceling and draining async host turns.
		// A receipt already closed by stop is left untouched.
		claim, claimed, claimErr := m.submissionStore.ClaimPromptSubmission(context.WithoutCancel(ctx), row.ID)
		if claimed {
			claimErr = m.finishSubmission(ctx, claim, nil, err)
		}
		return nil, errors.Join(err, claimErr)
	}
	var claimed *store.PromptSubmission
	var won bool
	var turn lifecycle.Turn
	var err error
	if m.Gate != nil {
		turn, err = m.Gate.Take(ctx, row.SessionID, func() (err error) {
			claimed, won, err = m.submissionStore.ClaimPromptSubmission(ctx, row.ID)
			return err
		})
	} else {
		claimed, won, err = m.submissionStore.ClaimPromptSubmission(ctx, row.ID)
	}
	if err != nil {
		lock.Unlock()
		if owesTurn(row) {
			err = loopwake.UnbegunTurn(row.ID, err)
		}
		return nil, err
	}
	if !won && (!resumed || claimed.Status != store.PromptSubmissionRunning) {
		lock.Unlock()
		return Result(claimed)
	}
	return m.runClaimed(ctx, turn, claimed, lock)
}
