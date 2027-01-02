package command

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/evidence"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// NativeOperation binds one catalog command to its existing typed owner under
// the catalog operation identity Tool. Prepare binds argv from the current
// directory frame and returns the reviewed form; it runs nothing.
type NativeOperation struct {
	Tool string
	// DisallowGap refuses argv that policy bars from its installed program.
	DisallowGap func(commandprogram.Fields) bool
	// SecretSlots are the review argument slots where this command form
	// carries managed-secret references to its owner; elsewhere they refuse.
	SecretSlots []string
	// Prepare binds a reached request in its directory frame; dispatch is that
	// frame, through which owners such as find -exec run their children.
	Prepare func(context.Context, *projectpaths.ProgramPaths, commandprogram.Dispatch, commandprogram.OperationRequest) (NativePrepared, error)
	// Tools are further identities Prepare may select per bound form (one
	// umbrella command whose subcommands have their own tools).
	Tools []string
	// SelectMode names the catalog effect mode argv selects, as Prepare would,
	// from argv alone; false when argv alone cannot say. A dispatcher's
	// preflight uses it for the child it will run.
	SelectMode func(context.Context, commandprogram.Fields) (string, bool)
	// WritesReference reports whether a bound form stores a managed secret in
	// the file it changes.
	WritesReference func(context.Context, commandprogram.BoundArgv, commandprogram.Fields) bool
}

// NativePrepared is one bound owner invocation: its review record and the
// single owner call admission reaches.
type NativePrepared struct {
	// PlacesSecrets reports that the owner takes the words with their marks and
	// only places the secrets.
	PlacesSecrets bool
	// SecretWriteTools are the older writing tools whose explicit denial in a
	// profile also covers this write of a secret.
	SecretWriteTools []string
	DatabaseBatch    toolcontract.DatabaseBatch
	// Mode is the catalog effect mode the bound form selects; empty uses the
	// evaluator's single declared mode.
	Mode string
	// DeferredSource marks an owner-bound source whose contents can only be
	// classified after the source path's first typed read approval.
	DeferredSource   bool
	RecordSourceRead func(context.Context) error
	Review           commandprogram.ArgvReview
	LoopbackPorts    []uint16
	CheckAdmission   func(context.Context) error
	Invoke           func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error)
	// Command is the catalog command the bound form resolved to (git status
	// for git -C DIR status); empty keeps the dispatched command.
	Command string
	// Tool is the operation identity the bound form selected; empty keeps
	// NativeOperation.Tool. With neither, the owner runs as the catalog
	// command's own host execution, as builtins do.
	Tool string
	// Release frees any admitted resources retained by the prepared invocation
	// across start/approval refusals and owner completion.
	Release func()
	// BoundOnce marks a form bound to running programs. Binding its words
	// again after an approval could name others than the card did.
	BoundOnce bool
	// LaunchesConfined marks a form whose owner starts a confined process; it
	// is admitted with the call's launch capabilities, as an external launch is.
	LaunchesConfined bool
	// ManagedWrite carries a validated deferred managed-secret file write
	// request compiled by a restricted native sink (sed or yq).
	ManagedWrite *tools.FileSecretWriteRequest
}

// BindFileIO captures one directory for source and redirection operations.
type BindFileIO func(*projectpaths.ProgramPaths, tools.CommandOutputAdmission) commandprogram.FileIO

// ProgramOwners binds operations for one program.
type ProgramOwners struct {
	PublishDocument func(context.Context, tools.ToolContext, *toolcontract.ProgramMemory, tools.EditorDocumentPublication) (tools.EditorDocumentApplied, error)
	Natives         map[string]NativeOperation
	BindFileIO      BindFileIO
	// ReviewRead asks about a place that the shell itself looks at, for a
	// wildcard or a file test.
	ReviewRead    projectpaths.ReadReview
	Builtins      func(BuiltinPorts) (builtins map[string]commandprogram.OperationDispatcher, release func(), err error)
	DeclareLaunch func(ctx context.Context, tc tools.ToolContext, executionID, cwd string, argv []string) error
	// SettleInvocation runs once when the foreground has ended. Background jobs
	// write no records, so nothing waits for them, and the command's result
	// states what became of the requests.
	SettleInvocation func(context.Context) error
}

// BuiltinPorts are one program's resources for in-process utility owners.
type BuiltinPorts struct {
	Bindings    NativeBindings
	ToolContext tools.ToolContext
	Memory      *toolcontract.ProgramMemory
	Admission   tooloutput.SpillAdmission
}

// ProgramDispatcher routes each reached simple command: catalog natives bound
// to typed owners go through Executor.InvokeNative, host builtins run in
// process, and every other name launches confined. Each child gets its own
// receipt before admission and keeps its owner's settlement.
type ProgramDispatcher struct {
	run      *programRun
	builtins map[string]commandprogram.OperationDispatcher
	natives  map[string]NativeOperation
	binder   commandprogram.ArgvBinder
	effects  *childEffects
	// publication is the program's document and redirected output writer.
	publication *programPublication
	bindFileIO  BindFileIO
	reviewRead  projectpaths.ReadReview
	// paths is this directory frame; cd moves it and Fork copies it.
	paths         *projectpaths.ProgramPaths
	shared        *dispatchShared
	declareLaunch func(ctx context.Context, tc tools.ToolContext, executionID, cwd string, argv []string) error
}

// dispatchShared is per-program state every forked frame shares.
type dispatchShared struct {
	mu          sync.Mutex
	definitions map[string]toolcontract.OperationDefinition
	rejected    *nativeRejection
	evaluated   map[string]evaluatedChild
	// stopWritten records that a stopped statement's stderr already carries
	// its resource refusal line.
	stopWritten bool
}

// inBackgroundJob reports whether ctx belongs to an asynchronous & job.
func inBackgroundJob(ctx context.Context) bool {
	return ctx != nil && ctx.Value(jobProcessKey{}) != nil
}

