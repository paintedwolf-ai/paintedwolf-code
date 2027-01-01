package promptloop

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// toolInvocations invokes one tool call and turns its result or refusal into transcript rows.

var ownerFailureLog = observability.LazyComponent("tool_owner")

var ledgerUnwiredOnce sync.Once

// warnLedgerUnwired reports a missing recorder once without failing the call.
func warnLedgerUnwired() {
	ledgerUnwiredOnce.Do(func() {
		ownerFailureLog.Warn("invocation recorder not wired: tool calls settle with no ledger row")
	})
}

// toolCaptures holds per-invocation UI metadata.
type toolCaptures struct {
	programRefusal           *tools.ProgramRefusalVisibility
	programProgressPublished bool
	planItemCompleted        bool
	sourceContext            *api.SourceContext
	overlayPromotion         *api.OverlayPromotion
	ownerRef                 string
	fileEdits                []api.FileEditSnapshot
	fileEditsOmitted         int
	filesChanged             bool
	visual                   *tools.VisualCapture
	externalAccess           *api.ExternalAccess
	displaySubject           string
	skill                    *api.SkillActivation
	process                  *api.ToolProcessHandle
	verdict                  *api.VerdictOutcome
	commandProgram           *api.CommandProgramReceipt
	pythonReceiptID          string
	commandStarted           bool
	sourceDeliveries         []tools.SourceDeliveryTag
	shownEnds                []api.ShownEnd
	loss                     api.ResultLoss
	sourceRun                *tools.SourceRunCapture
	listener                 *api.LoopbackListenerFact
	cardFacts                []api.ActionFact
	dispatch                 *api.WorkerDispatch
	instruction              *api.WorkerInstructReceipt
	workerReport             *api.WorkerReportAcceptance
	completion               *api.ToolCompletion
	// retrievedFrom is the handler-observed retrieval host.
	retrievedFrom string
	mcpEvidence   *evidence.MCPContent
	// sourceReads is the project text the handler returned.
	sourceReads []agentpresence.Read
}

// toolResultProjection keeps result facts separate from display text.
type toolResultProjection struct {
	reject  *toolrejection.ToolReject
	content string
	facts   guidance.ToolResultFacts
	// limit records how session output limits cut what the model receives.
	limit agentpresence.OutputLimit
}

func (p toolResultProjection) withCode(code policycode.Code) toolResultProjection {
	p.facts = p.facts.WithCode(code)
	return p
}

// toolInvocation holds one settled call and its side outputs.
// invoked records that the action ran; invokedUnknown that the host cannot tell.
type toolInvocation struct {
	content        string
	facts          guidance.ToolResultFacts
	reject         *guidance.Refusal
	invoked        bool
	invokedUnknown bool
	// interruption holds the policy facts of a call that was cut off, nil for any other.
	interruption map[string]any
	// hostAnswered marks a result produced before the subsystem owner ran.
	hostAnswered     bool
	receipt          *api.InvocationReceipt
	contract         toolcontract.Contract
	captures         toolCaptures
	failure          *api.InvocationFailure
	sourceRevision   string
	sourceRootDigest string
}

// [OAR-OPS-6] Parallel captures cannot deliver content withheld by policy.
func (t *toolInvocation) replaceContent(content string) {
	t.content = content
	t.facts.HostNote = ""
	t.facts.ContentReplaced = true
	t.captures = toolCaptures{filesChanged: t.captures.filesChanged}
	for i := range t.facts.Feedback {
		t.facts.Feedback[i].Details = nil
	}
	if t.failure != nil {
		t.failure.Details = nil
	}
}

func (t toolInvocation) succeeded() bool { return t.facts.Succeeded() }

// refusedBy replaces this result with a host refusal of it.
func (t toolInvocation) refusedBy(reject *guidance.Refusal) toolInvocation {
	if reject == nil {
		return t
	}
	t.content = reject.Body
	t.captures.mcpEvidence = nil
	t.captures.loss = api.ResultWithheld
	t.facts.HostNote = ""
	// The final refusal selects the card; earlier observations remain attached.
	t.facts = reject.Facts.Merge(t.facts)
	t.reject = reject
	return t
}

