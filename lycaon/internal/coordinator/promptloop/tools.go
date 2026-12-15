package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/observability"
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
	sourceRun                *tools.SourceRunCapture
	listener                 *api.LoopbackListenerFact
	cardFacts                []api.ActionFact
	dispatch                 *api.WorkerDispatch
	workerReport             *api.WorkerReportAcceptance
	completion               *api.ToolCompletion
	// retrievedFrom is the handler-observed retrieval host.
	retrievedFrom string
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
	spill *spillHintBinding
}

func (p toolResultProjection) withCode(code string) toolResultProjection {
	p.facts = p.facts.WithCode(code)
	return p
}

// toolInvocation holds one settled call and its side outputs.
// invoked records whether the action started.
type toolInvocation struct {
	content string
	facts   guidance.ToolResultFacts
	reject  *guidance.Refusal
	invoked bool
	// hostAnswered marks a result produced before the subsystem owner ran.
	hostAnswered     bool
	receipt          *api.InvocationReceipt
	contract         toolcontract.Contract
	captures         toolCaptures
	failure          *api.InvocationFailure
	sourceRevision   string
	sourceRootDigest string
	preTrimContent   string
	replayed         bool
	releaseInflight  func(*invocation.LoadedOutcome, *api.InvocationReceipt, error)
}

