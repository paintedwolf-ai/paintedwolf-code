package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcommand"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type programControlDefinition struct {
	once        sync.Once
	definitions map[string]toolcontract.OperationDefinition
	available   map[string]bool
	taken       map[string]bool
	err         error
}

type compiledControlCatalog struct {
	direct   map[string]toolcontract.OperationDefinition
	prefixed map[string]toolcontract.OperationDefinition
}

var compiledControlCatalogs = sync.OnceValues(func() (compiledControlCatalog, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return compiledControlCatalog{}, err
	}
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		return compiledControlCatalog{}, fmt.Errorf("command contract missing")
	}
	direct := make(map[string]toolcontract.OperationDefinition, len(catalog.Commands))
	prefixed := make(map[string]toolcontract.OperationDefinition, len(catalog.Commands))
	for _, spec := range catalog.Commands {
		owned := contract
		owned.Owner = spec.Owner
		defDirect, err := toolcontract.NewOperationDefinition(toolcontract.OperationFacts{Identity: spec.Name, Version: 1, Contract: owned, Arguments: json.RawMessage(`{"type":"object"}`), Commands: []toolcontract.CommandSpecification{spec}, Resources: catalog.Language.Limits, ProgressGate: toolcontract.ProgressNotRequired, RejectionContract: "command", Streams: toolcontract.StreamContract{Input: "complete command input", Output: "complete command output", Error: "typed host refusal", Statuses: map[int]string{0: "completed"}}})
		if err != nil {
			return compiledControlCatalog{}, err
		}
		defPrefixed, err := toolcontract.NewOperationDefinition(toolcontract.OperationFacts{Identity: "command-host:" + spec.Name, Version: 1, Contract: owned, Arguments: json.RawMessage(`{"type":"object"}`), Commands: []toolcontract.CommandSpecification{spec}, Resources: catalog.Language.Limits, ProgressGate: toolcontract.ProgressNotRequired, RejectionContract: "command", Streams: toolcontract.StreamContract{Input: "complete command input", Output: "complete command output", Error: "typed host refusal", Statuses: map[int]string{0: "completed"}}})
		if err != nil {
			return compiledControlCatalog{}, err
		}
		direct[spec.Name] = defDirect
		prefixed[spec.Name] = defPrefixed
	}
	return compiledControlCatalog{direct: direct, prefixed: prefixed}, nil
})

func (r *programRun) controlDefinitions() (map[string]toolcontract.OperationDefinition, error) {
	r.control.once.Do(func() {
		compiled, err := compiledControlCatalogs()
		if err != nil {
			r.control.err = err
			return
		}
		r.control.definitions = make(map[string]toolcontract.OperationDefinition, len(r.catalog.Commands))
		for _, spec := range r.catalog.Commands {
			first, _, _ := strings.Cut(spec.Name, " ")
			if !r.control.available[spec.Name] && !r.control.available[first] && !commandprogram.EvaluatorBuiltin(spec.Name) && spec.Name != "[[" {
				continue
			}
			if r.control.taken[spec.Name] {
				r.control.definitions[spec.Name] = compiled.prefixed[spec.Name]
			} else {
				r.control.definitions[spec.Name] = compiled.direct[spec.Name]
			}
		}
	})
	return r.control.definitions, r.control.err
}

// InvokeEvaluator admits the evaluator's local owner under its real execution
// identity. It does not create a model tool call or grant child effects.
func (d *ProgramDispatcher) InvokeEvaluator(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams, body func(context.Context, commandprogram.Streams) (toolcontract.ProducerResult, error)) (result commandprogram.CallOutcome, err error) {
	request, refusal := publicRequest(request)
	request, err = d.bindReachedDirectory(request)
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandOperandInvalid), err)
	}
	if refusal != nil {
		return commandprogram.Produced(d.refuseArgv(ctx, d.run.commands[request.OperationID], request, refusal, streams))
	}
	return d.invokeHost(ctx, request, streams, false, toolcontract.CommandPaths{}, func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		return body(ctx, streams)
	})
}