// asReject returns the settled refusal body and facts.
func (t toolInvocation) asReject() *guidance.Refusal {
	out := &guidance.Refusal{Body: t.content, Facts: t.facts}
	if t.reject != nil {
		out.Copy = t.reject.Copy
	}
	return out
}

// failedInvocation is a call the registry ran and that errored.
func failedInvocation(content string, captures toolCaptures) toolInvocation {
	return toolInvocation{
		content:  content,
		facts:    guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError},
		captures: captures,
	}
}

// ownerFailureFromError records a subsystem owner's failure and returns the
// code it raised.
func ownerFailureFromError(err error, tool string, contract toolcontract.Contract, captures toolCaptures) (*api.InvocationFailure, policycode.Code) {
	ownerRef := invocationFailureOwner(contract, captures)
	if reject := toolrejection.AsToolReject(err); reject != nil {
		reject = toolrejection.CompleteFailureMetadata(reject, tool, ownerRef)
		return &api.InvocationFailure{
			Code: reject.Code.String(), Class: reject.FailureClass,
			Retryable: reject.Retryable, OwnerRef: reject.OwnerRef, Details: reject.Data,
		}, reject.Code
	}
	// Log unstructured subsystem-owner errors.
	ownerFailureLog.Warn("tool subsystem owner failed without a structured reject",
		"tool", tool, "owner_ref", ownerRef, "error", err)
	return &api.InvocationFailure{
		Code: policycode.ToolOwnerFailed.String(), Class: "owner_error", Retryable: false, OwnerRef: ownerRef,
		Details: map[string]any{"reason": err.Error()},
	}, policycode.ToolOwnerFailed
}

// statedOrOwnerFailure supplies ToolOwnerFailedCode when the subsystem owner stated none.
func statedOrOwnerFailure(facts guidance.ToolResultFacts, contract toolcontract.Contract, captures toolCaptures) *api.InvocationFailure {
	ownerRef := invocationFailureOwner(contract, captures)
	if code := facts.PrimaryCode(); !code.IsZero() {
		feedback := facts.FeedbackFor(code)
		return &api.InvocationFailure{
			Code: code.String(), Class: "host_rejection", Retryable: true, OwnerRef: ownerRef, Details: feedback.Details,
		}
	}
	return &api.InvocationFailure{
		Code: policycode.ToolOwnerFailed.String(), Class: "owner_error", Retryable: false, OwnerRef: ownerRef,
	}
}

func rejectionFailure(code, class, ownerRef string, details ...map[string]any) *api.InvocationFailure {
	code = strings.TrimSpace(code)
	var data map[string]any
	if len(details) > 0 {
		data = details[0]
	}
	retryable := false
	if outcome, ok := isolation.Lookup(code); ok {
		class, retryable = api.FailureClassIsolationRejection, outcome.Retryable()
	}
	return &api.InvocationFailure{
		Code: code, Class: class, Retryable: retryable, OwnerRef: strings.TrimSpace(ownerRef), Details: data,
	}
}

func invocationFailureOwner(contract toolcontract.Contract, captures toolCaptures) string {
	if ownerRef := strings.TrimSpace(captures.ownerRef); ownerRef != "" {
		return ownerRef
	}
	return strings.TrimSpace(contract.Owner)
}

// interruptedInvocation answers a call that was cut off. A nil ran means that
// the host cannot tell how much of it ran.
func (l *toolInvocations) interruptedInvocation(run completedToolRun, captures toolCaptures, ran *bool) toolInvocation {
	code := policycode.ToolOwnerInterrupted
	details := invocation.InterruptedCallFacts(run.call.Name, ran)
	if refusal, ok := guidance.RefusalFromError(run.runErr); ok {
		maps.Copy(details, refusal.Facts.FeedbackFor(code).Details)
	} else if reject := toolrejection.AsToolReject(run.runErr); reject != nil {
		maps.Copy(details, reject.Data)
	} else if !errors.Is(run.runErr, context.Canceled) {
		ownerFailureLog.Warn("tool failed as its turn ended", "tool", run.call.Name, "error", run.runErr)
	}
	content := l.toolReject(code, details).Body
	if output := strings.TrimSpace(run.output); output != "" {
		content = output + "\n" + content
	}
	out := failedInvocation(content, captures)
	out.receipt, out.contract = run.receipt, run.contract
	out.noteInterruption(ran, details)
	out.failure = out.interruptedFailure()
	out.facts = out.facts.WithFeedback(code, details, nil)
	return out
}