// [OAR-OPS-6] Parallel captures cannot deliver content withheld by policy.
func (t *toolInvocation) replaceContent(content string) {
	t.content = content
	t.facts.ContentReplaced = true
	t.captures = toolCaptures{}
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

func ownerFailureFromError(err error, tool string, contract toolcontract.Contract, captures toolCaptures) *api.InvocationFailure {
	ownerRef := strings.TrimSpace(captures.ownerRef)
	if ownerRef == "" {
		ownerRef = strings.TrimSpace(contract.Owner)
	}
	if errors.Is(err, context.Canceled) {
		return &api.InvocationFailure{Code: toolrejection.ToolOwnerInterruptedCode, Class: "interrupted", Retryable: true, OwnerRef: ownerRef}
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		reject = toolrejection.CompleteFailureMetadata(reject, tool, ownerRef)
		return &api.InvocationFailure{
			Code: reject.Code, Class: reject.FailureClass,
			Retryable: reject.Retryable, OwnerRef: reject.OwnerRef, Details: reject.Data,
		}
	}
	// Log unstructured subsystem-owner errors.
	ownerFailureLog.Warn("tool subsystem owner failed without a structured reject",
		"tool", tool, "owner_ref", ownerRef, "error", err)
	return &api.InvocationFailure{
		Code: toolrejection.ToolOwnerFailedCode, Class: "owner_error", Retryable: false, OwnerRef: ownerRef,
		Details: map[string]any{"reason": err.Error()},
	}
}

// statedOrOwnerFailure supplies ToolOwnerFailedCode when the subsystem owner stated none.
func statedOrOwnerFailure(facts guidance.ToolResultFacts, contract toolcontract.Contract, captures toolCaptures) *api.InvocationFailure {
	ownerRef := invocationFailureOwner(contract, captures)
	if code := strings.TrimSpace(facts.PrimaryCode()); code != "" {
		feedback := facts.FeedbackFor(code)
		return &api.InvocationFailure{
			Code: code, Class: "host_rejection", Retryable: true, OwnerRef: ownerRef, Details: feedback.Details,
		}
	}
	return &api.InvocationFailure{
		Code: toolrejection.ToolOwnerFailedCode, Class: "owner_error", Retryable: false, OwnerRef: ownerRef,
	}
}

func rejectionFailure(code, class, ownerRef string, details ...map[string]any) *api.InvocationFailure {
	if strings.TrimSpace(code) == "" {
		code = "TOOL_REJECTED"
	}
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
	if toolCtx.Turn.TurnOfferedToolNames != nil && !slices.Contains(toolCtx.Turn.TurnOfferedToolNames, tc.Name) {
		return refusedInvocation(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, unofferedToolCode(tc.Name, toolCtx.Turn.TurnSurfaceID), nil))
	}
	// The active turn compile determines whether the definition is reachable.
	if !surfaceAllowsTool(toolCtx.Turn.TurnToolPlan, toolCtx.Turn.TurnSurfaceID, tc.Name) {
		return refusedInvocation(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, offSurfaceCode(tc.Name, toolCtx.Turn.TurnSurfaceID), nil))
	}
	if l.Context.Deps.Tools == nil {
		out := failedInvocation("", toolCaptures{})
		out.facts = out.facts.WithCode(toolrejection.ToolOwnerFailedCode)
		return out
	}
	def, ok := l.Context.Deps.Tools.Definition(tc.Name)
	if !ok {
		return refusedInvocation(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, toolrejection.ToolOwnerFailedCode, nil))
	}
	argsDigest, err := invocation.ToolArgsDigest(tc.Name, tc.Args)
	if err != nil {
		return toolInvocation{content: err.Error(), facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithCode(toolrejection.ToolOwnerFailedCode)}
	}
	viewName := recallOutputViewName(tc)
	var finishInflight func(*invocation.LoadedOutcome, *api.InvocationReceipt, error)
	if l.Deps.InvocationOutcomes != nil && viewName != "" && assistantMessageID != "" {
		var replayed toolInvocation
		var handled bool
		finishInflight, replayed, handled = l.acquireRecallOutcomeOccurrence(ctx, sess, sessionID, assistantMessageID, viewName, argsDigest, tc, toolCtx, def.Contract)
		if handled {
			return replayed
		}
	}
	handedOffInflight := false
	defer func() {
		if finishInflight != nil && !handedOffInflight {
			finishInflight(nil, nil, nil)
		}
	}()
	// Open the ledger row before any pre-invoke outcome.
	invocationID := uuid.NewString()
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
			return toolInvocation{content: err.Error(), facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithCode(toolrejection.ToolOwnerFailedCode)}
		}
		invocationID = receipt.ID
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
	toolCtx.Invocation = tools.Invocation{
		ID: invocationID, ProjectID: sess.ProjectID, SessionID: sessionID,
		MessageID: assistantMessageID, ToolCallID: tc.ID, ToolName: tc.Name,
		ArgsDigest: argsDigest, ContractDigest: def.Contract.Digest(), Contract: def.Contract,
	}
	var scratchPol toolpolicy.Engine
	if l.Context != nil {
		scratchPol = l.Context.Deps.Policy
	}
	wrapTurnScratchWriteAuthorizer(scratchPol, sess, &toolCtx)
	activity := l.Projection.beginActivity(ctx, sess, sessionID, api.ActivityKindRunningTool, tc.Name, tc.ID)
	defer activity.finish()
	toolCtx.Effects.ReportProgress = activity.report
	// A held call keeps its presence until it settles, under its own context.
	runTool := func(runCtx context.Context) toolInvocation {
		runToolCtx := toolCtx
		if presence := l.Deps.AgentPresence; presence != nil {
			call := agentpresence.Call{SessionID: sessionID, ToolCallID: tc.ID, Tool: tc.Name}
			runToolCtx.Effects.Presence = callPresence{ctx: runCtx, tracker: presence, call: call}
			defer presence.CallEnded(runCtx, call)
		}
		start := time.Now()
		output, runErr := l.Context.Deps.Tools.Run(runCtx, tc.Name, tc.Args, runToolCtx)
		return l.finalizeToolRun(runCtx, sess, completedToolRun{
			sessionID: sessionID, responseID: assistantMessageID, call: tc, toolCtx: runToolCtx,
			receipt: receipt, contract: def.Contract, output: output, runErr: runErr,
			startedAt: start, doomPreCount: doomPreCount,
		})
	}
	canDetach := def.Contract.DetachAfterBudget || (viewName == "terminal.output" && l.Deps.InvocationOutcomes != nil)
	if canDetach && l.Deps.HeldCalls != nil {
		res := l.Batch.runHeldToolCall(ctx, sess, tc, toolCtx, heldToolCall{
			receipt: receipt, contract: def.Contract, argsDigest: argsDigest, run: runTool,
		})
		res.releaseInflight = finishInflight
		handedOffInflight = true
		return res
	}
	res := runTool(ctx)
	res.releaseInflight = finishInflight
	handedOffInflight = true
	return res
}

