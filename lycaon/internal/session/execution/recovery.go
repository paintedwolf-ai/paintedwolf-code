package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

const sessionRecoveryPageSize = 256

// RecoverOrphanedTurns idles sessions left busy by process death. Still busy at
// boot means the engine went away under a live turn, so they settle as
// interrupted.
func (m *Recovery) RecoverOrphanedTurns(ctx context.Context) error {
	if m == nil || (m.sessionStore == nil) {
		return nil
	}
	repairErr := m.transcript.RepairPendingOutputs(ctx)
	if _, fault := bootrecovery.SplitItems(repairErr); fault != nil {
		return fault
	}
	recovering, turnErr := m.turnStore.RecoverTurns(ctx)
	if _, fault := bootrecovery.SplitItems(turnErr); fault != nil {
		return errors.Join(repairErr, fault)
	}
	draftErr := m.withdrawUnsettledDrafts(ctx, recovering)
	_, clockErr := m.turnStore.SettleAbandonedTurnClocks(ctx)
	settled := errors.Join(repairErr, turnErr, draftErr, clockErr)
	if _, fault := bootrecovery.SplitItems(settled); fault != nil {
		return settled
	}
	return errors.Join(settled, bootrecovery.Drain(ctx, "session", sessionRecoveryPageSize, m.sessionStore.ListBusySessionIDs,
		func(id string) string { return id }, m.idleInterruptedSession))
}

// withdrawUnsettledDrafts is idempotent, so a session with several
// recovering turns is simply visited again.
func (m *Recovery) withdrawUnsettledDrafts(ctx context.Context, recovering []store.Turn) error {
	return bootrecovery.Each(ctx, "session", recovering, func(turn store.Turn) string { return turn.SessionID },
		func(ctx context.Context, turn store.Turn) error {
			return m.transcript.WithdrawUnsettledDrafts(ctx, turn.SessionID)
		})
}

// RecoverOrphanedTurnsForSession repairs projections and fences one session after a panic.
func (m *Recovery) RecoverOrphanedTurnsForSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || (m.sessionStore == nil) || sessionID == "" {
		return nil
	}
	// Global repair visits only unacknowledged projections.
	repairErr := m.transcript.RepairPendingOutputs(ctx)
	if _, fault := bootrecovery.SplitItems(repairErr); fault != nil {
		return fault
	}
	return errors.Join(repairErr, m.fenceSession(ctx, sessionID))
}

func (m *Recovery) fenceSession(ctx context.Context, sessionID string) error {
	recovering, err := m.turnStore.RecoverTurnsForSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := m.withdrawUnsettledDrafts(ctx, recovering); err != nil {
		return err
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	if sess.Status != api.SessionStatusBusy {
		return nil
	}
	return m.idleInterruptedSession(ctx, sessionID)
}

// The busy status survives terminal turn fencing, so retry still finds any live draft.
func (m *Recovery) idleInterruptedSession(ctx context.Context, sessionID string) error {
	if err := m.transcript.WithdrawUnsettledDrafts(ctx, sessionID); err != nil {
		return err
	}
	if err := m.sessionStore.SetSessionStatus(ctx, sessionID, api.SessionStatusIdle); err != nil {
		return err
	}
	m.status.PublishIdle(ctx, sessionID, api.SessionIdleDispositionInterrupted)
	return nil
}

// RecoverSettledToolResults appends a tool result for each settled invocation
// whose result row is missing.
func (m *Recovery) RecoverSettledToolResults(ctx context.Context) error {
	if m == nil || (m.sessionStore == nil) || m.invocations == nil {
		return nil
	}
	lister, ok := m.invocations.(invocation.ProjectionRecoveryRecorder)
	if !ok {
		return fmt.Errorf("invocation recorder does not support bounded projection recovery")
	}
	return m.recoverUnansweredPages(ctx, lister.ListSettledWithoutResult)
}

// ReconcileToolResults restores missing result rows for one session before its
// history is assembled, so every recorded call reaches the model once.
func (m *Recovery) ReconcileToolResults(ctx context.Context, sessionID string) error {
	if m == nil || m.invocations == nil {
		return nil
	}
	lister, ok := m.invocations.(invocation.SessionProjectionRecoveryRecorder)
	if !ok {
		return nil
	}
	return m.recoverUnansweredPages(ctx, func(ctx context.Context, limit int) ([]invocation.UnansweredReceipt, error) {
		return lister.ListSettledWithoutResultForSession(ctx, sessionID, limit)
	})
}

func (m *Recovery) recoverUnansweredPages(ctx context.Context, list func(context.Context, int) ([]invocation.UnansweredReceipt, error)) error {
	return bootrecovery.Drain(ctx, "tool result", sessionRecoveryPageSize, list,
		func(item invocation.UnansweredReceipt) string { return item.Receipt.ID },
		func(ctx context.Context, item invocation.UnansweredReceipt) error {
			return m.transcript.AppendPlain(ctx, item.SessionID, m.unansweredToolMessage(ctx, item))
		})
}

// unansweredToolMessage projects the receipt's recorded outcome. An interrupted
// owner left no outcome; a settled refusal keeps only its code.
func (m *Recovery) unansweredToolMessage(ctx context.Context, item invocation.UnansweredReceipt) api.Message {
	rec := item.Receipt
	var toolResult *api.ToolResult
	if rec.Status == api.InvocationStatusInterrupted {
		content := "The host stopped while this tool was in flight."
		toolResult = guidance.ComposeToolResult(content, guidance.ToolResultFacts{
			Outcome: api.ToolResultOutcomeError,
			Codes:   []policycode.Code{policycode.ToolOwnerInterrupted},
		})
	} else {
		toolResult = settledRefusalResult(rec, m.storedCode(ctx, item.SessionID, rec.Failure))
	}
	toolResult.Tool = rec.Tool
	toolResult.ToolCallID = rec.ToolCallID
	toolResult.AssistantMessageID = item.AssistantMessageID
	toolResult.Invocation = &rec
	return api.Message{
		ID:         uuid.NewString(),
		Role:       api.MessageRoleTool,
		Content:    toolResult.Content,
		ToolResult: toolResult,
		CreatedAt:  time.Now().UTC(),
	}
}

// storedCode resolves a persisted receipt's failure code against the
// session's catalog, so a code only a pack or the project declares keeps its
// identity. A code a published build raised stays declared as retired, so an
// old receipt keeps its code. The receipt's status, not its code, decides the
// outcome.
func (m *Recovery) storedCode(ctx context.Context, sessionID string, failure *api.InvocationFailure) policycode.Code {
	if failure == nil {
		return policycode.Code{}
	}
	code, _ := m.codes.PolicyCode(ctx, sessionID, failure.Code)
	return code
}

func settledRefusalResult(rec api.InvocationReceipt, code policycode.Code) *api.ToolResult {
	outcome := api.ToolResultOutcomeError
	if rec.Status == api.InvocationStatusRejected {
		outcome = api.ToolResultOutcomeRejected
	}
	content := toolrejection.RenderRejectBlock(code, nil, nil, nil).Error()
	return guidance.ComposeToolResult(content, guidance.ToolResultFacts{Outcome: outcome, Codes: nonZeroCodes(code)})
}

func nonZeroCodes(code policycode.Code) []policycode.Code {
	if code.IsZero() {
		return nil
	}
	return []policycode.Code{code}
}