// refusedInvocation carries structured refusal facts.
func refusedInvocation(reject *guidance.Refusal) toolInvocation {
	return toolInvocation{content: reject.Body, facts: reject.Facts, reject: reject}
}

type completedToolRun struct {
	responseID   string
	sessionID    string
	call         api.ToolCall
	toolCtx      tools.ToolContext
	receipt      *api.InvocationReceipt
	contract     toolcontract.Contract
	output       string
	runErr       error
	startedAt    time.Time
	doomPreCount int
}

func (l *toolInvocations) executeToolCall(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	userPrompt string,
	history []api.Message,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	taskAllowlist []string,
	doomPreCount int,
	assistantMessageID string,
	_ api.CoordinatorRunContext,
) toolInvocation {
	ctx = toolreach.WithRequest(ctx, tools.TurnReach(toolCtx))
	// A non-nil roster constrains task spawning.
	if taskAllowlist != nil {
		ctx = toolpolicy.WithTaskSpawnAllowlist(ctx, taskAllowlist)
	}
	ctx = curationctx.WithTaskHint(ctx, userPrompt)
	ctx = curationctx.WithSession(ctx, curationctx.Session{
		SessionID:       sessionID,
		ProjectID:       sess.ProjectID,
		OwnerPersonID:   sess.OwnerPersonID,
		Posture:         string(sess.Posture),
		Mode:            string(sess.Mode),
		Surface:         toolCtx.Turn.TurnSurfaceID,
		Agent:           toolCtx.Identity.Agent,
		ParentSessionID: toolCtx.Identity.ParentSessionID,
		ToolCallID:      tc.ID,
		ProjectDir:      toolCtx.ActiveRootPath(),
	})
	toolCtx.Effects.Out = &tools.ToolInvocationOut{}
	toolCtx.Effects.ArgsTruncated = tc.ArgsTruncated
	toolCtx.Effects.ArgsMalformed = tc.ArgsMalformed
	toolCtx.Identity.ToolCallID = tc.ID
	if turnDenial := turnDenialCode(sess, &toolCtx, tc.Name); !turnDenial.IsZero() {
		return refusedInvocation(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, turnDenial, nil))
	}
	if l.Context.Deps.Tools == nil {
		out := failedInvocation("", toolCaptures{})
		out.facts = out.facts.WithCode(policycode.ToolOwnerFailed)
		return out
	}
	def, ok := l.Context.Deps.Tools.Definition(tc.Name)
	if !ok {
		return refusedInvocation(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, policycode.ToolOwnerFailed, nil))
	}
	if bindingDenial := toolCtx.Turn.BindingDenial(def.Meta); !bindingDenial.IsZero() {
		return refusedInvocation(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, bindingDenial, nil))
	}
	argsDigest, err := invocation.ToolArgsDigest(tc.Name, tc.Args)
	if err != nil {
		return toolInvocation{content: err.Error(), facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithCode(policycode.ToolOwnerFailed)}
	}
	// Open the ledger row before any pre-invoke outcome.
	var receipt *api.InvocationReceipt
	if l.Deps.Invocations == nil {
		warnLedgerUnwired()
	} else {
		receipt, err = l.Deps.Invocations.Begin(ctx, invocation.Start{
			ProjectID: sess.ProjectID, SessionID: sessionID,
			AssistantMessageID: assistantMessageID, ToolCallID: tc.ID,
			ToolName: tc.Name, Args: tc.Args, Contract: def.Contract,
		})
		if err != nil {
			return toolInvocation{content: err.Error(), facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithCode(policycode.ToolOwnerFailed)}
		}
	}
	schema := def.Meta.ArgsSchema
	if offered, ok := toolCtx.Turn.TurnOfferedToolSchemas[tc.Name]; ok {
		schema = offered
	}
	if reject := tools.ValidateCallArguments(tc.Name, tc.Args, schema, toolCtx); reject != nil {
		return l.refuseToolReject(ctx, sess, tc, toolCtx, reject, receipt, def.Contract)
	}
	if l.Deps.BeforeToolRun != nil {
		if out, skip, err := l.Deps.BeforeToolRun(ctx, sess, history, tc.Name, tc.Args); err != nil {
			if toolrejection.CallInterrupted(ctx, err) {
				return l.interruptedInvocation(completedToolRun{call: tc, receipt: receipt, contract: def.Contract, runErr: err}, toolCaptures{}, new(false))
			}
			// A hook's unrendered rejection takes the same curation as argument checks.
			if _, rendered := guidance.RefusalFromError(err); !rendered {
				if reject := toolrejection.AsToolReject(err); reject != nil {
					return l.refuseToolReject(ctx, sess, tc, toolCtx, reject, receipt, def.Contract)
				}
			}
			refused := refusedInvocation(rejectForCallError(err))
			refused.receipt, refused.contract = receipt, def.Contract
			return refused
		} else if skip {
			// The hook answered before the subsystem owner ran.
			return toolInvocation{
				content: out, receipt: receipt, contract: def.Contract, hostAnswered: true,
			}
		}
	}
	toolCtx.Invocation = tools.RecordedInvocation(
		receipt, l.Deps.Invocations,
		sess.ProjectID, sessionID, assistantMessageID, tc.ID, tc.Name, argsDigest, def.Contract,
	)
	activity := l.Projection.beginActivity(ctx, sess, sessionID, api.ActivityKindRunningTool, tc.Name, tc.ID)
	defer activity.finish()
	toolCtx.Effects.ReportProgress = activity.report
	if presence := l.Deps.AgentPresence; presence != nil {
		call := agentpresence.Call{SessionID: sessionID, ToolCallID: tc.ID, Tool: tc.Name}
		toolCtx.Effects.Presence = callPresence{ctx: ctx, tracker: presence, call: call}
		defer presence.CallEnded(ctx, call)
	}
	start := time.Now()
	output, runErr := l.Context.Deps.Tools.Run(ctx, tc.Name, tc.Args, toolCtx)
	return l.finalizeToolRun(ctx, sess, completedToolRun{
		sessionID: sessionID, responseID: assistantMessageID, call: tc, toolCtx: toolCtx,
		receipt: receipt, contract: def.Contract, output: output, runErr: runErr,
		startedAt: start, doomPreCount: doomPreCount,
	})
}