func (l *toolInvocations) acquireRecallOutcomeOccurrence(
	ctx context.Context,
	sess *api.Session,
	sessionID, assistantMessageID, viewName, argsDigest string,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	contract toolcontract.Contract,
) (func(*invocation.LoadedOutcome, *api.InvocationReceipt, error), toolInvocation, bool) {
	occKey := invocation.OccurrenceKey{
		SessionID: sessionID, ProjectID: sess.ProjectID, AssistantMessageID: assistantMessageID,
		ToolCallID: tc.ID, ToolName: tc.Name, ViewName: viewName, ArgsDigest: argsDigest,
		TargetHandle: recallOutputTargetHandle(tc),
	}
	auth := l.recallOutputOutcomeAuthorizer(ctx, sess, sessionID, tc, toolCtx)
	if replayed, handled := l.lookupExistingRecallOutcome(ctx, occKey, auth, contract); handled {
		return nil, replayed, true
	}
	finishInflight, waited, waitedRec, waitErr := l.Deps.InvocationOutcomes.AcquireOccurrenceInflight(ctx, occKey)
	if finishInflight == nil {
		if waitErr != nil {
			return nil, outcomeErrorInvocation(waitErr, waitedRec, contract), true
		}
		if waited != nil {
			if authErr := auth(ctx, waited.Record.Tuple); authErr != nil {
				return nil, outcomeErrorInvocation(authErr, waitedRec, contract), true
			}
			return nil, replayedToolInvocation(waited, waitedRec, contract), true
		}
		if replayed, handled := l.lookupExistingRecallOutcome(ctx, occKey, auth, contract); handled {
			return nil, replayed, true
		}
		// Never fall through to Begin or invoke a nil finishInflight after waiting.
		return nil, outcomeErrorInvocation(invocation.ErrOutcomeUnavailable, waitedRec, contract), true
	}
	// Re-check durable store after acquiring the in-flight slot.
	if replayed, handled := l.lookupExistingRecallOutcome(ctx, occKey, auth, contract); handled {
		finishInflight(nil, replayed.receipt, nil)
		return nil, replayed, true
	}
	return finishInflight, toolInvocation{}, false
}

func (l *toolInvocations) recallOutputOutcomeAuthorizer(ctx context.Context, sess *api.Session, sessionID string, tc api.ToolCall, toolCtx tools.ToolContext) invocation.OutcomeAuthorizer {
	return func(checkCtx context.Context, tuple invocation.OutcomeTuple) error {
		if tuple.SessionID != sessionID || tuple.ProjectID != sess.ProjectID {
			return invocation.ErrOutcomeUnauthorized
		}
		op := recallOutputOperation(tuple.ViewName)
		if op == "" {
			return invocation.ErrOutcomeUnauthorized
		}
		if l.Context.Deps.Policy != nil {
			if err := l.Context.Deps.Policy.EvaluateInvoke(checkCtx, sess, "recall", tc.Args); err != nil {
				return invocation.ErrOutcomeUnauthorized
			}
		}
		if toolCtx.Turn.RecallExplicitlyDenied || toolCtx.Turn.RecallViewDenies[tuple.ViewName] {
			return invocation.ErrOutcomeUnauthorized
		}
		reach := toolreach.FromContext(ctx)
		if !reach.Known() && (len(toolCtx.Turn.TurnOfferedToolNames) > 0 || toolCtx.Turn.TurnToolPlan.Compiled() || len(toolCtx.Turn.TurnOfferedToolSchemas) > 0) {
			reach = tools.TurnReach(toolCtx)
		}
		if !reach.Known() || reach.Status("recall") != toolreach.Callable {
			return invocation.ErrOutcomeUnauthorized
		}
		if !toolCtx.Turn.RecallViewGrants[tuple.ViewName] {
			return invocation.ErrOutcomeUnauthorized
		}
		return nil
	}
}