// note enriches a refusal with its command and span, and when record is true
// keeps it as the program's first refusal for feedback. A refusal that names
// them already, as one a wait passes on from its job, keeps them.
func (s *dispatchShared) note(operation toolcontract.BoundOperation, cause error, record bool) error {
	reject := toolrejection.AsToolReject(cause)
	if reject == nil {
		return cause
	}
	cause = toolrejection.Restate(cause, enrichProgramReject(reject, operation.Command(), operation.Invocation().Span))
	if record {
		s.mu.Lock()
		if s.rejected == nil || operation.Invocation().Span.StartByte < s.rejected.operation.Invocation().Span.StartByte {
			s.rejected = &nativeRejection{operation: operation, cause: cause}
		}
		s.mu.Unlock()
	}
	return cause
}

// placeRefusal places the refusal of a job another program started at the
// statement that met it: the job's own place is one in that program's text.
func placeRefusal(cause error, at toolcontract.OperationInvocation) error {
	var evaluation *commandprogram.EvaluationRefusal
	if errors.As(cause, &evaluation) {
		placed := *evaluation
		placed.SourceUnitID, placed.Node = at.SourceUnitID, commandsurface.SyntaxLocation{ID: commandsurface.NodeID(at.Identity.NodeID), Span: at.Span}
		return toolrejection.Restate(cause, &placed)
	}
	placed, cause := toolrejection.Amend(cause)
	if placed == nil {
		return cause
	}
	placed.Data["source_unit_id"] = at.SourceUnitID
	placed.Data["source_start_byte"], placed.Data["source_end_byte"] = at.Span.StartByte, at.Span.EndByte
	placed.Data["source_line"], placed.Data["source_column"] = at.Span.Line, at.Span.Column
	return cause
}

// evaluatedChild is a recorded execution the evaluator runs itself.
type evaluatedChild struct {
	child        programChild
	ownerInvoked bool
}

// Fork captures this frame's directory for an isolated frame.
func (d *ProgramDispatcher) Fork(context.Context) (commandprogram.Dispatch, func(), error) {
	fork := *d
	fork.paths = d.paths.Fork()
	return &fork, func() {}, nil
}

// Launch runs a confined external program from this frame's directory.
func (d *ProgramDispatcher) Launch(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (result commandprogram.CallOutcome, err error) {
	// The launch itself checks for a found reference, in its variables too.
	request, _ = publicRequest(request)
	if err := request.Validate(); err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandOperandInvalid), err)
	}
	request, err = d.bindReachedDirectory(request)
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandOperandInvalid), err)
	}
	if err := d.run.supervisor.AdmitChild(ctx); err != nil {
		return commandprogram.Produced(toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectNone}, err)
	}
	if words := externalFields(request.Argv); len(words) > 0 && words[0].Value == "" {
		return d.runEmptyWord(ctx, request, streams)
	}
	result, err = d.invokeExternal(ctx, request, streams)
	if err == nil && result.Producer.Status == 0 && result.HostStop.IsZero() {
		d.run.tc.RecordCheckoutUsed(context.WithoutCancel(ctx), d.paths.Cwd().Abs, request.Invocation.Identity.ExecutionID)
	}
	return result, err
}

// nativeRejection is the first typed owner refusal, kept for program feedback.
type nativeRejection struct {
	operation toolcontract.BoundOperation
	cause     error
}

func (d *ProgramDispatcher) firstRejection() *nativeRejection {
	d.shared.mu.Lock()
	defer d.shared.mu.Unlock()
	return d.shared.rejected
}

// claimStopLine reports whether this caller writes the program's resource
// stop line; a stop is written once, by whichever statement reports it first.
func (d *ProgramDispatcher) claimStopLine() bool {
	if d.shared == nil {
		return true
	}
	d.shared.mu.Lock()
	defer d.shared.mu.Unlock()
	claimed := !d.shared.stopWritten
	d.shared.stopWritten = true
	return claimed
}

// writeStatementRefusal writes a refused statement's shell-voice line.
func (d *ProgramDispatcher) writeStatementRefusal(streams commandprogram.Streams, command string, cause error) {
	if reject := toolrejection.AsToolReject(cause); programResourceRefusal(reject) {
		if streams.Error != nil && d.claimStopLine() {
			writeLimitRefusal(streams.Error, command, "", reject)
		}
		return
	}
	writeRejectRefusal(streams, command, cause)
}

var _ commandprogram.Dispatch = (*ProgramDispatcher)(nil)
var _ commandprogram.NativeGaps = (*ProgramDispatcher)(nil)

