package command

import (
	"context"
	"errors"
	"io"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcommand"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// feedback renders the first native owner rejection through the program
// feedback boundary, with the program's effects and unstarted statements.
func (r *ProgramRuntime) feedback(ctx context.Context, run *programRun, dispatcher *ProgramDispatcher, stderr io.Writer, unstarted bgprocess.UnstartedStatements, evalErr error) (refusal *ProgramRefusal, release func(), err error) {
	defer func() {
		if release == nil {
			release = func() {}
		}
	}()
	rejection := dispatcher.firstRejection()
	if rejection != nil && evalErrEarlierThan(evalErr, rejection.operation.Invocation().Span.StartByte) {
		rejection = nil
	}

	if rejection == nil {
		var rejection *toolrejection.ToolReject
		var evaluationRefusal *commandprogram.EvaluationRefusal
		if errors.As(evalErr, &evaluationRefusal) {
			span := evaluationRefusal.Node.Span
			data := map[string]any{"tool": run.tool, "source_start_byte": span.StartByte, "source_end_byte": span.EndByte, "source_line": span.Line, "source_column": span.Column, "expected": evaluationRefusal.Expected, "expected_form": evaluationRefusal.Expected, "reason": evaluationRefusal.Expected}
			data["diagnostic_stage"] = string(toolcontract.EvaluationDiagnosticStage)
			if evaluationRefusal.Code == policycode.CommandOperandInvalid {
				data["operand_reason"] = string(projectpaths.OperandExpected)
				delete(data, "expected_form")
			}
			if evaluationRefusal.PipeStarted {
				data["pipe_started"] = true
			}
			if evaluationRefusal.SourceUnitID != "" {
				data["source_unit_id"] = evaluationRefusal.SourceUnitID
			}
			var expansion *commandprogram.ExpansionError
			if errors.As(evaluationRefusal.Cause, &expansion) {
				data["diagnostic_stage"] = string(toolcontract.ExpansionDiagnosticStage)
			}
			if expansion != nil && expansion.Limit != "" {
				data["limit_id"], data["maximum"], data["observed"] = expansion.Limit, expansion.Maximum, expansion.ObservedValue()
			}
			if expansion != nil {
				if expansion.Field != "" {
					data["field"] = expansion.Field
				}
				if expansion.SecretPlace != "" {
					data["secret_place"] = expansion.SecretPlace
				}
				if expansion.SecretVariable != "" {
					data["secret_variable"] = expansion.SecretVariable
				}
				if expansion.OpaqueOperation != "" {
					data["opaque_operation"] = expansion.OpaqueOperation
				}
				if expansion.UnsetVariable != "" {
					data["unset_variable"] = expansion.UnsetVariable
				}
				if expansion.PrefixAssignmentUnseen {
					data["prefix_assignment_unseen"] = true
				}
			}
			if evaluationRefusal.Command != "" {
				data["command"], data["word"], data["expected_form"] = evaluationRefusal.Command, evaluationRefusal.Option, evaluationRefusal.Form
				if evaluationRefusal.Code == policycode.CommandOptionUnsupported {
					data["diagnostic_stage"] = string(toolcontract.OptionDiagnosticStage)
				}
			}
			if syntax := toolcommand.ProgramSyntaxObservation(run.tool, evaluationRefusal.Cause); syntax != nil {
				delete(data, "operand_reason")
				for key, value := range syntax.Data {
					data[key] = value
				}
				if evaluationRefusal.SourceUnitID != "" {
					data["operation_source_unit_id"] = evaluationRefusal.SourceUnitID
				}
				data["operation_source_start_byte"], data["operation_source_end_byte"] = span.StartByte, span.EndByte
				data["operation_source_line"], data["operation_source_column"] = span.Line, span.Column
			}
			rejection = toolrejection.RejectInvalidArguments(evaluationRefusal.Code, data)
			original := toolrejection.AsToolReject(tools.CommandResourceRejection(evaluationRefusal.Cause))
			if original != nil && original.Code.String() == evaluationRefusal.Code.String() {
				copy := *original
				copy.Data = data
				for key, value := range original.Data {
					copy.Data[key] = value
				}
				rejection = &copy
			}
			rejection = normalizeOrchestrateProgramReject(run.tc, rejection)
			rejection = enrichProgramReject(rejection, evaluationRefusal.Command, span)
			rejection = annotateOtherResolvingReferences(ctx, rejection, run.source, span, run.commands, dispatcher.natives)
			rejection = annotateLiveSecretVariables(ctx, rejection, run)
			if rejection.Code == policycode.CommandLimitExceeded && dispatcher.claimStopLine() {
				writeLimitRefusal(stderr, run.tool, "", rejection)
			}
		} else if rejection = toolrejection.AsToolReject(evalErr); rejection != nil {
			rejection = enrichProgramReject(normalizeOrchestrateProgramReject(run.tc, rejection), "", run.root.Span)
		} else {
			return nil, nil, evalErr
		}
		rejection = annotateUnstarted(rejection, unstarted)
		delivery, err := run.executor.Rejections.RenderProgramRefusal(ctx, run.frame, run.memory, run.capture, run.tc, errors.Join(rejection, evalErr), nil, run.recorder)
		if err != nil {
			return nil, nil, errors.Join(evalErr, err)
		}
		refusal = &ProgramRefusal{Code: delivery.Code, Details: delivery.Details, DeliveryFailure: delivery.Failure}
		if delivery.Feedback != nil {
			refusal.Feedback = delivery.Feedback.Error()
		}
		return refusal, delivery.Close, nil
	}

	reject, cause := normalizeOrchestrateProgramCause(run.tc, rejection.cause)
	reject = annotateAskModeReject(ctx, run, reject)
	reject = annotateOtherResolvingReferences(ctx, reject, run.source, rejection.operation.Invocation().Span, run.commands, dispatcher.natives)
	reject = annotateLiveSecretVariables(ctx, reject, run)
	reject = annotateUnstarted(reject, unstarted)
	cause = toolrejection.Restate(cause, reject)
	failedDelivery := func(deliveryErr error) (*ProgramRefusal, func(), error) {
		var capacity *toolcontract.ProgramMemoryLimitError
		if !errors.As(deliveryErr, &capacity) && !errors.Is(deliveryErr, context.Canceled) && !errors.Is(deliveryErr, context.DeadlineExceeded) {
			return nil, nil, errors.Join(cause, deliveryErr)
		}
		delivery, err := run.executor.Rejections.RenderProgramRefusal(ctx, run.frame, run.memory, run.capture, run.tc, cause, deliveryErr, run.recorder)
		if err != nil {
			return nil, nil, errors.Join(cause, err)
		}
		return &ProgramRefusal{Code: delivery.Code, DeliveryFailure: delivery.Failure}, delivery.Close, nil
	}
	prepared, err := toolexecution.PrepareProgramFailure(ctx, run.frame, run.recorder, run.memory, run.capture, run.tc, rejection.operation, cause)
	if err != nil {
		return failedDelivery(err)
	}
	if prepared == nil {
		return nil, nil, cause
	}
	release = prepared.Close
	rendered := run.executor.Rejections.RenderProgramFailure(ctx, run.frame, run.tc, prepared)
	if rendered != nil && toolrejection.AsToolReject(rendered) == nil {
		prepared.Close()
		return failedDelivery(rendered)
	}
	if rendered == nil {
		rendered = toolrejection.RenderReject(ctx, prepared.Rejection, nil)
	}
	recordShownSource(ctx, run, r.SourceObserver, rejection.operation.Invocation().Identity.ExecutionID, reject.Shown, rendered.Error())
	return &ProgramRefusal{Code: reject.Code.String(), Feedback: rendered.Error(), Details: prepared.Rejection.Data}, release, nil
}

// No child receipt is available to bind native feedback. Screen the refusal
// against the whole call and retain the settlement failure as its cause.
func (e *programEvaluation) unrecordedRefusal(ctx context.Context, original *toolrejection.ToolReject, cause error) error {
	run := e.run
	reject := normalizeOrchestrateProgramReject(run.tc, original.Clone())
	reject.BeforeEffect = false
	reject.Data["command_refusal_unrecorded"] = true
	run.tc.Effects.Out.ProgramRefusal = &tools.ProgramRefusalVisibility{Code: reject.Code.String()}
	delivery, err := run.executor.Rejections.RenderProgramRefusal(ctx, run.frame, run.memory, run.capture, run.tc, toolrejection.Restate(cause, reject), nil, run.recorder)
	if delivery != nil {
		defer delivery.Close()
	}
	var rendered *guidance.Refusal
	if err == nil {
		rendered, _ = guidance.RefusalFromError(delivery.Feedback)
	}
	if rendered == nil {
		// A failed screen must not expose the original diagnostic.
		safe := &toolrejection.ToolReject{Code: reject.Code, Data: map[string]any{"command_refusal_unrecorded": true}}
		rendered = guidance.NewRefusal(safe.Code, "").WithDetails(safe.Data, nil).WithCause(errors.Join(safe, cause, err))
	}
	notice := catalogShellReason(policycode.ToolOwnerFailed.String(), run.tool, map[string]any{"command_refusal_unrecorded": true})
	if notice != "" {
		rendered.Body += "\n" + notice
	}
	return rendered
}

// maxUnstartedText bounds the quoted first line of a statement.
const maxUnstartedText = 80

// unstartedStatements names what a stop kept from starting: the first
// statement, shortened to one line, and how many there are.
func (r *programRun) unstartedStatements(left []commandprogram.UnstartedStatement) bgprocess.UnstartedStatements {
	if len(left) == 0 {
		return bgprocess.UnstartedStatements{}
	}
	source, span := r.sourceText(left[0].SourceUnitID), left[0].Span
	if span.StartByte < 0 || span.StartByte >= span.EndByte || span.EndByte > len(source) {
		return bgprocess.UnstartedStatements{Count: len(left)}
	}
	whole := strings.TrimSpace(source[span.StartByte:span.EndByte])
	first, _, multiline := strings.Cut(whole, "\n")
	if multiline {
		first = runeclamp.FitMarkedBytes(first+runeclamp.Marker, maxUnstartedText, runeclamp.Marker)
	} else {
		first = runeclamp.FitBytes(first, maxUnstartedText)
	}
	return bgprocess.UnstartedStatements{First: first, Count: len(left)}
}

func annotateUnstarted(reject *toolrejection.ToolReject, rest bgprocess.UnstartedStatements) *toolrejection.ToolReject {
	if reject == nil || rest.Count == 0 {
		return reject
	}
	reject = reject.Clone()
	reject.Data["program_unstarted"], reject.Data["program_unstarted_first"] = rest.Count, rest.First
	return reject
}

func annotateAskModeReject(ctx context.Context, run *programRun, reject *toolrejection.ToolReject) *toolrejection.ToolReject {
	if run != nil && run.tc.Turn.Closing && reject != nil && reject.Code == policycode.SessionAskModeActive {
		return &toolrejection.ToolReject{Code: policycode.ToolInvokeProseTurn, Data: map[string]any{"tool": reject.Data["tool"]}}
	}
	if !run.tc.Source.AskMode || reject == nil {
		return reject
	}
	cause, err := tools.AskModeRefusalCause(ctx, run.tc, run.sessions)
	if err != nil {
		return reject
	}
	reject = reject.Clone()
	if reject.Code == policycode.SessionAskModeActive {
		reject.Data[commandsurface.RejectRefusalCause] = string(cause)
		return reject
	}
	if cur, _ := reject.Data[commandsurface.RejectRefusalCause].(string); cur == string(toolrejection.RefusalCauseAskMode) {
		reject.Data[commandsurface.RejectRefusalCause] = string(cause)
	}
	if mixed, _ := reject.Data["refusal_cause_mixed"].(bool); mixed {
		for _, key := range []string{"denied_mutation_cause", "denied_external_exec_cause", "denied_network_egress_cause"} {
			if cur, _ := reject.Data[key].(string); cur == string(toolrejection.RefusalCauseAskMode) {
				reject.Data[key] = string(cause)
			}
		}
	}
	return reject
}

func annotateLiveSecretVariables(ctx context.Context, reject *toolrejection.ToolReject, run *programRun) *toolrejection.ToolReject {
	if reject == nil || run == nil || run.executor == nil || run.executor.Secrets == nil {
		return reject
	}
	switch reject.Code {
	case policycode.SecretVariableUnset, policycode.SecretReferenceNotFound, policycode.SecretReferenceRevoked, policycode.SecretReferenceOutOfScope, policycode.SecretReferenceAgentUseExpired:
	default:
		return reject
	}
	names, omitted, err := run.executor.Secrets.LiveSecretVariables(ctx, run.tc.Identity.ProjectID, run.tc.ChatSessionID())
	if err != nil {
		return reject
	}
	reject = reject.Clone()
	reject.Data["secret_variables"] = names
	if omitted > 0 {
		reject.Data["secret_variables_omitted"] = omitted
	}
	return reject
}

// annotateOtherResolvingReferences marks secret_other_references_resolve when
// another command in the same program outside the refused span places a secret
// reference in a statically proven bound sink.
func annotateOtherResolvingReferences(ctx context.Context, reject *toolrejection.ToolReject, source string, refusedSpan toolcontract.SourceSpan, catalog map[string]toolcontract.CommandSpecification, natives map[string]NativeOperation) *toolrejection.ToolReject {
	if reject == nil || reject.Code != policycode.SecretReferenceOutsideSink || strings.TrimSpace(source) == "" {
		return reject
	}
	if already, _ := reject.Data["secret_other_references_resolve"].(bool); already {
		return reject
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(source), "")
	if err != nil {
		return reject
	}
	found := false
	syntax.Walk(file, func(node syntax.Node) bool {
		if found {
			return false
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok {
			return true
		}
		start := int(call.Pos().Offset())
		end := int(call.End().Offset())
		if refusedSpan.EndByte > refusedSpan.StartByte && start < refusedSpan.EndByte && end > refusedSpan.StartByte {
			return true
		}
		if callHasResolvingSecretReference(ctx, call, source, catalog, natives) {
			found = true
			return false
		}
		return true
	})
	if found {
		reject = reject.Clone()
		reject.Data["secret_other_references_resolve"] = true
	}
	return reject
}

func staticFeedbackWord(word *syntax.Word) (string, bool) {
	if word == nil {
		return "", false
	}
	var b strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func callHasResolvingSecretReference(ctx context.Context, call *syntax.CallExpr, source string, catalog map[string]toolcontract.CommandSpecification, natives map[string]NativeOperation) bool {
	if len(call.Args) == 0 {
		return false
	}
	cmd, static := staticFeedbackWord(call.Args[0])
	if !static || cmd == "" {
		return false
	}
	spec, inCatalog := catalog[cmd]
	if !inCatalog {
		// External process: only a prefix assignment carrying a reference resolves.
		for _, assign := range call.Assigns {
			s := int(assign.Pos().Offset())
			e := int(assign.End().Offset())
			if s >= 0 && e <= len(source) && s < e && secretmatch.ContainsReferenceToken(source[s:e]) {
				return true
			}
		}
		return false
	}
	fields := make(commandprogram.Fields, len(call.Args))
	for i, w := range call.Args {
		if text, ok := staticFeedbackWord(w); ok {
			fields[i] = commandprogram.Field{Value: text}
		} else {
			return false
		}
	}
	bound, err := (commandprogram.CatalogBinder{}).Bind(spec, fields)
	if err != nil {
		return false
	}
	if writes := natives[cmd].WritesReference; writes != nil && writes(ctx, bound, fields) {
		return true
	}
	sinkOptions := map[string]bool{}
	for _, form := range spec.Forms {
		if toolcontract.CommandValueRole(form.ValueRole).SecretSink {
			for _, sp := range form.Spellings {
				sinkOptions[sp] = true
			}
		}
	}
	for key := range sinkOptions {
		for _, opt := range bound.Options(key) {
			for _, v := range opt.Values {
				if secretmatch.ContainsReferenceToken(v.Value) {
					return true
				}
			}
		}
	}
	return false
}

// evalErrEarlierThan reports whether evalErr carries a refusal whose source
// position strictly precedes startByte, so concurrent pipeline refusals always
// report the leftmost stage's rejection.
func evalErrEarlierThan(evalErr error, startByte int) bool {
	var evaluationRefusal *commandprogram.EvaluationRefusal
	if errors.As(evalErr, &evaluationRefusal) {
		return evaluationRefusal.Node.Span.StartByte < startByte
	}
	reject := toolrejection.AsToolReject(evalErr)
	if reject == nil {
		return false
	}
	for _, key := range []string{"source_start_byte", "operation_source_start_byte"} {
		if pos, ok := reject.Data[key].(int); ok {
			return pos < startByte
		}
	}
	return false
}
