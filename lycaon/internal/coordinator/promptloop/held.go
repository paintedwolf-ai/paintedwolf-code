package promptloop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// HeldCallRunner supervises a call that may outlive its foreground wait.
type HeldCallRunner interface {
	Run(ctx context.Context, spec heldcall.Spec, fn heldcall.Func) (heldcall.Outcome, error)
}

// heldToolCall is one detachable call, prepared and ready to run.
type heldToolCall struct {
	receipt    *api.InvocationReceipt
	contract   toolcontract.Contract
	argsDigest string
	// run executes the tool and finalizes its result under the given context.
	run func(ctx context.Context) toolInvocation
}

// runHeldToolCall runs a detachable call. A call that settles inside its
// budget returns exactly as an ordinary call does. One that does not returns a
// running result and a handle, and keeps running under the host's context.
func (l *toolBatch) runHeldToolCall(
	ctx context.Context,
	sess *api.Session,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	held heldToolCall,
) toolInvocation {
	// The supervised call writes settled before it finishes; the caller reads it
	// only after the call settles inside the budget.
	var settled toolInvocation
	var heldMu sync.Mutex
	var heldHandle string
	var asyncDone bool
	var asyncSettled toolInvocation

	viewName := recallOutputViewName(tc)
	targetHandle := recallOutputTargetHandle(tc)
	verifySaveAs, hasVerifySaveAs, _ := tools.SaveAsArg(tc.Args)
	if tc.Name != "verify" {
		hasVerifySaveAs = false
		verifySaveAs = ""
	}
	settleVerifySaveAs := func(runCtx context.Context, run toolInvocation) toolInvocation {
		if !hasVerifySaveAs || run.outcome != api.ToolResultOutcomeCompleted {
			return run
		}
		settleTC := toolCtx
		if held.receipt != nil && strings.TrimSpace(settleTC.Invocation.ID) == "" {
			settleTC.Invocation.ID = held.receipt.ID
		}
		if settledContent, settleErr := native.SettlePendingVerifySaveAs(context.WithoutCancel(runCtx), settleTC, verifySaveAs, run.content); settleErr == nil && settledContent != "" {
			run.content = settledContent
		}
		return run
	}
	completeDurableHeld := func(handle string, run toolInvocation) {
		if (viewName == "" && !hasVerifySaveAs) || l.Tools.Deps.InvocationOutcomes == nil || held.receipt == nil || handle == "" {
			return
		}
		tuple := invocation.OutcomeTuple{
			ReceiptID:          held.receipt.ID,
			SessionID:          sess.ID,
			ProjectID:          sess.ProjectID,
			AssistantMessageID: toolCtx.Invocation.MessageID,
			ToolCallID:         held.receipt.ToolCallID,
			ToolName:           held.receipt.Tool,
			ViewName:           viewName,
			ArgsDigest:         held.receipt.ArgsDigest,
			TargetHandle:       targetHandle,
		}
		rec := buildInvocationOutcomeRecord(tuple, run, handle, run.content)
		rec.HeldHandle = handle
		if err := l.Tools.Deps.InvocationOutcomes.CompleteHeldOutcome(context.WithoutCancel(ctx), rec, []byte(run.content)); err != nil {
			ownerFailureLog.Warn("complete durable held outcome failed", "receipt_id", held.receipt.ID, "handle", handle, "err", err)
		}
	}

	screened, _ := l.Projection.storageSafeMessage(ctx, api.Message{ToolCalls: []api.ToolCall{tc}})
	visible := messageview.RedactMessage(screened)
	title := strings.ReplaceAll(tc.Name, "_", " ")
	if detail := toolpresentation.Title(tc.Name, visible.ToolCalls[0].Args); detail != "" {
		title += " · " + detail
	}
	outcome, err := l.Tools.Deps.HeldCalls.Run(ctx, heldcall.Spec{
		DisplayTitle:  title,
		ProjectID:     sess.ProjectID,
		SessionID:     sess.ID,
		ToolCallID:    tc.ID,
		Tool:          tc.Name,
		ProtectedView: viewName,
		TargetHandle:  targetHandle,
		ArgsDigest:    held.argsDigest,
		Budget:        l.heldCallBudget(),
	}, func(runCtx context.Context) heldcall.Settled {
		run := settleVerifySaveAs(runCtx, held.run(runCtx))
		settled = run
		heldMu.Lock()
		asyncDone = true
		asyncSettled = run
		handle := heldHandle
		heldMu.Unlock()
		if handle != "" {
			completeDurableHeld(handle, run)
		}
		return heldSettled(tc.Name, run)
	})
	if err != nil {
		return l.refuseHeldCall(ctx, sess, tc, toolCtx, held, err)
	}
	if outcome.Settled != nil {
		return settled
	}
	// Detached past budget: mark pending (not final delivery), or complete immediately if it raced.
	if (viewName != "" || hasVerifySaveAs) && l.Tools.Deps.InvocationOutcomes != nil && held.receipt != nil && outcome.Handle != "" {
		tuple := invocation.OutcomeTuple{
			ReceiptID:          held.receipt.ID,
			SessionID:          sess.ID,
			ProjectID:          sess.ProjectID,
			AssistantMessageID: toolCtx.Invocation.MessageID,
			ToolCallID:         held.receipt.ToolCallID,
			ToolName:           held.receipt.Tool,
			ViewName:           viewName,
			ArgsDigest:         held.receipt.ArgsDigest,
			TargetHandle:       targetHandle,
		}
		if err := l.Tools.Deps.InvocationOutcomes.MarkHeldPending(context.WithoutCancel(ctx), tuple, outcome.Handle); err != nil {
			ownerFailureLog.Warn("mark durable held outcome pending failed", "receipt_id", held.receipt.ID, "handle", outcome.Handle, "err", err)
		}
		heldMu.Lock()
		heldHandle = outcome.Handle
		alreadyDone := asyncDone
		doneRun := asyncSettled
		heldMu.Unlock()
		if alreadyDone {
			completeDurableHeld(outcome.Handle, doneRun)
		}
	}
	return heldRunning(tc.Name, outcome, held)
}