// Invoke admits, records, dispatches and settles one child.
func (d *ProgramDispatcher) Invoke(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (result commandprogram.CallOutcome, err error) {
	if err := request.Validate(); err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandOperandInvalid), err)
	}
	request, err = d.bindReachedDirectory(request)
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandOperandInvalid), err)
	}
	if err := d.run.supervisor.AdmitChild(ctx); err != nil {
		return commandprogram.Produced(toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectNone}, err)
	}
	request, refusal := publicRequest(request)
	if resolved, ok, err := commandprogram.ResolveCommand(request.Argv); err == nil && ok && !resolved.ProgramSelector {
		if bound, err := d.binder.Bind(resolved, request.Argv); err == nil && bound.Help {
			request.OperationID, request.EffectMode = resolved.Name, toolcontract.HelpEffectMode
			return d.invokeBuiltin(ctx, resolved, commandprogram.HelpDispatcher(resolved), request, streams)
		}
	}
	spec, native := d.run.commands[request.Argv[0].Value]
	launches := !native || spec.ProgramSelector
	if refusal != nil && !launches {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, refusal, streams))
	}
	if !launches && !prefixCommands[spec.Name] {
		// An in-process owner's processor time is the host's, not its own.
		request.Process.Times.Unmeasured()
	}
	if limit, only := d.run.recordsOnly(ctx); only {
		if !native || !recordsScopeCommand(spec.Name) || d.natives[spec.Name].Prepare == nil && d.builtins[spec.Name] == nil {
			reject := recordsScopeReject(spec.Name, limit)
			return commandprogram.Produced(d.refuseArgv(ctx, spec, request, reject, streams))
		}
	}
	if d.run.programOut != nil && d.run.programOut.HasPendingLanding() && spec.Name != "sqlite3" {
		rootAbs := d.run.tc.ActiveRootPath()
		if rootAbs == "" && len(d.run.tc.Source.Roots) > 0 {
			rootAbs = d.run.tc.Source.Roots[0].Path
		}
		if rootAbs == "" {
			rootAbs = d.paths.Cwd().Abs
		}
		recordPendingLandingReads(d.run.programOut, rootAbs, d.paths.Cwd().Abs, nil, request.Argv.Values()[1:])
	}
	switch {
	case launches:
		result, err = d.invokeExternal(ctx, request, streams)
	case d.natives[spec.Name].Prepare != nil:
		result, err = d.invokeNative(ctx, spec, d.natives[spec.Name], request, streams)
	case spec.PathFrame == toolcontract.PathFrameReviewed:
		result, err = d.invokeNative(ctx, spec, d.pathOperation(spec), request, streams)
	case spec.PathFrame == toolcontract.PathFrameDirect:
		result, err = d.invokeBuiltin(ctx, spec, d.paths, request, streams)
	case d.builtins[spec.Name] != nil:
		result, err = d.invokeBuiltin(ctx, spec, d.builtins[spec.Name], request, streams)
	default:
		return d.refuseUnimplemented(ctx, spec, request, streams)
	}
	if err == nil && result.Producer.Status == 0 && result.HostStop.IsZero() {
		d.run.tc.RecordCheckoutUsed(context.WithoutCancel(ctx), d.paths.Cwd().Abs, request.Invocation.Identity.ExecutionID)
	}
	return result, err
}

func (d *ProgramDispatcher) pathOperation(spec toolcontract.CommandSpecification) NativeOperation {
	return NativeOperation{Tool: spec.Name, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
		bound, err := d.binder.Bind(spec, request.Argv)
		if err != nil {
			return NativePrepared{}, err
		}
		review := bound.Review(spec.Name)
		for _, field := range bound.Operands() {
			path := field.Value
			if spec.Name == "cd" && path == "-" {
				previous, ok := frame.PreviousDirectory()
				if !ok {
					continue
				}
				path = previous
			}
			if spec.Name == "cd" {
				if abs, managed := projectpaths.DatabasePath(frame, path); managed && abs != "" && abs == projectpaths.DatabaseDir(frame.ToolContext()) {
					if review.PathTargets == nil {
						review.PathTargets = []commandprogram.PathTarget{}
					}
					continue
				}
			}
			field.Value = path
			review.PathTargets = append(review.PathTargets, projectpaths.PhysicalTarget(field, false))
		}
		return NativePrepared{Review: review, Tool: spec.Name, Invoke: func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			result, err := frame.Invoke(ctx, request, streams)
			if err == nil && spec.Name == "cd" {
				d.paths.AdoptCwd(frame)
			}
			return result, err
		}}, nil
	}}
}

func (d *ProgramDispatcher) invokeBuiltin(ctx context.Context, spec toolcontract.CommandSpecification, builtin commandprogram.OperationDispatcher, request commandprogram.OperationRequest, streams commandprogram.Streams) (commandprogram.CallOutcome, error) {
	if request.EffectMode == "" {
		request.EffectMode = builtinMode(ctx, spec, builtin, request)
	}
	return d.InvokeEvaluator(ctx, request, streams, func(ctx context.Context, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		if !prefixCommands[spec.Name] {
			// A prefix's nested command notes the job's own process.
			noteJobNative(ctx, request.Argv.Values())
		}
		if commandprogram.CarriesSecretArguments(spec.Name) {
			request = request.WithMarks()
		}
		return builtin.Invoke(ctx, request, streams)
	})
}

