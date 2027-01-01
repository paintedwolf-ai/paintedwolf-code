package execution

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

const sessionRecoveryPageSize = 256

// ClearContinuationHandoff revokes any host continuation handoff on sessionID's
// current turn head so a subsequent person stop survives restarts.
func (m *Recovery) ClearContinuationHandoff(ctx context.Context, sessionID string) error {
	if m == nil || m.turnStore == nil {
		return nil
	}
	return m.turnStore.ClearContinuationHandoff(ctx, sessionID)
}

// RecoverOrphanedTurns idles sessions left busy by process death. Still busy at
// boot means the engine went away under a live turn. A chat that cannot be
// repaired is reported and keeps no other from being recovered.
func (m *Recovery) RecoverOrphanedTurns(ctx context.Context) error {
	if m == nil || (m.sessionStore == nil) {
		return nil
	}
	outputsErr := m.transcript.RepairPendingOutputs(ctx)
	if _, fault := bootrecovery.SplitItems(outputsErr); fault != nil {
		return outputsErr
	}
	chats := bootrecovery.Items{Kind: "chat"}
	err := m.recoverOrphanedChats(ctx, &chats)
	return errors.Join(outputsErr, chats.Err(), err)
}

func (m *Recovery) recoverOrphanedChats(ctx context.Context, chats *bootrecovery.Items) error {
	recovering, err := m.turnStore.RecoverTurns(ctx)
	if err != nil {
		return err
	}
	for _, turn := range recovering {
		if err := chats.Settle(ctx, turn.SessionID, func(ctx context.Context) error {
			return m.transcript.WithdrawUnsettledDrafts(ctx, turn.SessionID)
		}); err != nil {
			return err
		}
	}
	if _, err := m.turnStore.SettleAbandonedTurnClocks(ctx); err != nil {
		return err
	}
	// A chat that stays busy is listed again, so only new ones go on.
	tried := map[string]bool{}
	for {
		sessionIDs, err := m.sessionStore.ListBusySessionIDs(ctx, sessionRecoveryPageSize)
		if err != nil {
			return err
		}
		before := len(tried)
		for _, sessionID := range sessionIDs {
			if tried[sessionID] {
				continue
			}
			tried[sessionID] = true
			if err := chats.Settle(ctx, sessionID, func(ctx context.Context) error { return m.idleLeftBusy(ctx, sessionID) }); err != nil {
				return err
			}
		}
		if len(sessionIDs) < sessionRecoveryPageSize || len(tried) == before {
			return nil
		}
	}
}

// RecoverOrphanedTurnsForSession repairs projections and fences one session after
// a panic. A chat left busy takes no prompt and the person cannot free it, so it
// becomes idle whichever repair fails.
func (m *Recovery) RecoverOrphanedTurnsForSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || (m.sessionStore == nil) || sessionID == "" {
		return nil
	}
	repairErr := m.transcript.RepairPendingOutputsForSession(ctx, sessionID)
	recovering, fenceErr := m.turnStore.RecoverTurnsForSession(ctx, sessionID)
	errs := []error{repairErr, fenceErr}
	if len(recovering) != 0 {
		errs = append(errs, m.transcript.WithdrawUnsettledDrafts(ctx, sessionID))
	}
	if m.finishAnswered != nil {
		errs = append(errs, m.finishAnswered(ctx, sessionID))
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) || err == nil && sess.Status != api.SessionStatusBusy {
		return errors.Join(append(errs, err)...)
	}
	return errors.Join(append(errs, err, m.idleLeftBusy(ctx, sessionID))...)
}

// idleLeftBusy ends the busy status of a session no turn holds any more, also
// when its drafts or its last turn cannot be read.
func (m *Recovery) idleLeftBusy(ctx context.Context, sessionID string) error {
	draftErr := m.transcript.WithdrawUnsettledDrafts(ctx, sessionID)
	if err := m.sessionStore.SetSessionStatus(ctx, sessionID, api.SessionStatusIdle); err != nil {
		return errors.Join(draftErr, err)
	}
	head, headErr := m.turnStore.LatestTurnHeadState(ctx, sessionID)
	disposition := api.SessionIdleDispositionInterrupted
	if headErr == nil && head.Status == store.TurnStatusComplete {
		disposition = api.SessionIdleDispositionCompleted
	}
	m.status.PublishIdle(ctx, sessionID, disposition)
	return errors.Join(draftErr, headErr)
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
	for {
		pending, err := list(ctx)
		if err != nil {
			return err
		}
		bySession := make(map[string][]api.Message)
		order := make([]string, 0)
		for _, item := range pending {
			if _, seen := bySession[item.SessionID]; !seen {
				order = append(order, item.SessionID)
			}
			message, err := m.unansweredToolMessage(ctx, item)
			if err != nil {
				return err
			}
			bySession[item.SessionID] = append(bySession[item.SessionID], message)
		}
		for _, sessionID := range order {
			if err := m.transcript.AppendPlain(ctx, sessionID, bySession[sessionID]...); err != nil {
				return err
			}
		}
		if len(pending) < sessionRecoveryPageSize {
			return nil
		}
	}
}