func (l *toolBatch) heldCallBudget() time.Duration {
	if l.Tools.Deps.HeldCallBudget > 0 {
		return l.Tools.Deps.HeldCallBudget
	}
	return heldcall.DefaultBudget
}

func heldSettled(tool string, run toolInvocation) heldcall.Settled {
	return heldcall.Settled{Tool: tool, Content: run.content, Outcome: run.facts.Resolution(), Facts: run.facts}
}

// heldRunning is the result a call returns when it outlives its wait.
func heldRunning(tool string, outcome heldcall.Outcome, held heldToolCall) toolInvocation {
	encoded, err := literaljson.Marshal(heldcall.Result{
		Running: true, Handle: outcome.Handle, Tool: tool, WaitedMs: outcome.Waited.Milliseconds(),
	})
	if err != nil {
		return failedInvocation(err.Error(), toolCaptures{})
	}
	return toolInvocation{
		content:  string(encoded),
		facts:    guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted},
		invoked:  true,
		receipt:  held.receipt,
		contract: held.contract,
		captures: toolCaptures{
			ownerRef: outcome.Handle,
			process:  &api.ToolProcessHandle{Handle: outcome.Handle, Running: true},
		},
	}
}

// refuseHeldCall renders a duplicate or over-capacity call as a host refusal.
func (l *toolBatch) refuseHeldCall(
	ctx context.Context,
	sess *api.Session,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	held heldToolCall,
	err error,
) toolInvocation {
	var duplicate *heldcall.DuplicateError
	var capacity *heldcall.CapacityError
	var code string
	var data map[string]any
	switch {
	case errors.As(err, &duplicate):
		code, data = "HELD_CALL_DUPLICATE_RUNNING", map[string]any{"handle": duplicate.Handle}
	case errors.As(err, &capacity):
		code, data = "HELD_CALL_CAP_REACHED", map[string]any{
			"limit": capacity.Limit, "handles": capacity.Handles, "handles_text": strings.Join(capacity.Handles, ", "),
		}
	default:
		refused := failedInvocation(err.Error(), toolCaptures{})
		refused.receipt, refused.contract = held.receipt, held.contract
		return refused
	}
	refused := refusedInvocation(l.Tools.rejectToolOccurrence(ctx, sess, tc, toolCtx, code, data))
	refused.receipt, refused.contract = held.receipt, held.contract
	return refused
}