func recallOutputOperation(viewName string) string {
	switch viewName {
	case "job.output":
		return "command_output"
	case "terminal.output":
		return "terminal_read"
	default:
		return ""
	}
}

func (l *toolInvocations) lookupExistingRecallOutcome(
	ctx context.Context,
	key invocation.OccurrenceKey,
	auth invocation.OutcomeAuthorizer,
	contract toolcontract.Contract,
) (toolInvocation, bool) {
	loaded, rec, err := l.Deps.InvocationOutcomes.LookupByOccurrence(ctx, key, auth)
	if errors.Is(err, invocation.ErrOutcomeNotFound) {
		return toolInvocation{}, false
	}
	if err != nil {
		return outcomeErrorInvocation(err, rec, contract), true
	}
	return replayedToolInvocation(loaded, rec, contract), true
}

func outcomeErrorInvocation(err error, rec *api.InvocationReceipt, contract toolcontract.Contract) toolInvocation {
	code := invocation.OutcomeUnavailableCode
	outcome := api.ToolResultOutcomeError
	if errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		code = "RECALL_RECORD_FORBIDDEN"
		outcome = api.ToolResultOutcomeRejected
	}
	return toolInvocation{
		content:  toolrejection.RenderRejectBlock(code, nil, nil, nil).Error(),
		facts:    guidance.ToolResultFacts{Outcome: outcome}.WithCode(code),
		receipt:  rec,
		contract: contract,
		replayed: true,
	}
}

