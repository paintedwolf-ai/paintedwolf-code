package submissions

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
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
	return m.hostTurnWithAdmission(ctx, sessionID, origin, in, admission, false)
}

func (m *Service) hostTurnWithAdmission(
	ctx context.Context,
	sessionID string,
	origin store.PromptSubmissionOrigin,
	in promptinput.Input,
	admission *store.SubmissionAdmission,
	allowHostBlocked bool,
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
	if origin == store.PromptSubmissionOriginLoopWake && !allowHostBlocked && m.hostBlocked(ctx, sessionID) {
		return nil, nil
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
		return nil, err
	}
	if admission != nil && admission.BeforeCommit != nil && !created {
		return nil, nil
	}
	if admission != nil && admission.AfterCommit != nil {
		if err := admission.AfterCommit(); err != nil {
			return nil, err
		}
	}
	lock := m.promptLocks.Acquire(sessionID)
	if err := lock.LockContext(ctx); err != nil {
		// Stop holds the prompt lock while canceling and draining async host turns.
		// A receipt already closed by stop is left untouched.
		claim, claimed, claimErr := m.submissionStore.ClaimPromptSubmission(context.WithoutCancel(ctx), row.ID)
		if claimed {
			claimErr = m.finishSubmission(ctx, claim, nil, err)
		}
		return nil, errors.Join(err, claimErr)
	}
	return m.RunClaimedLocked(ctx, row.ID, lock)
}
