package promptloop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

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
	actionBasis                *api.Message
	progressReceiptID          string
	progressStamp              string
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
	if !blocked || reject == nil || reject.Code().String() != "PORTABLE_RECOVERY_"+strings.ToUpper(stage) {
		return api.Message{}, false
	}
	return newHostNudge(HostNudge{Content: reject.Body, SignalID: reject.Code().String()}, api.MessageKindHostNudge), true
}

func (l *turnNudges) offerPortableRecovery(ctx context.Context, sess *api.Session, st *promptLoopTurnState, fault *failure.ProviderOutputTruncatedError) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if st.output.truncatedRetries != 0 || sess == nil || sess.Mode != api.SessionModeAgent || sess.IsWorkerChild() ||
		!fault.NoAutomaticRetry || !fault.NoCallsReleased || !fault.ToolCallTruncated || !portableTool(fault.ToolName) || !slices.Contains(st.offeredToolNames, fault.ToolName) ||
		fault.Artifact == "" || fault.ModelTier == "" || fault.Model == "" || fault.ProviderID == "" || fault.CallID == "" || st.turnID == "" || st.attemptID == "" || l.Projection == nil || l.Projection.Deps.ClaimPortableRecovery == nil || l.Projection.Deps.LinkPortableReplacement == nil {
		return false, nil
	}
	r := &portableRecovery{failure: fault, target: modelcall.RecoveryTarget{Provider: fault.ProviderID, Model: fault.Model, Artifact: fault.Artifact}}
	stage := "plan"
	if l.Context != nil && l.Context.Deps.ProgressSnapshot != nil {
		if basis, receipt, rows := settledProgressBasis(st.history, sess.ID, st.openingUserMessageID); basis != nil && !l.Projection.storageChanges(ctx, *basis) {
			live, err := l.Context.Deps.ProgressSnapshot(ctx, sess.ID)
			if err == nil && live.CommitStamp() != "" && live.MatchesRows(rows) {
				r.actionBasis, r.progressReceiptID, r.progressStamp, stage = basis, receipt, live.CommitStamp(), "act"
			}
		}
	}
	instruction, ok := r.feedback(ctx, l.Model, sess, stage)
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

// Preserve the origin of the screened model plan or committed progress evidence.
func (r *portableRecovery) messages(messages []api.Message) []api.Message {
	messages = slices.Clone(messages)
	if r.actionBasis != nil {
		messages = append(messages, *r.actionBasis)
	}
	return append(messages, r.instruction)
}

func (r *portableRecovery) configure(req *modelcall.CompletionRequest) {
	limit := 64
	if r.actionBasis != nil {
		limit = 1536
	}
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
	r.actionBasis = &msg
	r.instruction = instruction
	return true
}

func (r *portableRecovery) acceptsRawBatch(c *modelcall.Completion) bool {
	if c == nil {
		return false
	}
	if r.actionBasis == nil {
		return len(c.ToolCalls) == 0
	}
	return len(c.ToolCalls) == 1 && portableTool(c.ToolCalls[0].Name) && !c.ToolCalls[0].ArgsMalformed && !c.ToolCalls[0].ArgsTruncated
}

func (r *portableRecovery) acceptsAction(c *modelcall.Completion) bool {
	return c != nil && c.ProviderID == r.target.Provider && c.Model == r.target.Model && c.FinishReason == "eos" && r.acceptsRawBatch(c)
}

// recordTerminal preserves a provider stop separately from the host's decision
// to reject malformed, unscreened or irrelevant content.
func (r *portableRecovery) replacement(toolCallID string) *promptresult.PortableReplacement {
	return &promptresult.PortableReplacement{ProgressReceiptID: r.progressReceiptID, ProgressStamp: r.progressStamp, OriginalCallID: r.failure.CallID, Plan: r.planOutcome, Action: r.actionOutcome, ToolCallID: toolCallID}
}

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
	if r.actionBasis == nil {
		r.planOutcome = fact
	} else {
		r.actionOutcome = fact
	}
}

// Require a named resource or task phrase in the proposed operation. Tool prose
// is never evidence for a path; it must be a completed invocation's argument.
func groundedRecoveryPlan(body string, history []api.Message) bool {
	operation, check, ok := strings.Cut(body, "\n")
	if !ok || strings.ContainsAny(operation+check, "\r\n") {
		return false
	}
	check = strings.TrimSpace(strings.TrimPrefix(check, "Check:"))
	if len(strings.Fields(check)) < 3 || !slices.ContainsFunc(recoveryWords(strings.ToLower(check)), observableCheckWord) {
		return false
	}
	words := recoveryWords(strings.TrimPrefix(operation, "Operation:"))
	if len(words) < 3 {
		return false
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if provenRecoveryTarget(msg.ToolResult, words) {
			return true
		}
		if msg.Role == api.MessageRoleUser && (msg.Origin == "" || msg.Origin == api.MessageOriginUser) {
			return humanRecoveryTarget(msg.Content, words)
		}
	}
	return false
}

func observableCheckWord(word string) bool {
	switch word {
	case "check", "verify", "confirm", "compare", "inspect", "read", "run", "test", "assert", "observe", "display", "output", "stdout", "stderr", "status", "exit":
		return true
	}
	return false
}

func provenRecoveryTarget(result *api.ToolResult, operation []string) bool {
	if result == nil || result.Invocation == nil {
		return false
	}
	r := result.Invocation
	if r.ID == "" || !r.Invoked || r.Status != api.InvocationStatusCompleted || r.Failure != nil || r.ToolCallID == "" || r.ToolCallID != result.ToolCallID || r.Tool != result.Tool {
		return false
	}
	for _, key := range []string{"path", "script", "module"} {
		if value, ok := result.ToolArgs[key].(string); ok && slices.Contains(operation, value) {
			return true
		}
	}
	return false
}

func recoveryWords(text string) []string {
	raw := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune("/._-", r)
	})
	result := raw[:0]
	for _, field := range raw {
		if token := strings.TrimRight(field, "."); token != "" {
			result = append(result, token)
		}
	}
	return result
}

func humanRecoveryTarget(content string, operation []string) bool {
	human := recoveryWords(content)
	for i, word := range operation {
		if len(word) >= 3 && strings.ContainsAny(word, "/._-") && slices.Contains(human, word) {
			return true
		}
		if i+1 == len(operation) || len(word) < 3 || len(operation[i+1]) < 3 {
			continue
		}
		for j := 1; j < len(human); j++ {
			if word == human[j-1] && operation[i+1] == human[j] {
				return true
			}
		}
	}
	return false
}