func (l *toolInvocations) finalizeToolRun(ctx context.Context, sess *api.Session, run completedToolRun) (result toolInvocation) {
	ownerInvoked := run.toolCtx.Effects.Out != nil && run.toolCtx.Effects.Out.OwnerInvoked
	captures := toolCapturesFrom(run.toolCtx.Effects.Out)
	if out := run.toolCtx.Effects.Out; run.runErr == nil && out != nil && out.CommandDeliveryReject != nil {
		reject := out.CommandDeliveryReject
		run.runErr = l.toolReject(reject.Code, reject.Data).WithCause(reject)
	}
	toolContent := run.output
	defer func() {
		if program := captures.commandProgram; program != nil && program.State == api.CommandProgramStateInterrupted && result.interruption == nil {
			ran := invocation.InterruptedRun(ctx, l.Deps.Invocations, run.receipt, true)
			result.noteInterruption(ran, invocation.InterruptedCallFacts(run.call.Name, ran))
		}
		if run.toolCtx.Effects.Out != nil {
			result.facts = result.facts.Merge(run.toolCtx.Effects.Out.Facts)
		}
		if program := captures.commandProgram; program != nil && program.State == api.CommandProgramStateCompleted && program.StatusCode != nil {
			result.facts.CommandExitedZero = *program.StatusCode == 0
		}
		// Every returned result, including failures, crosses policy before logging or delivery.
		if ownerInvoked || run.runErr == nil {
			if l.Deps.EnrichToolOutput != nil {
				content, facts := l.Deps.EnrichToolOutput(ctx, sess, run.call.Name, run.call.Args,
					result.content, result.facts, captures.completion, run.doomPreCount+1)
				if content != result.content {
					result.captures.mcpEvidence = nil
				}
				result.content, result.facts = content, facts
			}
			if result.facts.ContentReplaced {
				result.replaceContent(result.content)
			}
			if run.runErr == nil && result.facts.Succeeded() {
				renewsRepetition := run.advancesRepetitionContext() || strings.EqualFold(strings.TrimSpace(run.call.Name), toolcontract.ToolTerminalSend)
				_ = l.Nudges.recordDoomLoopAttempt(ctx, run.sessionID, run.responseID, run.call.Name, run.call.Args, nil, renewsRepetition)
			}
		}
		if result.interruption != nil && (result.reject != nil || result.facts.ContentReplaced || result.facts.Resolution() == api.ToolResultOutcomeRejected) {
			result = l.interruptedWithoutOutput(result)
		}
		observability.LogToolInvocation(observability.ToolInvocationCapture{
			SessionID: run.sessionID, Tool: run.call.Name, Profile: run.toolCtx.Identity.Agent,
			Duration: time.Since(run.startedAt), Output: result.content, Succeeded: result.facts.Succeeded(),
		})
	}()
	if toolrejection.CallInterrupted(ctx, run.runErr) {
		ran := invocation.InterruptedRun(ctx, l.Deps.Invocations, run.receipt, ownerInvoked)
		return l.interruptedInvocation(run, captures, ran)
	}
	if run.runErr != nil {
		content := run.runErr.Error()
		if trimmed := strings.TrimSpace(run.output); trimmed != "" {
			content = trimmed + "\n" + content
			if l.Deps.AfterToolRun != nil && tooloutput.IsOverlayPromoteTool(run.call.Name) {
				content = l.Deps.AfterToolRun(ctx, sess, run.call.Name, run.call.Args, content, false, run.toolCtx.Effects.Out)
			}
		}
		// Typed refusals retain their structured facts.
		if reject, ok := guidance.RefusalFromError(run.runErr); ok {
			out := refusedInvocation(reject)
			out.content = content
			out.invoked = ownerInvoked
			out.captures = captures
			out.receipt, out.contract = run.receipt, run.contract
			if typed := toolrejection.AsToolReject(run.runErr); typed != nil {
				out.invoked = ownerInvoked && !typed.BeforeEffect
				out.failure, _ = ownerFailureFromError(run.runErr, run.call.Name, run.contract, captures)
				out.failure.Code = reject.Code().String()
			} else {
				out.failure = rejectionFailure(reject.Code().String(), "policy_rejection", invocationFailureOwner(run.contract, captures), reject.Facts.FeedbackFor(reject.Code()).Details)
			}
			return out
		}
		out := failedInvocation(content, captures)
		out.invoked = ownerInvoked
		out.receipt, out.contract = run.receipt, run.contract
		var code policycode.Code
		out.failure, code = ownerFailureFromError(run.runErr, run.call.Name, run.contract, captures)
		out.facts = out.facts.WithFeedback(code, out.failure.Details, nil)
		return out
	}
	if l.Deps.AfterToolRun != nil {
		toolContent = l.Deps.AfterToolRun(ctx, sess, run.call.Name, run.call.Args, toolContent, true, run.toolCtx.Effects.Out)
	}
	// Record search outcomes before enrichment changes structured output.
	l.Nudges.recordSearchOutcome(ctx, run.sessionID, run.call.Name, run.call.Args, run.output)
	return toolInvocation{
		content:  toolContent,
		invoked:  ownerInvoked,
		receipt:  run.receipt,
		contract: run.contract,
		captures: captures,
	}
}