// invokeExternal admits one confined launch as its own child through the
// executor's existing approval, detection-pack and policy evaluation, over
// the literal argv and directory it will run with, then launches it once.
func (d *ProgramDispatcher) invokeExternal(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (commandprogram.CallOutcome, error) {
	external := toolcontract.ExternalLaunchForm()
	// A refusal names the command as written, which may reach here without the launch form.
	command := external
	if len(request.Argv) > 0 && request.Argv[0].Value != "" {
		command = request.Argv[0].Value
	}
	if d.run.tc.Source.AskMode {
		reject := tools.AskModeReject("command")
		reject.Data["command"] = command
		reject.Data["reason"] = "external_exec"
		if d.run.sessions != nil {
			sessionID := d.run.tc.ChatSessionID()
			if sessionID == "" {
				sessionID = d.run.tc.Identity.SessionID
			}
			if sess, err := d.run.sessions.Get(ctx, sessionID); err == nil && sess != nil && sess.Mode != "" {
				reject.Data[commandsurface.RejectSessionMode] = string(sess.Mode)
				if sess.Mode == api.SessionModeAgent {
					reject.Data[commandsurface.RejectModeDenied] = true
				}
			}
		}
		if request.Gap != nil {
			if forms := d.nativeForms(ctx, request.Gap); forms != "" {
				reject.Data["expected_form"] = forms
			}
		}
		reject = enrichProgramReject(reject, command, request.Invocation.Span)
		d.writeStatementRefusal(streams, command, reject)
		return commandprogram.Produced(refusedResult(reject.Code), reject)
	}
	spec := d.run.commands[external]
	if limit, only := d.run.recordsOnly(ctx); only {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, recordsScopeReject(command, limit), streams))
	}
	found := foundLaunchReference(request)
	if found && request.Marked != nil {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, foundSecretReference(command), streams))
	}
	argv := externalArgv(request.Argv.Values())
	if len(argv) == 0 {
		return commandprogram.Produced(refusedResult(policycode.CommandOperandInvalid), projectpaths.RefuseArguments(external, spec.Argv))
	}
	if word, ok := externalDatabaseWord(d.paths, request.Argv, argv); ok {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, projectpaths.DatabaseRejection(d.paths, word, projectpaths.DatabaseLaunch), streams))
	}
	if err := d.paths.CheckLaunchFolder(); err != nil {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
	}
	if err := d.paths.CheckDeviceDatabase(ctx, argv); err != nil {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
	}
	definition, err := d.run.externalDefinition()
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.ToolOwnerFailed), err)
	}
	bound, err := d.bindOperation(ctx, definition, spec, spec.Effects[0].Mode, request)
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandNativeFormUnsupported), err)
	}
	cwd, display := d.paths.Cwd(), d.paths.Cwd().DisplayPath
	line := (lycexec.Stage{Name: argv[0], Args: argv[1:]}).CommandLine()
	arguments := externalValueArguments(request, line, display)
	for field, value := range d.run.envelope {
		arguments[field] = value
	}
	if found {
		// The program gets the text that the command read, as it is.
		arguments["resolve_secret_references"] = false
	}
	child, err := d.prepareDefinition(ctx, definition, request, arguments)
	if err != nil {
		return commandprogram.Produced(d.prepareChildFailure(streams, external, request, err))
	}
	defer child.release()
	tracker := &trackingWriter{w: nonNilWriter(streams.Error)}
	if d.run.externalHidden && request.Argv[0].Value == external {
		reject := toolrejection.RejectInvalidArguments(policycode.CommandExternalHidden, map[string]any{"command": external, "program": argv[0], "source_start_byte": request.Invocation.Span.StartByte, "source_end_byte": request.Invocation.Span.EndByte, "source_line": request.Invocation.Span.Line, "source_column": request.Invocation.Span.Column})
		result := refusedResult(policycode.CommandExternalHidden)
		call := commandprogram.CallOutcome{Producer: result}
		return commandprogram.Produced(result, d.settleAndNote(ctx, child, call.Settlement(false), reject, func(record bool) error {
			return d.noteStatementStop(ctx, bound, toolexecution.NativeInvocationResult{Producer: result}, tracker, reject, record)
		}))
	}
	if reject := desktopCaptureRefusal(argv[0], line); reject != nil {
		result := refusedResult(policycode.DesktopCaptureDisallowed)
		call := commandprogram.CallOutcome{Producer: result}
		return commandprogram.Produced(result, d.settleAndNote(ctx, child, call.Settlement(false), reject, func(record bool) error {
			return d.noteStatementStop(ctx, bound, toolexecution.NativeInvocationResult{Producer: result}, tracker, reject, record)
		}))
	}
	effect := toolexecution.NativeEffect{
		Operation: bound, Streams: streams, Inspection: d.run.capture, CheckOutputs: request.CheckOutputAdmission, Check: request.Check,
		// The existing command review, detection and policy read these fields.
		Arguments: arguments,
		Stage:     d.stage(request, definition.ReadOnlyFacts().Identity, argv),
		PrepareReviewed: func(_ context.Context, resolved map[string]any, _ tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
			execution, err := externalResolvedRequest(request, resolved)
			if err != nil {
				return toolexecution.PreparedNativeEffect{}, err
			}
			return toolexecution.PreparedNativeEffect{Operation: bound, InvokeOwner: func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				beginCheckedCommand(ctx, true)
				return d.runProducer(ctx, request, admitted, streams, tracker, func(ctx context.Context, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					observe := func(stage tools.ToolContext, stamped confine.StampedRefusal, hosts []confine.EgressHost, directIPApplied bool) {
						d.recordExternalStage(stage, stamped, hosts, directIPApplied)
						opTrackerFromContext(ctx).addOrigins(evidence.ExternalContentFrom(reachedNetworkURLs(hosts)...))
					}
					if err := d.paths.CheckDeviceDatabase(ctx, externalArgv(execution.Argv.Values())); err != nil {
						reject := toolrejection.AsToolReject(argvRejection(spec, err))
						return refusedResult(reject.Code), reject
					}
					opTrackerFromContext(ctx).addReadableOrigins(d.run.externalReadableOrigins(ctx, cwd.Abs))
					return launchWithInput(ctx, execution, admitted, streams, ExternalStages{Boundary: d.run.launch.boundary, ToolContext: admitted, Cwd: cwd, BaseEnvironment: d.run.launch.environment, ObserveStage: observe, DeclareLaunch: d.declareLaunch, NotStarted: func() { d.noteNotStarted(request) }, window: d.run.window})
				})
			}}, nil
		},
	}
	marker := &invocation.ProgramAdmissionRecorder{Recorder: d.run.recorder, Inputs: d.run.capture}
	launched, runErr := d.run.executor.InvokeNative(ctx, d.run.frame, d.run.surface, d.run.memory, d.run.progress, marker, effect, d.run.tc)
	runErr = d.nameLaunchRefusal(ctx, request, runErr)
	call := launched.Outcome().Checked(runErr)
	settlement := call.Settlement(launched.OwnerInvoked || marker.OwnerStartRecorded)
	return call, d.settleAndNote(ctx, child, settlement, runErr, func(record bool) error {
		return d.noteStatementStop(ctx, bound, launched, tracker, runErr, record)
	})
}

