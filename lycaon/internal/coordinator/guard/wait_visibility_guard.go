package guard

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// waitHandleSampleSize bounds the handles a refused wait names.
const waitHandleSampleSize = 6

// ParksOnHostCondition reports whether a call waits for something of the host,
// which leaves the user with what was last published.
func ParksOnHostCondition(ctx context.Context, tool string, args map[string]any) bool {
	return parks(tool, args, func(program string) bool { return commandmode.ParksOnHostCondition(ctx, program) })
}

// MayParkOnHostCondition counts also a wait whose form only the run decides.
func MayParkOnHostCondition(ctx context.Context, tool string, args map[string]any) bool {
	return parks(tool, args, func(program string) bool { return commandmode.MayParkOnHostCondition(ctx, program) })
}

func parks(tool string, args map[string]any, program func(string) bool) bool {
	if tool != toolcontract.ToolCommand {
		return tool == toolcontract.ToolWait
	}
	text, _ := args["command"].(string)
	return program(text)
}

// WaitVisibility is the publication debt durable history holds in the current
// intent window. Any later note settles earlier unpublished text: it is a new
// progress update, and the model need not repeat every earlier deduction.
type WaitVisibility struct {
	// Unpublished is text on a carrier with no later note.
	Unpublished bool
	// RefusedWaits counts refused waits since the latest note.
	RefusedWaits int
	// CitationAttempted describes the latest unpublished text.
	CitationAttempted bool
	// FallbackSettled means a wait already went ahead past this debt. Only newer
	// unpublished text is new debt; an empty step does not reopen it.
	FallbackSettled bool
}

// Exhausted reports that refusing another wait would only repeat the refusal.
func (v WaitVisibility) Exhausted() bool {
	return v.Unpublished && v.RefusedWaits >= limits.DefaultWaitVisibilityRepairs
}

// NeedsFallback reports exhausted debt the host has not yet settled for a wait.
func (v WaitVisibility) NeedsFallback() bool { return v.Exhausted() && !v.FallbackSettled }

// Pending reports debt the wait guard still enforces.
func (v WaitVisibility) Pending() bool { return v.Unpublished && !v.Exhausted() }

// DeriveWaitVisibility reads carrier and note rows. A crash between the two
// leaves the text unpublished, which is true: the user did not receive it.
func DeriveWaitVisibility(ctx context.Context, history []api.Message) WaitVisibility {
	var out WaitVisibility
	calls := map[string]api.ToolCall{}
	for _, msg := range history[api.UserIntentBoundary(history):] {
		switch {
		case api.IsAgentNoteMessage(msg):
			out = WaitVisibility{}
		case msg.Role == api.MessageRoleAssistant:
			if len(msg.ToolCalls) == 0 || !api.IsPromptHistoryMessage(msg) {
				continue
			}
			for _, call := range msg.ToolCalls {
				calls[call.ID] = call
			}
			text := hostmarker.StripParrotedTransportMarkers(msg.Content)
			if guidance.MidTurnTextHasSpeech(text) {
				out.Unpublished = true
				out.CitationAttempted = guidance.MidTurnTextAttemptsCitation(text)
				out.FallbackSettled = false
			}
		case msg.Role == api.MessageRoleTool && msg.ToolResult != nil:
			if refusedForVisibility(msg) {
				out.RefusedWaits++
			} else if out.NeedsFallback() && MayParkOnHostCondition(ctx, msg.ToolResult.Tool, calls[msg.ToolResult.ToolCallID].Args) {
				out.FallbackSettled = true
			}
		}
	}
	return out
}

func refusedForVisibility(msg api.Message) bool {
	for _, code := range msg.ToolResult.Codes {
		if code == policycode.WaitHiddenText.String() {
			return true
		}
	}
	return false
}

// ObserveWaitVisibility publishes the facts WAIT_HIDDEN_TEXT reads. The current
// response's note commits before any tool runs, so it already counts here.
func ObserveWaitVisibility(ctx context.Context, sess *api.Session, history []api.Message, tool string, args map[string]any, publishes bool, gc *oar.GuardContext) {
	if gc == nil || sess == nil || sess.IsWorkerChild() || !publishes {
		return
	}
	visibility := DeriveWaitVisibility(ctx, history)
	if visibility.Pending() && ParksOnHostCondition(ctx, tool, args) {
		holdWait(gc, visibility, history, tool)
	}
}

// HoldsReachedWait reports whether a wait that a running command comes to, whose
// form its text did not show, has to stay back. A command whose call has returned
// keeps nobody waiting, so it goes on.
func HoldsReachedWait(ctx context.Context, history []api.Message, callID string) bool {
	returned := slices.ContainsFunc(history, func(msg api.Message) bool {
		return msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID
	})
	return !returned && DeriveWaitVisibility(ctx, history).Pending()
}

// ObserveReachedWait publishes the facts WAIT_HIDDEN_TEXT reads for such a wait.
func ObserveReachedWait(ctx context.Context, history []api.Message, gc *oar.GuardContext) {
	gc.Session.WaitReached = true
	holdWait(gc, DeriveWaitVisibility(ctx, history), history, toolcontract.ToolCommand)
}

func holdWait(gc *oar.GuardContext, visibility WaitVisibility, history []api.Message, tool string) {
	gc.Invocation.Tool = tool
	gc.Session.UnpublishedToolTextPending = true
	gc.Session.ParksOnHostCondition = true
	gc.Session.MidTurnCitationAttempted = visibility.CitationAttempted
	gc.Session.MidTurnCitationsRequired = !visibility.CitationAttempted
	handles := guidance.IntentWindowHandles(history, waitHandleSampleSize)
	gc.Session.MidTurnDispatchObserved = slices.ContainsFunc(handles, func(handle string) bool {
		kind, _ := evidence.ParseHandleOrdinal(handle)
		return kind == evidence.KindTask
	})
	gc.PutRejectData(policycode.WaitHiddenText.String(), map[string]any{
		"observed_handles_sample": strings.Join(handles, ", "),
	})
}