// unansweredToolMessage projects the receipt's recorded outcome. An interrupted
// owner left no outcome, but its programs may have saved changes; a settled
// refusal keeps only its code, and a completed call what its owner stored of it.
func (m *Recovery) unansweredToolMessage(ctx context.Context, item invocation.UnansweredReceipt) (api.Message, error) {
	rec := item.Receipt
	var toolResult *api.ToolResult
	var err error
	switch rec.Status {
	case api.InvocationStatusCompleted:
		toolResult, err = m.completedResult(ctx, item.SessionID, rec)
	case api.InvocationStatusInterrupted:
		toolResult, err = m.interruptedResult(ctx, item.SessionID, rec)
	case api.InvocationStatusRejected, api.InvocationStatusError:
		toolResult = settledRefusalResult(rec, m.storedCode(ctx, item.SessionID, rec.Failure))
	case api.InvocationStatusRunning:
		return api.Message{}, fmt.Errorf("receipt %s has not settled", rec.ID)
	default:
		return api.Message{}, fmt.Errorf("receipt %s has unknown status %q", rec.ID, rec.Status)
	}
	if err != nil {
		return api.Message{}, err
	}
	toolResult.Tool = rec.Tool
	toolResult.ToolCallID = rec.ToolCallID
	toolResult.AssistantMessageID = item.AssistantMessageID
	toolResult.Invocation = &rec
	toolResult.FilesChangedUnknown = changesUnknown(rec)
	return api.Message{
		ID:         uuid.NewString(),
		Role:       api.MessageRoleTool,
		Authority:  api.ContentAuthorityNone,
		TrustTier:  api.ContentTrustTierUntrusted,
		Content:    toolResult.Content,
		ToolResult: toolResult,
		CreatedAt:  time.Now().UTC(),
	}, nil
}

// changesUnknown reports whether a call without a stored result may have changed
// files: its kind of tool can, and it ran or nothing says that it did not.
func changesUnknown(rec api.InvocationReceipt) bool {
	switch rec.Lifecycle {
	case toolcontract.LifecycleReadOnly.String(), toolcontract.LifecycleDBTransaction.String(), toolcontract.LifecycleEphemeralControl.String():
		return false
	}
	return !rec.NotInvoked()
}

func (m *Recovery) interruptedResult(ctx context.Context, sessionID string, rec api.InvocationReceipt) (*api.ToolResult, error) {
	reject := &toolrejection.ToolReject{
		Code: policycode.ToolOwnerInterrupted,
		Data: invocation.InterruptedCallFacts(rec.Tool, rec.Invoked),
	}
	if m.calls != nil {
		changed, err := m.calls.InterruptedChanges(ctx, rec.Tool, sessionID, rec.ToolCallID)
		if err != nil {
			return nil, err
		}
		if changed != nil {
			maps.Copy(reject.Data, changed.Data)
			reject.Code = changed.Code
		}
	}
	return guidance.ComposeToolResult(toolrejection.RenderReject(reject, m.rejects).Error(), guidance.ToolResultFacts{
		Outcome: api.ToolResultOutcomeError,
		Codes:   []policycode.Code{reject.Code},
	}), nil
}

// completedResult returns the output of a completed call, or else says that the
// result is not stored and what the call did.
func (m *Recovery) completedResult(ctx context.Context, sessionID string, rec api.InvocationReceipt) (*api.ToolResult, error) {
	var call CompletedCall
	if m.calls != nil {
		var err error
		if call, err = m.calls.CompletedCall(ctx, sessionID, rec); err != nil {
			return nil, err
		}
	}
	content := call.Output
	if content == "" {
		var err error
		if content, err = guidance.RenderGuidance(ctx, "utility/call-result-missing", call.facts(rec)); err != nil {
			return nil, err
		}
	}
	return guidance.ComposeToolResult(content, guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted}), nil
}

func (c CompletedCall) facts(rec api.InvocationReceipt) map[string]any {
	shown, more := guidance.ShownNames(c.Changed)
	return map[string]any{
		"read_only": rec.Lifecycle == toolcontract.LifecycleReadOnly.String(),
		// An accepted report is kept in the result alone.
		"report_lost":  rec.Tool == toolcontract.ToolCompleteLeg,
		"worker":       c.Worker,
		"changed":      shown,
		"changed_more": more,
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