// refuseUnimplemented runs a catalogued name with no host owner here as its
// installed program, recorded as a native gap; without one it refuses.
func (d *ProgramDispatcher) refuseUnimplemented(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest, streams commandprogram.Streams) (commandprogram.CallOutcome, error) {
	if d.installedLaunchable(request) {
		request.Gap = &toolcontract.NativeGap{Command: spec.Name, Code: policycode.CommandNativeFormUnsupported.String()}
		return d.invokeExternal(ctx, request, streams)
	}
	writeHostRefusal(streams, spec.Name, "", policycode.CommandNativeFormUnsupported.String())
	cause := toolrejection.RejectInvalidArguments(policycode.CommandNativeFormUnsupported, map[string]any{"command": spec.Name, "source_start_byte": request.Invocation.Span.StartByte, "source_end_byte": request.Invocation.Span.EndByte, "source_line": request.Invocation.Span.Line, "source_column": request.Invocation.Span.Column})
	child, err := d.prepare(ctx, spec, request, nil)
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandNativeFormUnsupported), joinSettle(cause, err))
	}
	defer child.release()
	result := refusedResult(policycode.CommandNativeFormUnsupported)
	return commandprogram.Produced(result, d.settleAndNote(ctx, child, commandprogram.CallOutcome{Producer: result}.Settlement(false), cause, nil))
}