// invokeHosted admits a catalog command without a registered structured owner.
// Files it reads by name are asked about first; prepare then binds the command
// again with what the answer opened.
func (d *ProgramDispatcher) invokeHosted(ctx context.Context, spec toolcontract.CommandSpecification, prepared NativePrepared, request commandprogram.OperationRequest, streams commandprogram.Streams, prepare func(context.Context, *projectpaths.ProgramPaths) (NativePrepared, error)) (commandprogram.CallOutcome, error) {
	if prepared.CheckAdmission != nil {
		if err := prepared.CheckAdmission(ctx); err != nil {
			return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
		}
	}
	request.OperationID = spec.Name
	if prepared.Mode != "" {
		request.EffectMode = prepared.Mode
	}
	prepared.Review.PathTargets = nativeReviewPathTargets(ctx, d.run.tc, spec.Name, d.paths.Cwd().Abs, prepared.Review.PathTargets)
	var paths toolcontract.CommandPaths
	for _, target := range prepared.Review.PathTargets {
		if target.Write {
			paths.Writes = append(paths.Writes, target.Path)
		} else {
			paths.Reads = append(paths.Reads, target.Path)
		}
	}
	return d.invokeHost(ctx, request, streams, prepared.LaunchesConfined, paths, func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		if len(paths.Reads) > 0 || len(paths.Writes) > 0 {
			frame, err := d.paths.Rebind(ctx, tc)
			if err != nil {
				return ownerFailure(err), err
			}
			targets := prepared.Review.PathTargets
			if prepared, err = prepare(ctx, frame); err != nil {
				return ownerFailure(err), err
			}
			if prepared.Release != nil {
				defer prepared.Release()
			}
			prepared.Review.PathTargets = nativeReviewPathTargets(ctx, tc, spec.Name, frame.Cwd().Abs, prepared.Review.PathTargets)
			if !slices.Equal(prepared.Review.PathTargets, targets) {
				err := errors.New("native source binding changed after approval")
				return ownerFailure(err), err
			}
		}
		if err := d.checkPreparedPolicy(ctx, tc, spec, request.EffectMode, request, d.paths.Cwd(), prepared.Review); err != nil {
			return ownerFailure(err), err
		}
		if d.run.programOut != nil && d.run.programOut.HasPendingLanding() && spec.Name != "sqlite3" {
			recordPendingLandingReads(d.run.programOut, tc.ActiveRootPath(), d.paths.Cwd().Abs, prepared.Review.PathTargets, request.Argv.Values()[1:])
		}
		if !prefixCommands[spec.Name] {
			noteJobNative(ctx, request.Argv.Values())
		}
		return prepared.Invoke(ctx, tc, streams)
	})
}

func (d *ProgramDispatcher) bindHostStage(ctx context.Context, definition toolcontract.OperationDefinition, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest) (toolcontract.BoundOperation, error) {
	if request.EffectMode == toolcontract.HelpEffectMode {
		return toolcontract.BindHelp(definition, request.Invocation, spec.Name, d.effects.effectSet(ctx, spec, request.EffectMode, request))
	}
	mode := selectEffectMode(spec, request.EffectMode)
	return toolcontract.BindOperation(definition, request.Invocation, spec.Name, mode, d.effects.effectSet(ctx, spec, mode, request))
}

