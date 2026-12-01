package promptloop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

var errPortablePlanReady = errors.New("portable recovery plan screened")

type portableRecovery struct {
	planOutcome, actionOutcome *promptresult.RecoveryStageOutcome
	failure                    *failure.ProviderOutputTruncatedError
	target                     modelcall.RecoveryTarget
	instruction                api.Message
	plan                       *api.Message
}

func (st *promptLoopTurnState) portableRecovery() *portableRecovery {
	if st == nil {
		return nil
	}
	return st.output.portable
}

func portableTool(name string) bool { return name == "command" || name == "python" }

func (r *portableRecovery) feedback(ctx context.Context, l *modelTurn, sess *api.Session, stage string) (api.Message, bool) {
	observation := oar.PortableRecoveryObservation{ModelTier: r.failure.ModelTier, Tool: r.failure.ToolName, NoCallsReleased: r.failure.NoCallsReleased, Stage: stage}
	reject, blocked := l.Closeout.evaluateContentAnchor(ctx, sess, oar.AnchorContentOutput, oar.ContentObservation{PortableRecovery: &observation}, "", nil)
	if !blocked || reject == nil || reject.Code() != "PORTABLE_RECOVERY_"+strings.ToUpper(stage) {
		return api.Message{}, false
	}
	return newHostNudge(HostNudge{Content: reject.Body, SignalID: reject.Code()}, api.MessageKindHostNudge), true
}

func (l *turnNudges) offerPortableRecovery(ctx context.Context, sess *api.Session, st *promptLoopTurnState, fault *failure.ProviderOutputTruncatedError) (bool, error) {
	if st.output.truncatedRetries != 0 || ctx.Err() != nil || sess == nil || sess.Mode != api.SessionModeAgent || sess.IsWorkerChild() ||
		!fault.NoAutomaticRetry || !fault.NoCallsReleased || !fault.ToolCallTruncated || !portableTool(fault.ToolName) || !slices.Contains(st.offeredToolNames, fault.ToolName) ||
		fault.Artifact == "" || fault.ModelTier == "" || fault.Model == "" || fault.ProviderID == "" || fault.CallID == "" || st.turnID == "" || st.attemptID == "" || l.Projection == nil || l.Projection.Deps.ClaimPortableRecovery == nil {
		return false, nil
	}
	r := &portableRecovery{failure: fault, target: modelcall.RecoveryTarget{Provider: fault.ProviderID, Model: fault.Model, Artifact: fault.Artifact}}
	instruction, ok := r.feedback(ctx, l.Model, sess, "plan")
	if !ok {
		return false, nil
	}
	claimed, err := l.Projection.Deps.ClaimPortableRecovery(ctx, st.turnID, st.attemptID, fault.CallID)
	if err != nil || !claimed {
		return false, err
	}
	r.instruction = instruction
	st.output.portable = r
	st.output.truncatedRetries++
	return true, nil
}

// A recovery prompt has a fresh policy projection and history. Only its screened
// plan is carried to the action round, under model authorship.
func (r *portableRecovery) compose(req *modelcall.CompletionRequest) {
	limit := 64
	if r.plan != nil {
		limit = 1536
		req.Messages = append(req.Messages, *r.plan)
	}
	req.Messages = append(req.Messages, r.instruction)
	req.MaxTokens = modelcall.CapOutputTokens(limit, req.MaxTokens, r.failure.MaxTokens)
	req.RecoveryTarget = &r.target
}

func (r *portableRecovery) acceptsOffer(sess *api.Session, toolUse modelcall.ToolUse, offered []tools.ToolMeta) bool {
	return sess.Mode == api.SessionModeAgent && !sess.IsWorkerChild() && toolUse == modelcall.ToolUseAllowed &&
		slices.ContainsFunc(offered, func(t tools.ToolMeta) bool { return t.Name == r.failure.ToolName })
}

func (r *portableRecovery) acceptPlan(ctx context.Context, l *modelTurn, sess *api.Session, history []api.Message, c *modelcall.Completion) bool {
	if c == nil || c.FinishReason != "eos" || len(c.ToolCalls) != 0 || c.ProviderID != r.target.Provider || c.Model != r.target.Model {
		return false
	}
	body := strings.TrimSpace(c.Content)
	if !groundedRecoveryPlan(body, history) {
		return false
	}
	msg := api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Authority: api.ContentAuthorityNone, Visibility: api.MessageVisibilityInternal, Content: body, CreatedAt: time.Now().UTC()}
	if l.Projection.storageChanges(ctx, msg) {
		return false
	}
	instruction, ok := r.feedback(ctx, l, sess, "act")
	if !ok {
		return false
	}
	r.plan = &msg
	r.instruction = instruction
	return true
}

func (r *portableRecovery) acceptsAction(c *modelcall.Completion) bool {
	return c != nil && c.ProviderID == r.target.Provider && c.Model == r.target.Model && c.FinishReason == "eos" &&
		len(c.ToolCalls) == 1 && portableTool(c.ToolCalls[0].Name) && !c.ToolCalls[0].ArgsMalformed && !c.ToolCalls[0].ArgsTruncated
}

// recordTerminal preserves a provider stop separately from the host's decision
// to reject malformed, unscreened or irrelevant content.
func (r *portableRecovery) recordTerminal(callID string, c *modelcall.Completion, err error) {
	fact := &promptresult.RecoveryStageOutcome{CallID: callID}
	if c != nil {
		fact.FinishReason = c.FinishReason
		fact.CompletionTokens = c.Usage.CompletionTokens
	}
	var truncated *failure.ProviderOutputTruncatedError
	if errors.As(err, &truncated) {
		fact.FinishReason = truncated.FinishReason
		fact.CompletionTokens = truncated.CompletionTokens
	}
	if r.plan == nil {
		r.planOutcome = fact
	} else {
		r.actionOutcome = fact
	}
}

// The bracketed target must come from the current human request or a subsequent
// settled tool result. It bounds relevance without interpreting generated code.
func groundedRecoveryPlan(body string, history []api.Message) bool {
	line, check, ok := strings.Cut(body, "\nCheck: ")
	if !ok || strings.ContainsAny(line, "\r\n") || strings.ContainsAny(check, "\r\n") || len(strings.Fields(check)) < 3 {
		return false
	}
	line, ok = strings.CutPrefix(line, "Operation: [")
	if !ok {
		return false
	}
	target, operation, ok := strings.Cut(line, "] ")
	target = strings.ToLower(strings.TrimSpace(target))
	if !ok || len(target) < 2 || len(target) > 100 || len(strings.Fields(operation)) < 3 {
		return false
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID != "" && strings.Contains(strings.ToLower(msg.Content), target) {
			return true
		}
		if msg.Role == api.MessageRoleUser && (msg.Origin == "" || msg.Origin == api.MessageOriginUser) {
			return strings.Contains(strings.ToLower(msg.Content), target)
		}
	}
	return false
}