//nolint:funlen // Linear native operation preparation, review handoff, and execution dispatch.
func (d *ProgramDispatcher) invokeNative(ctx context.Context, spec toolcontract.CommandSpecification, operation NativeOperation, request commandprogram.OperationRequest, streams commandprogram.Streams) (commandprogram.CallOutcome, error) {
	prepareReq := request
	if commandprogram.CarriesSecretArguments(spec.Name) {
		prepareReq = request.WithMarks()
	}
	if spec.ExplicitEnvironment && len(d.run.launch.environment) > 0 && len(prepareReq.Environment) > 0 {
		var explicit []string
		for _, entry := range prepareReq.Environment {
			if !slices.Contains(d.run.launch.environment, entry) {
				explicit = append(explicit, entry)
			}
		}
		prepareReq.Environment = explicit
	}
	prepared, err := operation.Prepare(ctx, d.paths, d, prepareReq)
	if err != nil {
		if limit, only := d.run.recordsOnly(ctx); only {
			// A database that cannot be opened has a refusal of its own.
			if form, _ := recordrelations.LookupRecordsCommandForm(spec.Name); !form.ManagedDatabaseOnly {
				err = recordsScopeReject(spec.Name, limit)
			}
			return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
		}
		if gap := unsupportedForm(spec, err); gap != nil && (operation.Tool != "" || len(operation.Tools) > 0) && d.GapLaunchable(request) {
			request.Gap = gap
			return d.invokeExternal(ctx, request, streams)
		}
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
	}
	if prepared.Release != nil {
		defer prepared.Release()
	}
	if prepared.Command != "" {
		resolved, ok := d.run.catalogCommand(prepared.Command)
		if !ok {
			return commandprogram.Produced(refusedResult(policycode.CommandNativeFormUnsupported), fmt.Errorf("native command %s is not catalogued", prepared.Command))
		}
		spec = resolved
	}
	mode := prepared.Mode
	if mode == "" {
		mode = request.EffectMode
	}
	mode = selectEffectMode(spec, mode)
	if limit, only := d.run.recordsOnly(ctx); only {
		if scopeErr := checkRecordsScopePrepared(ctx, d, spec, mode, request, prepared, limit); scopeErr != nil {
			return commandprogram.Produced(d.refuseArgv(ctx, spec, request, scopeErr, streams))
		}
	}
	if err := checkPhysicalTargets(d.paths, prepared.Review.PathTargets); err != nil {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
	}
	prepared.Review.PathTargets = nativeReviewPathTargets(ctx, d.run.tc, spec.Name, d.paths.Cwd().Abs, prepared.Review.PathTargets)
	if err := d.checkPreparedPolicy(ctx, d.run.tc, spec, mode, request, d.paths.Cwd(), prepared.Review); err != nil {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, err, streams))
	}
	// A tool the registry offers for the command runs as itself, and every
	// other stage runs under its command's own identity: the registry's
	// ProgramStageTool, which the pre-run review also decides each reached
	// stage under. An operation without a tool acts on the program itself.
	tool := prepared.Tool
	if tool == "" {
		tool = operation.Tool
	}
	if tool == "" {
		return d.invokeHosted(ctx, spec, prepared, request, streams, func(ctx context.Context, frame *projectpaths.ProgramPaths) (NativePrepared, error) {
			return operation.Prepare(ctx, frame, d, prepareReq)
		})
	}
	var operationDef toolcontract.OperationDefinition
	if definition, ok := d.run.registry.ProgramStageOperation(tool, spec.Name); ok {
		operationDef = offeredProgramDefinition(tool, definition.Operation, operation.SecretSlots)
	} else if tool == spec.Name {
		var err error
		operationDef, err = toolcontract.CatalogCommandOperation(spec, d.run.catalog.Language.Limits)
		if err != nil {
			return commandprogram.Produced(refusedResult(policycode.CommandPlatformUnavailable), err)
		}
	} else {
		return d.invokeHosted(ctx, spec, prepared, request, streams, func(ctx context.Context, frame *projectpaths.ProgramPaths) (NativePrepared, error) {
			return operation.Prepare(ctx, frame, d, prepareReq)
		})
	}
	if computesOnSecret(spec, operationDef.Facts().Contract, prepared, request) {
		return commandprogram.Produced(d.refuseArgv(ctx, spec, request, toolrejection.RejectInvalidArguments(policycode.SecretReferenceOutsideSink, map[string]any{"field": spec.Name, "secret_place": "builtin_argument"}), streams))
	}
	bound, err := d.bindOperation(ctx, operationDef, spec, mode, request)
	if err != nil {
		return commandprogram.Produced(refusedResult(policycode.CommandNativeFormUnsupported), err)
	}
	review := prepared.Review
	review.OperationID = operationDef.Facts().Identity
	review.PathTargets = nativeReviewPathTargets(ctx, d.run.tc, spec.Name, d.paths.Cwd().Abs, review.PathTargets)
	request.ReviewedInputs, review.Inputs = reviewableInputs(ctx, d.paths, operationDef.Facts().Contract, request)
	tracker := &trackingWriter{w: nonNilWriter(streams.Error)}
	runStreams := streams
	runStreams.Error = tracker
	autoLoopback := prepared.LoopbackPorts
	inputs := d.run.nativeArguments(review.Arguments(), operationDef.Facts().Contract, autoLoopback)
	expectedMode := prepared.Mode
	var disclosed *NativePrepared
	var ownedReleases []func()
	defer func() {
		for i := len(ownedReleases) - 1; i >= 0; i-- {
			ownedReleases[i]()
		}
	}()
	ownRelease := func(rel func()) {
		if rel != nil {
			ownedReleases = append(ownedReleases, sync.OnceFunc(rel))
		}
	}
	stage := d.stage(request, operationDef.Facts().Identity, request.Argv.Values())
	stage.DatabaseBatch = prepared.DatabaseBatch
	effect := toolexecution.NativeEffect{
		Operation: bound, Streams: runStreams, Arguments: inputs, Argv: &review, Inspection: d.run.capture,
		CheckOutputs: request.CheckOutputAdmission, Check: request.Check,
		ManagedWrite: prepared.ManagedWrite, PlacesSecrets: prepared.PlacesSecrets, SecretWriteTools: prepared.SecretWriteTools, Stage: stage,
		ValidateCandidate: func(ctx context.Context, argv []string) (toolcontract.BoundOperation, commandprogram.ArgvReview, []string, bool) {
			return d.validateCandidateAlternative(ctx, request, argv)
		},
		PrepareReviewed: func(ctx context.Context, _ map[string]any, admitted tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
			// The program's directory frame predates this child's approval. Bind
			// the owner again with the admitted context so exact file access is
			// available to the path authority used by the native operation.
			frame, err := d.paths.Rebind(ctx, admitted)
			if err != nil {
				return toolexecution.PreparedNativeEffect{}, err
			}
			var actual NativePrepared
			if disclosed != nil {
				actual = *disclosed
			} else if prepared.BoundOnce {
				actual = prepared
				actual.Review = review
			} else {
				actual, err = operation.Prepare(ctx, frame, d, prepareReq)
				if err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				ownRelease(actual.Release)
				if err := checkPhysicalTargets(frame, actual.Review.PathTargets); err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				actual.Review.OperationID = operationDef.Facts().Identity
				actual.Review.Inputs = review.Inputs
				actual.Review.PathTargets = nativeReviewPathTargets(ctx, admitted, spec.Name, frame.Cwd().Abs, actual.Review.PathTargets)
			}
			actualMode := actual.Mode
			if actualMode == "" {
				actualMode = mode
			}
			if err := d.checkPreparedPolicy(ctx, admitted, spec, actualMode, request, frame.Cwd(), actual.Review); err != nil {
				return toolexecution.PreparedNativeEffect{}, err
			}
			if actual.DatabaseBatch != prepared.DatabaseBatch {
				return toolexecution.PreparedNativeEffect{}, fmt.Errorf("native database batch changed after approval")
			}
			if prepared.DeferredSource && disclosed == nil && !reflect.DeepEqual(actual.Review.PathTargets, review.PathTargets) {
				prior := actual.Review
				prior.PathTargets = review.PathTargets
				if !reflect.DeepEqual(prior, review) || !slices.Equal(actual.LoopbackPorts, prepared.LoopbackPorts) || actual.Tool != prepared.Tool || actual.Command != prepared.Command {
					return toolexecution.PreparedNativeEffect{}, fmt.Errorf("native source binding changed after approval")
				}
				for _, target := range review.PathTargets {
					if !slices.Contains(actual.Review.PathTargets, target) {
						return toolexecution.PreparedNativeEffect{}, fmt.Errorf("native source removed an approved path target")
					}
				}
				newMode := selectEffectMode(spec, actual.Mode)
				newBound, bindErr := d.bindOperation(ctx, operationDef, spec, newMode, request)
				if bindErr != nil {
					return toolexecution.PreparedNativeEffect{}, bindErr
				}
				if actual.RecordSourceRead == nil {
					return toolexecution.PreparedNativeEffect{}, fmt.Errorf("deferred native source has no revision recorder")
				}
				if err := actual.RecordSourceRead(ctx); err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				disclosed = &actual
				review = actual.Review
				expectedMode = actual.Mode
				bound = newBound
				return toolexecution.PreparedNativeEffect{Operation: newBound, DisclosedArgv: &review}, nil
			}
			if !reflect.DeepEqual(actual.Review, review) || !slices.Equal(actual.LoopbackPorts, prepared.LoopbackPorts) || actual.Mode != expectedMode || actual.Tool != prepared.Tool || actual.Command != prepared.Command {
				return toolexecution.PreparedNativeEffect{}, fmt.Errorf("native binding changed after approval")
			}
			return toolexecution.PreparedNativeEffect{Operation: bound, CheckAdmission: actual.CheckAdmission, InvokeOwner: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				if err := d.checkPreparedPolicy(ctx, tc, spec, actualMode, request, frame.Cwd(), actual.Review); err != nil {
					return ownerFailure(err), err
				}
				return d.runProducer(ctx, request, tc, streams, tracker, func(ctx context.Context, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					noteJobNative(ctx, request.Argv.Values())
					return actual.Invoke(ctx, tc, guardInput(request, streams))
				})
			}}, nil
		},
	}
	child, err := d.prepareDefinition(ctx, operationDef, request, inputs)
	if err != nil {
		return commandprogram.Produced(d.prepareChildFailure(streams, spec.Name, request, err))
	}
	defer child.release()
	marker := &invocation.ProgramAdmissionRecorder{Recorder: d.run.recorder, Inputs: d.run.capture}
	native, runErr := d.run.executor.InvokeNative(ctx, d.run.frame, d.run.surface, d.run.memory, d.run.progress, marker, effect, d.run.tc)
	call := native.Outcome().Checked(runErr)
	settlement := call.Settlement(native.OwnerInvoked || marker.OwnerStartRecorded)
	settlement.Conflict = revisionConflict(runErr)
	return call, d.settleAndNote(ctx, child, settlement, runErr, func(record bool) error {
		return d.noteStatementStop(ctx, bound, native, tracker, runErr, record)
	})
}