func (d *ProgramDispatcher) invokeHost(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams, launches bool, paths toolcontract.CommandPaths, body func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error)) (commandprogram.CallOutcome, error) {
	spec, ok := d.run.commands[request.OperationID]
	if !ok {
		return commandprogram.Produced(refusedResult(policycode.CommandNativeFormUnsupported), fmt.Errorf("evaluator operation is not catalogued"))
	}
	definitions, err := d.run.controlDefinitions()
	if err != nil {
		return commandprogram.Produced(ownerFailure(err), err)
	}
	definition := definitions[spec.Name]
	bound, err := d.bindHostStage(ctx, definition, spec, request)
	if err != nil {
		return commandprogram.Produced(ownerFailure(err), err)
	}
	arguments := map[string]any{"argv": request.Argv.Values(), "source_unit_id": request.Invocation.SourceUnitID, "source_start_byte": request.Invocation.Span.StartByte, "source_end_byte": request.Invocation.Span.EndByte}
	inputs, inputFiles := reviewableInputs(ctx, d.paths, definition.ReadOnlyFacts().Contract, request)
	request.ReviewedInputs = inputs
	paths.Inputs = append(paths.Inputs, inputFiles...)
	if len(paths.Reads) > 0 || len(paths.Writes) > 0 || len(paths.Inputs) > 0 {
		paths.Put(arguments)
	}
	if commandprogram.CarriesSecretArguments(spec.Name) {
		arguments["resolve_secret_references"] = false
	}
	if launches {
		arguments = d.run.nativeArguments(arguments, definition.ReadOnlyFacts().Contract, nil)
	}
	child, err := d.prepareInvocation(ctx, definition, request.Invocation, spec.Name, arguments, nil)
	if err != nil {
		return commandprogram.Produced(d.prepareChildFailure(streams, spec.Name, request, err))
	}
	defer child.release()
	tracker := &trackingWriter{w: nonNilWriter(streams.Error)}
	runStreams := streams
	runStreams.Error = tracker
	effect := toolexecution.NativeEffect{Operation: bound, Arguments: arguments, Streams: runStreams, Inspection: d.run.capture, CheckOutputs: request.CheckOutputAdmission, Check: request.Check, Stage: d.stage(request, definition.ReadOnlyFacts().Identity, request.Argv.Values()), ValidateCandidate: func(ctx context.Context, argv []string) (toolcontract.BoundOperation, commandprogram.ArgvReview, []string, bool) {
		return d.validateCandidateAlternative(ctx, request, argv)
	}, PrepareReviewed: func(context.Context, map[string]any, tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
		return toolexecution.PreparedNativeEffect{Operation: bound, InvokeOwner: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			return d.runProducer(ctx, request, tc, streams, tracker, func(ctx context.Context, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				return body(ctx, tc, guardInput(request, streams))
			})
		}}, nil
	}}
	marker := &invocation.ProgramAdmissionRecorder{Recorder: d.run.recorder, Inputs: d.run.capture}
	result, runErr := d.run.executor.InvokeNative(ctx, d.run.frame, d.run.surface, d.run.memory, d.run.progress, marker, effect, d.run.tc)
	call := result.Outcome().Checked(runErr)
	settlement := call.Settlement(result.OwnerInvoked || marker.OwnerStartRecorded)
	return call, d.settleAndNote(ctx, child, settlement, runErr, func(record bool) error {
		return d.noteStatementStop(ctx, bound, result, tracker, runErr, record)
	})
}

// A host decision can follow a successful command or a different producer
// failure. Only the selected cause supplies the statement's feedback.
func (d *ProgramDispatcher) noteStatementStop(ctx context.Context, bound toolcontract.BoundOperation, result toolexecution.NativeInvocationResult, stderr *trackingWriter, cause error, record bool) error {
	stop, code := cause, result.Producer.StopCode
	if result.HostStop != nil {
		stop, code = result.HostStop, result.HostStop.Code()
	} else if result.Producer.Status == 0 {
		return cause
	}
	reject := toolrejection.AsToolReject(stop)
	if reject == nil || code.IsZero() || reject.Code != code {
		switch {
		case stderr.wrote || stderr.reported:
		case reject != nil:
			d.writeStatementRefusal(commandprogram.Streams{Error: stderr.w}, bound.Command(), stop)
		default:
			writeUncodedFailure(ctx, stderr.w, bound.Command(), "", stop)
		}
		return cause
	}
	if host := result.HostStop; host != nil {
		// Approval outcomes have their own catalog. Keep its explanation in
		// both the shell diagnostic and the settled command feedback.
		decision := reject.Clone()
		decision.Data["reason"] = host.Body
		writeShellRefusal(stderr.w, bound.Command(), "", code.String(), map[string]string{"cause": host.Body}, nil)
		return toolrejection.Restate(cause, d.shared.note(bound, decision, record))
	}
	if !stderr.reported {
		command := bound.Command()
		if written, _ := reject.Data["command"].(string); written != "" && toolcontract.IsExternalLaunchForm(command) {
			command = written
		}
		d.writeStatementRefusal(commandprogram.Streams{Error: stderr.w}, command, stop)
	}
	return d.shared.note(bound, stop, record)
}