func toolCapturesFrom(out *tools.ToolInvocationOut) toolCaptures {
	if out == nil {
		return toolCaptures{}
	}
	return toolCaptures{
		programRefusal:           out.ProgramRefusal,
		programProgressPublished: out.ProgramProgressPublished(),
		planItemCompleted:        out.PlanItemCompleted(),
		workerReport:             out.WorkerReport,
		displaySubject:           out.DisplaySubject,
		overlayPromotion:         out.OverlayPromotion,
		sourceContext:            out.SourceContext,
		ownerRef:                 out.OwnerRef, fileEdits: out.FileEdits, fileEditsOmitted: out.FileEditsOmitted, filesChanged: out.FilesChanged(), visual: out.Visual,
		externalAccess: out.ExternalAccess,
		skill:          out.Skill, process: out.Process, verdict: out.Verdict,
		commandProgram: out.CommandProgram, pythonReceiptID: out.PythonReceiptID, commandStarted: out.CommandStarted,
		sourceDeliveries: append([]tools.SourceDeliveryTag(nil), out.SourceDeliveries...),
		shownEnds:        append([]api.ShownEnd(nil), out.ShownEnds...),
		sourceRun:        out.SourceRun, dispatch: out.Dispatch, instruction: out.Instruction, completion: out.Completion,
		listener:      out.Listener,
		cardFacts:     append([]api.ActionFact(nil), out.CardFacts...),
		retrievedFrom: out.Retrieval.Source,
		mcpEvidence:   out.Retrieval.MCP,
		sourceReads:   out.SourceReads,
	}
}

