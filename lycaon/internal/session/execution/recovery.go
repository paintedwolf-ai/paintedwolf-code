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
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/visual"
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
	var left bootrecovery.Items
	if err := left.Listed(m.transcript.RepairPendingOutputs(ctx)); err != nil {
		return errors.Join(err, left.Err())
	}
	recovering, err := m.turnStore.RecoverTurns(ctx)
	if err := left.Listed(err); err != nil {
		return errors.Join(err, left.Err())
	}
	for _, turn := range recovering {
		if err := left.Settled(ctx, bootrecovery.ItemChat, turn.SessionID, m.transcript.WithdrawUnsettledDrafts(ctx, turn.SessionID)); err != nil {
			return err
		}
	}
	if _, err := m.turnStore.SettleAbandonedTurnClocks(ctx); err != nil {
		if err := left.Listed(err); err != nil {
			return errors.Join(err, left.Err())
		}
	}
	// A chat that stays busy is tried once.
	tried := make(map[string]struct{})
	for {
		sessionIDs, err := m.sessionStore.ListBusySessionIDs(ctx, sessionRecoveryPageSize)
		if err != nil {
			return errors.Join(err, left.Err())
		}
		settled := 0
		for _, sessionID := range sessionIDs {
			if _, again := tried[sessionID]; again {
				continue
			}
			tried[sessionID] = struct{}{}
			settleErr := m.idleInterruptedSession(ctx, sessionID)
			if err := left.Settled(ctx, bootrecovery.ItemChat, sessionID, settleErr); err != nil {
				return err
			}
			if settleErr == nil {
				settled++
			}
		}
		if more, err := left.NextPage(sessionRecoveryPageSize, len(sessionIDs), settled); !more || err != nil {
			return errors.Join(err, left.Err())
		}
	}
}

func (m *Recovery) withdrawUnsettledDrafts(ctx context.Context, recovering []store.Turn) error {
	for _, turn := range recovering {
		if err := m.transcript.WithdrawUnsettledDrafts(ctx, turn.SessionID); err != nil {
			return err
		}
	}
	return nil
}

// RecoverOrphanedTurnsForSession repairs projections and fences one session after a panic.
func (m *Recovery) RecoverOrphanedTurnsForSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || (m.sessionStore == nil) || sessionID == "" {
		return nil
	}
	// Global repair visits only unacknowledged projections. Another chat's do not concern this one.
	var left bootrecovery.Items
	if err := left.Listed(m.transcript.RepairPendingOutputs(ctx)); err != nil {
		return err
	}
	if left.Has(bootrecovery.ItemChat, sessionID) {
		return left.Err()
	}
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
	return m.recoverUnansweredPages(ctx, func(ctx context.Context) ([]invocation.UnansweredReceipt, error) {
		return lister.ListSettledWithoutResultForSession(ctx, sessionID)
	})
}

func (m *Recovery) recoverUnansweredPages(ctx context.Context, list func(context.Context) ([]invocation.UnansweredReceipt, error)) error {
	var left bootrecovery.Items
	for {
		pending, err := list(ctx)
		if err := left.Listed(err); err != nil {
			return errors.Join(err, left.Err())
		}
		bySession := make(map[string][]api.Message)
		order := make([]string, 0)
		for _, item := range pending {
			if left.Has(bootrecovery.ItemChat, item.SessionID) {
				continue
			}
			msg, err := m.unansweredToolMessage(ctx, item)
			if err != nil {
				if err := left.Settled(ctx, bootrecovery.ItemChat, item.SessionID, err); err != nil {
					return err
				}
				continue
			}
			if _, seen := bySession[item.SessionID]; !seen {
				order = append(order, item.SessionID)
			}
			bySession[item.SessionID] = append(bySession[item.SessionID], msg)
		}
		settled := 0
		for _, sessionID := range order {
			if left.Has(bootrecovery.ItemChat, sessionID) {
				continue
			}
			appendErr := m.transcript.AppendPlain(ctx, sessionID, bySession[sessionID]...)
			if err := left.Settled(ctx, bootrecovery.ItemChat, sessionID, appendErr); err != nil {
				return err
			}
			if appendErr == nil {
				settled += len(bySession[sessionID])
			}
		}
		if more, err := left.NextPage(sessionRecoveryPageSize, len(pending), settled); !more || err != nil {
			return errors.Join(err, left.Err())
		}
	}
}

// unansweredToolMessage projects the receipt's recorded outcome. An interrupted
// owner left no outcome; a settled refusal keeps only its code. A picture the
// call stored comes back with it.
func (m *Recovery) unansweredToolMessage(ctx context.Context, item invocation.UnansweredReceipt) (api.Message, error) {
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
	if m.pictures != nil {
		content, err := visual.AttachStoredPicture(ctx, m.pictures, sessiontree.RootID(ctx, m.sessionStore, item.SessionID), item.SessionID, rec.StartedAt, toolResult)
		if err != nil {
			return api.Message{}, fmt.Errorf("find the picture of call %s: %w", rec.ToolCallID, err)
		}
		toolResult.Content = content
	}
	return api.Message{
		ID:         uuid.NewString(),
		Role:       api.MessageRoleTool,
		Content:    toolResult.Content,
		ToolResult: toolResult,
		CreatedAt:  time.Now().UTC(),
	}, nil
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