// runProducer opens the evaluator's descriptor scope only after reached-owner
// admission and accepted-draft preparation. Capture then owns the actual streams.
func (d *ProgramDispatcher) runProducer(ctx context.Context, request commandprogram.OperationRequest, admitted tools.ToolContext, streams commandprogram.Streams, stderr *trackingWriter, body func(context.Context, commandprogram.Streams) (toolcontract.ProducerResult, error)) (result toolcontract.ProducerResult, err error) {
	beginCheckedCommand(ctx, false)
	tracker := d.run.beginOpTracker()
	ctx = d.run.observeSources(ctx, tracker)
	if err := d.publication.publishAccepted(ctx, request.Invocation); err != nil {
		result := ownerFailure(err)
		// Preparation has its own child receipt; this producer never ran.
		result.EffectCertainty, result.Evidence = toolcontract.EffectNone, toolcontract.OperationEvidence{}
		return result, err
	}
	ctx, releasePins := tools.WithDraftPins(ctx)
	defer releasePins()
	if request.StreamPreparation != nil {
		var err error
		streams, err = request.StreamPreparation.PrepareStreams(tools.WithReviewedInputs(ctx, request.Statement.ID, request.ReviewedInputs, admitted))
		if err != nil {
			// The redirect that failed has already reported its reason.
			stderr.reported = true
			d.run.finishOpTracker(ctx, tracker, outputStreamClass{}, false, outputStreamClass{}, false)
			return ownerFailure(err), err
		}
		// Keep the redirected descriptor for diagnostics after child capture closes.
		stderr.w = nonNilWriter(streams.Error)
	}
	outClass := classifyOutputStream(streams.Output)
	errClass := classifyOutputStream(streams.Error)
	ctx = tools.WithRecordSink(ctx, recordSinkForClass(outClass), pipeIdentityOf(streams.Output))
	streams, retain, captureErr := d.run.childOutputs(ctx, request, streams)
	if captureErr != nil {
		d.run.finishOpTracker(ctx, tracker, outClass, false, errClass, false)
		return ownerFailure(captureErr), captureErr
	}
	defer func() {
		if retainErr := retain(ctx, result, err); retainErr != nil {
			err = errors.Join(err, retainErr)
		}
	}()
	streams, finishProvenance := d.run.wrapProducerStreams(ctx, tracker, outClass, errClass, streams)
	defer finishProvenance()
	streams.Error = markingWriter{w: nonNilWriter(streams.Error), tracker: stderr}
	return body(ctx, streams)
}

// reportRefusal uses the same typed rejection owner as final command feedback.
func (d *ProgramDispatcher) reportRefusal(ctx context.Context, w io.Writer, report commandprogram.RefusalReport) {
	if d != nil && d.run != nil {
		report.Operand = d.run.marks.Shown(report.Operand)
	}
	if report.Code.IsZero() {
		writeUncodedFailure(ctx, w, report.Operation, report.Operand, report.Cause)
		return
	}
	reject := toolrejection.AsToolReject(report.Cause)
	if syntax := toolcommand.ProgramSyntaxObservation("command", report.Cause); syntax != nil {
		reject = syntax
	}
	if reject == nil {
		reject = &toolrejection.ToolReject{Code: report.Code}
	}
	if d != nil && d.run != nil {
		if mapped := mapOrchestrateCommandEffectReject(d.run.tc, reject); mapped != nil {
			reject = mapped
		}
	}
	if programResourceRefusal(reject) {
		if d.claimStopLine() {
			writeLimitRefusal(w, report.Operation, report.Operand, reject)
		}
		return
	}
	var policyCopy map[string]string
	if refusal, ok := guidance.RefusalFromError(report.Cause); ok {
		policyCopy = refusal.Copy
	}
	facts := maps.Clone(reject.Data)
	if facts == nil {
		facts = map[string]any{}
	}
	if _, present := facts["expected_form"]; !present {
		facts["expected_form"] = report.Expected
	}
	if _, present := facts["reason"]; !present {
		facts["reason"] = report.Expected
	}
	writeShellRefusal(w, report.Operation, report.Operand, reject.Code.String(), policyCopy, facts)
}