func (l *toolInvocations) settleInvocation(
	ctx context.Context,
	run toolInvocation,
	status api.InvocationStatus,
	evidenceKind, evidenceRef, ownerRef string,
) (toolInvocation, error) {
	if run.receipt == nil || l.Deps.Invocations == nil {
		return run, nil
	}
	receipt, err := l.Deps.Invocations.Settle(context.WithoutCancel(ctx), run.receipt.ID, invocation.Settlement{
		Status: status, Invoked: run.invoked, InvokedUnknown: run.invokedUnknown, EvidenceKind: evidenceKind,
		EvidenceRef: evidenceRef, OwnerRef: ownerRef, Failure: run.failure,
		Isolation:      invocationIsolationOf(run),
		SourceRevision: run.sourceRevision, SourceRootDigest: run.sourceRootDigest,
		SourceVerdict: sourceVerdictOf(run.captures.sourceRun),
	})
	if err != nil {
		return run, err
	}
	run.receipt = receipt
	return run, nil
}

func invocationIsolationOf(run toolInvocation) *api.InvocationIsolation {
	return invocation.SettlementIsolation(run.failure, run.facts.Codes)
}

// recordSourceRunEvidence appends the subsystem owner's run to session evidence.
func (l *toolInvocations) recordSourceRunEvidence(
	ctx context.Context,
	sessionID string,
	sess *api.Session,
	tool string,
	run toolInvocation,
) {
	if l.Deps.RecordSourceRunEvidence == nil || run.captures.sourceRun == nil || !run.succeeded() {
		return
	}
	l.Deps.RecordSourceRunEvidence(context.WithoutCancel(ctx), sessionID, sess, tool, *run.captures.sourceRun)
}

// sourceVerdictOf reads the subsystem owner's verdict.
func sourceVerdictOf(run *tools.SourceRunCapture) string {
	if run == nil {
		return ""
	}
	return strings.TrimSpace(run.Verdict)
}

func invocationOwnerRef(explicit string, result *api.ToolResult) string {
	if ref := strings.TrimSpace(explicit); ref != "" {
		return ref
	}
	if result == nil {
		return ""
	}
	if result.Dispatch != nil {
		for _, ref := range []string{result.Dispatch.WorkerID, result.Dispatch.ChildSessionID} {
			if strings.TrimSpace(ref) != "" {
				return strings.TrimSpace(ref)
			}
		}
	}
	if result.Process != nil {
		return strings.TrimSpace(result.Process.Handle)
	}
	if result.Visual != nil {
		return strings.TrimSpace(result.Visual.ID)
	}
	return ""
}

// refuseToolReject curates a typed rejection raised before the tool owner runs.
func (l *toolInvocations) refuseToolReject(
	ctx context.Context,
	sess *api.Session,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	reject *toolrejection.ToolReject,
	receipt *api.InvocationReceipt,
	contract toolcontract.Contract,
) toolInvocation {
	refused := refusedInvocation(l.curateToolRejectOccurrence(ctx, sess, tc, toolCtx, reject))
	refused.receipt, refused.contract = receipt, contract
	if typed := toolrejection.AsToolReject(refused.reject); typed != nil && typed.FailureClass != "" {
		refused.failure = rejectionFailure(refused.reject.Code().String(), typed.FailureClass, invocationFailureOwner(contract, toolCaptures{}), refused.facts.FeedbackFor(refused.reject.Code()).Details)
	}
	return refused
}