func (d *ProgramDispatcher) refuseArgv(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest, cause error, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	cause = tools.CommandResourceRejection(cause)
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		result := ownerFailure(cause)
		child, err := d.prepare(ctx, spec, request, nil)
		if err != nil {
			return result, joinSettle(cause, err)
		}
		defer child.release()
		return result, joinSettle(cause, d.settle(ctx, child, commandprogram.CallOutcome{Producer: result}, false))
	}
	rejection := projectpaths.RefineDatabaseAccess(argvRejection(spec, cause), spec.Name, spec.Family)
	reject := toolrejection.AsToolReject(rejection)
	d.writeStatementRefusal(streams, spec.Name, rejection)
	result := refusedResult(reject.Code)
	child, err := d.prepare(ctx, spec, request, nil)
	if err != nil {
		return result, joinSettle(rejection, err)
	}
	defer child.release()
	return result, d.settleAndNote(ctx, child, commandprogram.CallOutcome{Producer: result}.Settlement(false), rejection, nil)
}

type programChild struct {
	id             string
	reference      string
	bound          toolcontract.BoundOperation
	review         toolcontract.ReviewedOperationInputs
	release        func()
	failureHandled bool
}

func (d *ProgramDispatcher) prepareChildFailure(streams commandprogram.Streams, command string, request commandprogram.OperationRequest, cause error) (toolcontract.ProducerResult, error) {
	reject, cause := toolrejection.Amend(cause)
	if reject == nil {
		var limit *toolcontract.ProgramMemoryLimitError
		if errors.As(cause, &limit) {
			reject = toolrejection.RejectInvalidArguments(policycode.CommandLimitExceeded, map[string]any{"command": command, "limit_id": limit.LimitID, "resource_unit": "bytes", "maximum": limit.Maximum, "observed": limit.Observed, "held_bytes": limit.Held, "requested_bytes": limit.Requested, "resource_phase": string(limit.Phase)})
			cause = reject
		}
	}
	if reject != nil {
		reject.Data["command"] = command
		span := request.Invocation.Span
		reject.Data["source_start_byte"], reject.Data["source_end_byte"] = span.StartByte, span.EndByte
		reject.Data["source_line"], reject.Data["source_column"] = span.Line, span.Column
		if spec, ok := d.run.catalogCommand(command); ok {
			cause = projectpaths.RefineDatabaseAccess(cause, spec.Name, spec.Family)
			if refined := toolrejection.AsToolReject(cause); refined != nil {
				reject = refined
			}
		}
		d.writeStatementRefusal(streams, command, cause)
		return refusedResult(reject.Code), cause
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectNone}, cause
	}
	return refusedResult(policycode.CommandOperandInvalid), cause
}

// prepare records a child of a catalog command that has no registered tool.
func (d *ProgramDispatcher) prepare(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest, inputs map[string]any) (programChild, error) {
	definition, err := toolcontract.CatalogCommandOperation(spec, d.run.catalog.Language.Limits)
	if err != nil {
		return programChild{}, err
	}
	var bound toolcontract.BoundOperation
	if len(spec.Effects) > 0 {
		if mode := selectEffectMode(spec, request.EffectMode); mode != "" {
			bound, err = d.bindOperation(ctx, definition, spec, mode, request)
		} else {
			bound, err = toolcontract.BindRefusedStage(definition, request.Invocation, spec.Name)
		}
		if err != nil {
			return programChild{}, err
		}
	}
	if inputs == nil {
		inputs = map[string]any{"operation_id": spec.Name, "argv": request.Argv.Values()}
	}
	child, err := d.prepareDefinition(ctx, definition, request, inputs)
	if err != nil {
		return programChild{}, err
	}
	child.bound = bound
	return child, nil
}

// prepareDefinition retains the expanded inputs and the dynamic child row
// together, before the child is admitted or reaches any owner.
func (d *ProgramDispatcher) prepareDefinition(ctx context.Context, definition toolcontract.OperationDefinition, request commandprogram.OperationRequest, inputs map[string]any) (programChild, error) {
	display, err := request.Statement.DisplayText([]byte(d.run.sourceText(request.Invocation.SourceUnitID)))
	if err != nil {
		return programChild{}, err
	}
	child, err := d.prepareInvocation(ctx, definition, request.Invocation, display, inputs, request.Gap)
	child.failureHandled = request.FailureHandled
	return child, err
}

func (d *ProgramDispatcher) prepareInvocation(ctx context.Context, definition toolcontract.OperationDefinition, invocation toolcontract.OperationInvocation, display string, inputs map[string]any, gap *toolcontract.NativeGap) (programChild, error) {
	return d.prepareInvocationWithOwner(ctx, definition, invocation, display, inputs, gap, nil)
}

func (d *ProgramDispatcher) prepareInvocationWithOwner(ctx context.Context, definition toolcontract.OperationDefinition, invocation toolcontract.OperationInvocation, display string, inputs map[string]any, gap *toolcontract.NativeGap, startOwner *toolcontract.BoundOperation) (programChild, error) {
	prepareCtx := context.WithoutCancel(ctx)
	review, release, err := toolcontract.NewReviewedOperationInputs(prepareCtx, d.run.memory, inputs)
	if err != nil {
		return programChild{}, err
	}
	start := toolcontract.ProgramChildStart{ParentReceiptID: d.run.parentReceipt, Invocation: invocation, Definition: definition, ExpandedInputs: review, Canonical: display, NativeGap: gap}
	if startOwner != nil {
		start.StartOwner = startOwner
		start.ModelToolCallID = d.run.tc.Identity.ToolCallID
	}
	reference, err := d.run.capture.PrepareChild(prepareCtx, start)
	if err != nil {
		release()
		return programChild{}, err
	}
	return programChild{id: invocation.Identity.ExecutionID, reference: reference, review: review, release: release}, nil
}