func replayedToolInvocation(loaded *invocation.LoadedOutcome, rec *api.InvocationReceipt, contract toolcontract.Contract) toolInvocation {
	var facts guidance.ToolResultFacts
	if loaded.Record.FactsJSON != "" {
		_ = json.Unmarshal([]byte(loaded.Record.FactsJSON), &facts)
	}
	if facts.Outcome == "" {
		facts.Outcome = loaded.Record.Outcome
		if facts.Outcome == "" {
			facts.Outcome = api.ToolResultOutcomeCompleted
		}
	}
	content := string(loaded.Body)
	if loaded.Record.Export.Status == "succeeded" {
		if raw, err := json.Marshal(map[string]any{
			"export_status":   loaded.Record.Export.Status,
			"export_rel_path": loaded.Record.Export.RelPath,
			"export_sha256":   loaded.Record.Export.SHA256,
			"export_bytes":    loaded.Record.Export.Bytes,
		}); err == nil {
			content = string(raw)
		} else {
			content = `{"export_status":"succeeded"}`
		}
	}
	return toolInvocation{
		content:  content,
		facts:    facts,
		invoked:  true,
		receipt:  rec,
		contract: contract,
		replayed: true,
	}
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
		if run.toolCtx.Effects.Out != nil {
			result.facts = result.facts.Merge(run.toolCtx.Effects.Out.Facts)
		}
		if program := captures.commandProgram; program != nil && program.State == "completed" && program.StatusCode != nil {
			result.facts.CommandExitedZero = *program.StatusCode == 0
		}
		// Every returned result, including failures, crosses policy before logging or delivery.
		if ownerInvoked || run.runErr == nil {
			if l.Deps.EnrichToolOutput != nil {
				occKey := run.call.ID
				if run.receipt != nil && strings.TrimSpace(run.receipt.ID) != "" {
					occKey = run.receipt.ID
				}
				projectID := ""
				if sess != nil {
					projectID = sess.ProjectID
				}
				turnID := guidance.TurnIDFromContext(ctx)
				enrichCtx := guidance.WithAdvisoryDeliveryMeta(ctx, guidance.AdvisoryDeliveryMeta{
					SessionID:        run.sessionID,
					TurnID:           turnID,
					CallerID:         run.sessionID,
					ProjectID:        projectID,
					ToolName:         run.call.Name,
					ToolCallID:       run.call.ID,
					OccurrenceKey:    occKey,
					Revision:         result.sourceRevision,
					SessionOutputDir: run.toolCtx.Host.SessionOutputDir,
					Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
				})
				content, facts := l.Deps.EnrichToolOutput(enrichCtx, sess, run.call.Name, run.call.Args,
					result.content, result.facts, captures.completion, run.doomPreCount+1)
				result.content, result.facts = content, facts
			}
			if result.facts.ContentReplaced {
				result.replaceContent(result.content)
			}
			if run.runErr == nil && result.facts.Succeeded() {
				_ = l.Nudges.recordDoomLoopAttempt(ctx, run.sessionID, run.responseID, run.call.Name, run.call.Args, nil, run.advancesRepetitionContext())
			}
		}
		observability.LogToolInvocation(observability.ToolInvocationCapture{
			SessionID: run.sessionID, Tool: run.call.Name, Profile: run.toolCtx.Identity.Agent,
			Duration: time.Since(run.startedAt), Output: result.content, Succeeded: result.facts.Succeeded(),
		})
	}()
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
				out.failure = ownerFailureFromError(run.runErr, run.call.Name, run.contract, captures)
				out.failure.Code = reject.Code()
			} else {
				out.failure = rejectionFailure(reject.Code(), "policy_rejection", invocationFailureOwner(run.contract, captures), reject.Facts.FeedbackFor(reject.Code()).Details)
			}
			return out
		}
		out := failedInvocation(content, captures)
		out.invoked = ownerInvoked
		out.receipt, out.contract = run.receipt, run.contract
		out.failure = ownerFailureFromError(run.runErr, run.call.Name, run.contract, captures)
		if out.failure != nil {
			out.facts = out.facts.WithFeedback(out.failure.Code, out.failure.Details, nil)
		}
		return out
	}
	if l.Deps.AfterToolRun != nil {
		toolContent = l.Deps.AfterToolRun(ctx, sess, run.call.Name, run.call.Args, toolContent, true, run.toolCtx.Effects.Out)
	}
	// Lifecycle hooks contribute facts before this merge.
	facts := guidance.ToolResultFacts{}
	if run.toolCtx.Effects.Out != nil {
		facts = facts.Merge(run.toolCtx.Effects.Out.Facts)
	}
	// Record search outcomes before enrichment changes structured output.
	l.Nudges.recordSearchOutcome(ctx, run.sessionID, run.call.Name, run.call.Args, run.output)
	return toolInvocation{
		content:  toolContent,
		facts:    facts,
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
		ownerRef:                 out.OwnerRef, fileEdits: out.FileEdits, fileEditsOmitted: out.FileEditsOmitted, visual: out.Visual,
		externalAccess: out.ExternalAccess,
		skill:          out.Skill, process: out.Process, verdict: out.Verdict,
		commandProgram: out.CommandProgram, pythonReceiptID: out.PythonReceiptID, commandStarted: out.CommandStarted,
		sourceDeliveries: append([]tools.SourceDeliveryTag(nil), out.SourceDeliveries...),
		sourceRun:        out.SourceRun, dispatch: out.Dispatch, completion: out.Completion,
		listener:      out.Listener,
		cardFacts:     append([]api.ActionFact(nil), out.CardFacts...),
		retrievedFrom: out.RetrievedFrom,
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
		Status: status, Invoked: run.invoked, EvidenceKind: evidenceKind,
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
		refused.failure = rejectionFailure(refused.reject.Code(), typed.FailureClass, invocationFailureOwner(contract, toolCaptures{}), refused.facts.FeedbackFor(refused.reject.Code()).Details)
	}
	return refused
}