// start commits the durable owner-start marker for a host-run child.
func (d *ProgramDispatcher) start(ctx context.Context, child programChild) error {
	marker := invocation.ProgramAdmissionRecorder{Recorder: d.run.recorder, Inputs: d.run.capture}
	return marker.BeforeNativeOwner(ctx, child.bound, d.run.tc.Identity.ToolCallID, child.review)
}

func (d *ProgramDispatcher) settle(ctx context.Context, child programChild, call commandprogram.CallOutcome, invoked bool) error {
	return d.settleWith(ctx, child, call.Settlement(invoked))
}

// settleAndNote settles child in the ledger before noting any refusal on the
// program, so feedback never reads an unsettled execution. A background job's
// refusal stays with the job until waited on; any settlement error stays
// visible alongside the refusal.
func (d *ProgramDispatcher) settleAndNote(ctx context.Context, child programChild, settlement toolcontract.ProgramChildSettlement, cause error, note func(record bool) error) error {
	settleErr := d.settleWith(ctx, child, settlement)
	record := settleErr == nil && !inBackgroundJob(ctx)
	var noted error
	if note != nil {
		noted = note(record)
	} else {
		noted = d.shared.note(child.bound, cause, record)
	}
	return joinSettle(noted, settleErr)
}

// settleWith records a child's settlement with its typed receipt facts: the
// job a & statement started and a destination's revision conflict.
func (d *ProgramDispatcher) settleWith(ctx context.Context, child programChild, settlement toolcontract.ProgramChildSettlement) error {
	if settlement.Result.Evidence.Kind == toolcontract.AcceptedUnpublishedWrite {
		settlement.AcceptedRevision = settlement.Result.Evidence.EvidenceRef
	}
	settlement.FailureHandled = settlement.FailureHandled || child.failureHandled
	settlement.DetailReference = child.reference
	if err := d.run.recorder.SettleChild(context.WithoutCancel(ctx), child.id, settlement); err != nil {
		missing := &commandprogram.ResultNotRecorded{ExecutionID: child.id, Result: settlement.Result, Cause: err}
		if child.bound.Publication() == toolcontract.RedirectPublication {
			switch {
			case settlement.PublishedRevision != "":
				missing.Redirect = "written"
			case !settlement.OwnerInvoked:
				missing.Redirect = "withheld"
			default:
				missing.Redirect = "unknown"
			}
		}
		return missing
	}
	return nil
}

func ownerFailure(err error) toolcontract.ProducerResult {
	var domain toolcontract.ProducerFailure
	if errors.As(err, &domain) {
		return domain.ProducerResult()
	}
	result := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}
	if rejected := toolrejection.AsToolReject(err); rejected != nil {
		result.Status, result.Terminal, result.StopCode, result.EffectCertainty = 2, toolcontract.ProducerRefused, rejected.Code, toolcontract.EffectNone
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		result.Terminal = toolcontract.ProducerInterrupted
	}
	return result
}

// catalogCommand resolves an exact catalog name without accepting aliases.
func (r *programRun) catalogCommand(name string) (toolcontract.CommandSpecification, bool) {
	for _, spec := range r.catalog.Commands {
		if spec.Name == name {
			return spec, true
		}
	}
	return toolcontract.CommandSpecification{}, false
}

// commandIndex maps catalog names and single-word aliases.
func commandIndex(catalog toolcontract.LanguageCatalog) map[string]toolcontract.CommandSpecification {
	index := map[string]toolcontract.CommandSpecification{}
	for _, spec := range catalog.Commands {
		index[spec.Name] = spec
		if strings.Contains(spec.Name, " ") {
			continue
		}
		for _, alias := range spec.Aliases {
			index[alias] = spec
		}
	}
	return index
}

func joinSettle(err, settle error) error {
	if settle == nil {
		return err
	}
	if err == nil {
		return settle
	}
	return errors.Join(err, settle)
}

// externalDatabaseWord returns the argv word that addresses the database
// namespace, including a word whose namespace variable was unset.
func externalDatabaseWord(paths *projectpaths.ProgramPaths, fields commandprogram.Fields, argv []string) (string, bool) {
	for _, field := range fields {
		if projectpaths.MissingDatabaseNamespace(field) {
			return field.Value, true
		}
	}
	return projectpaths.DatabaseMentioned(paths, argv)
}

func recordPendingLandingReads(out *tools.ToolInvocationOut, rootAbs, cwdAbs string, targets []commandprogram.PathTarget, args []string) {
	if out == nil {
		return
	}
	cleanRoot := ""
	if rootAbs != "" {
		cleanRoot = filepath.Clean(rootAbs)
	}
	addPath := func(raw string, rels *[]string) {
		p := strings.TrimSpace(raw)
		if p == "" || strings.HasPrefix(p, "-") {
			return
		}
		if !filepath.IsAbs(p) && cwdAbs != "" {
			p = filepath.Join(cwdAbs, p)
		}
		p = filepath.Clean(p)
		if !filepath.IsAbs(p) {
			if p == "." || filepath.IsLocal(p) {
				*rels = append(*rels, filepath.ToSlash(p))
			}
			return
		}
		if cleanRoot == "" {
			return
		}
		rel, err := filepath.Rel(cleanRoot, p)
		if err != nil {
			if evalRoot, err1 := filepath.EvalSymlinks(cleanRoot); err1 == nil {
				if evalTarget, err2 := filepath.EvalSymlinks(filepath.Dir(p)); err2 == nil {
					rel, err = filepath.Rel(evalRoot, filepath.Join(evalTarget, filepath.Base(p)))
				}
			}
		}
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			*rels = append(*rels, filepath.ToSlash(rel))
		}
	}
	var rels []string
	for _, target := range targets {
		if target.Write {
			continue
		}
		addPath(target.Path, &rels)
	}
	for _, arg := range args {
		addPath(arg, &rels)
	}
	out.RecordReadAfterPendingLanding(rels...)
}
