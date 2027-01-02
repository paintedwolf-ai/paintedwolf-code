package commandprogram

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type catalogCommandEntry struct {
	spec  toolcontract.CommandSpecification
	names []string
}

var catalogCommands = sync.OnceValues(func() (map[string][]catalogCommandEntry, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	byWord := make(map[string][]catalogCommandEntry, len(catalog.Commands))
	for _, spec := range catalog.Commands {
		names := strings.Fields(spec.Name)
		if len(names) == 0 {
			continue
		}
		entry := catalogCommandEntry{spec: spec, names: names}
		seen := make(map[string]struct{}, 1+len(spec.Aliases))
		seen[names[0]] = struct{}{}
		byWord[names[0]] = append(byWord[names[0]], entry)
		for _, alias := range spec.Aliases {
			if _, dup := seen[alias]; dup {
				continue
			}
			seen[alias] = struct{}{}
			byWord[alias] = append(byWord[alias], entry)
		}
	}
	return byWord, nil
})

// ResolveCommand binds argv to the longest catalog command whose words prefix it
// ("git status" before "git"). Native names bind first, including unsupported
// option spellings, so a native word never falls back to an installed binary.
func ResolveCommand(argv Fields) (toolcontract.CommandSpecification, bool, error) {
	commands, err := catalogCommands()
	if err != nil {
		return toolcontract.CommandSpecification{}, false, err
	}
	if len(argv) == 0 {
		return toolcontract.CommandSpecification{}, false, nil
	}
	best, words := toolcontract.CommandSpecification{}, 0
	for _, entry := range commands[argv[0].Value] {
		if len(entry.names) > len(argv) || len(entry.names) <= words {
			continue
		}
		if len(entry.names) > 1 {
			b := argvBinding{spec: entry.spec, argv: argv, index: 1, bound: &BoundArgv{}}
			if b.global(entry.names[1:]) != nil {
				continue
			}
		}
		best, words = entry.spec, len(entry.names)
	}
	return best, words > 0, nil
}

func (f *frame) expandWords(ctx context.Context, words []commandsurface.DeferredWord) (Fields, error) {
	if len(words) == 1 {
		return f.state.expander.ExpandFields(ctx, f.scope(), words[0])
	}
	limits := f.state.expander.limits
	var out Fields
	var argv int64
	for _, word := range words {
		fields, err := f.state.expander.ExpandFields(ctx, f.scope(), word)
		if err != nil {
			return nil, err
		}
		for _, field := range fields {
			if argv += int64(len(field.Value)); argv > limits.argvBytes {
				return nil, limits.exceeded("argv_bytes", argv, word.Span)
			}
			if count := int64(len(out) + 1); count > limits.fields {
				return nil, limits.exceeded("expanded_fields", count, word.Span)
			}
			out = append(out, field)
		}
	}
	return out, nil
}

// expanding runs one command's expansion with the statuses of the
// substitutions it reaches retained. A nonzero unit prevents the containing
// command and becomes its status; prevented reports that the command must not
// run. Expansion refusals latch at the word.
func (f *frame) expanding(ctx context.Context, loc commandsurface.SyntaxLocation, expand func(scope *frame) error) (prevented bool, err error) {
	prev := f.substs
	var tracker substitutionStatus
	f.substs = &tracker
	expandErr := expand(f)
	f.substs = prev
	if expandErr != nil {
		return true, f.expansionRefusal(ctx, loc, expandErr)
	}
	if !tracker.hasFailure {
		return false, nil
	}
	admitted := f.state.control.AdmitSubstitution(tracker.failedID, PipelineOutcome{Status: tracker.failed, Complete: true})
	var failure *SubstitutionFailure
	if errors.As(admitted, &failure) {
		return true, f.builtinStatus(loc, "substitution", failure.Status)
	}
	return true, admitted
}

// expansionRefusal latches a typed expansion or variable refusal at its word.
// A failed substitution unit has already latched its own host stop.
func (f *frame) expansionRefusal(ctx context.Context, loc commandsurface.SyntaxLocation, err error) error {
	var substitution *SubstitutionError
	if errors.As(err, &substitution) {
		if _, stopped := f.state.latch.Stop(); !stopped {
			_ = f.state.latch.Record(uuid.NewString(), ownerResult(err), true)
		}
		return err
	}
	return f.stateRefusal(ctx, loc, err)
}

// simple expands one reached simple command and selects its owner. A failed
// substitution prevents the dispatch and leaves its ordinary status.
func (f *frame) simple(ctx context.Context, s commandsurface.Statement, c commandsurface.SimpleCommand) (signal, error) {
	var fields Fields
	var assigns []assignment
	savedIO, swappedIO := f.io, false
	if scope := f.io.scope; scope != nil && scope.statementID == s.ID {
		f.io = scope.base
		swappedIO = true
	}
	prevented, err := f.expanding(ctx, s.SyntaxLocation, func(g *frame) error {
		var err error
		if fields, err = g.expandWords(ctx, c.Words); err == nil {
			assigns, err = expandAssignmentList(ctx, g, c.Assignments)
		}
		return err
	})
	if swappedIO {
		f.io = savedIO
	}
	if prevented || err != nil {
		if scope := f.io.scope; scope != nil && scope.statementID == s.ID {
			scope.prevented = true
		}
		return signal{}, err
	}
	if len(fields) == 0 || EvaluatorBuiltin(fields[0].Value) {
		return (&evaluatorOperation{frame: f, statement: s, fields: fields, assignments: assigns}).invoke(ctx)
	}
	if fn, ok := f.state.functions[fields[0].Value]; ok {
		return signal{}, f.call(ctx, s, fn, fields, assigns)
	}
	if scope := f.io.scope; scope != nil && scope.statementID == s.ID {
		scope.reader, scope.readerStreams = fields, f.io.RequiredEffects()
	}
	return signal{}, f.dispatch(ctx, s, fields, assigns)
}

func prefixAssignmentNames(assigns []assignment) map[string]bool {
	if len(assigns) == 0 {
		return nil
	}
	names := make(map[string]bool, len(assigns))
	for _, a := range assigns {
		if a.name != "" {
			names[a.name] = true
		}
	}
	return names
}

func refuseUnsetCredential(f *frame, s commandsurface.Statement, u UnsetExpansion, prefixNames map[string]bool, expected string) error {
	prefixUnseen := prefixNames[u.Name]
	if prefixUnseen {
		expected = "a bound variable (prefix assignments do not apply to this command's own words)"
	}
	expErr := &ExpansionError{
		Code:                   policycode.SecretVariableUnset,
		Span:                   u.Span,
		Expected:               expected,
		UnsetVariable:          u.Name,
		PrefixAssignmentUnseen: prefixUnseen,
	}
	loc := s.SyntaxLocation
	if u.Span != (toolcontract.SourceSpan{}) {
		loc.Span = u.Span
	}
	return f.refuse(loc, expErr.Code, expErr.Expected, expErr)
}

func checkUnsetCredentialEnvAssignments(f *frame, s commandsurface.Statement, assigns []assignment, prefixNames map[string]bool) error {
	if len(assigns) == 0 || f.e.ports.CredentialEnvKey == nil {
		return nil
	}
	for _, a := range assigns {
		if !f.e.ports.CredentialEnvKey(a.name) || len(a.unset) == 0 {
			continue
		}
		return refuseUnsetCredential(f, s, a.unset[0], prefixNames, "a bound secret variable in a credential environment slot")
	}
	return nil
}

func checkUnsetNativeCredentialSlots(f *frame, s commandsurface.Statement, bound BoundArgv, assigns []assignment) error {
	prefixNames := prefixAssignmentNames(assigns)
	if err := checkUnsetCredentialEnvAssignments(f, s, assigns, prefixNames); err != nil {
		return err
	}
	for _, item := range bound.Items {
		if item.Option == nil || !toolcontract.CommandValueRole(item.Option.ValueRole).Credential {
			continue
		}
		for _, val := range item.Option.Values {
			if unset := val.UnsetExpansions(); len(unset) > 0 {
				return refuseUnsetCredential(f, s, unset[0], prefixNames, "a bound secret variable in a credential slot")
			}
		}
	}
	return nil
}

func checkUnsetExternalCredentialSlots(f *frame, s commandsurface.Statement, fields Fields, assigns []assignment) error {
	prefixNames := prefixAssignmentNames(assigns)
	if err := checkUnsetCredentialEnvAssignments(f, s, assigns, prefixNames); err != nil {
		return err
	}
	if len(fields) <= 1 {
		return nil
	}
	args := fields[1:]
	if len(fields) >= 2 && toolcontract.IsExternalLaunchForm(fields[0].Value) && fields[1].Value == "--" {
		args = fields[2:]
		if len(args) > 0 {
			args = args[1:]
		}
	}
	for i := 0; i < len(args); i++ {
		field := args[i]
		val := field.Value
		if eq := strings.IndexByte(val, '='); eq > 0 && !strings.HasPrefix(val, "-") {
			key := val[:eq]
			if f.e.ports.CredentialEnvKey != nil && f.e.ports.CredentialEnvKey(key) {
				for _, u := range field.UnsetExpansions() {
					if u.Offset >= eq+1 {
						return refuseUnsetCredential(f, s, u, prefixNames, "a bound secret variable in a credential environment slot")
					}
				}
			}
			continue
		}
		if !strings.HasPrefix(val, "--") || val == "--" || f.e.ports.CredentialArgFlag == nil {
			continue
		}
		if eq := strings.IndexByte(val, '='); eq > 2 {
			if f.e.ports.CredentialArgFlag(val[2:eq]) {
				for _, u := range field.UnsetExpansions() {
					if u.Offset >= eq+1 {
						return refuseUnsetCredential(f, s, u, prefixNames, "a bound secret variable in a credential argument slot")
					}
				}
			}
			continue
		}
		if !f.e.ports.CredentialArgFlag(val[2:]) {
			continue
		}
		if i+1 < len(args) && !strings.HasPrefix(args[i+1].Value, "--") {
			i++
			if unset := args[i].UnsetExpansions(); len(unset) > 0 {
				return refuseUnsetCredential(f, s, unset[0], prefixNames, "a bound secret variable in a credential argument slot")
			}
		}
	}
	return nil
}

func (f *frame) predicates() PredicateRuntime {
	return PredicateRuntime{
		Expansion: f.state.expander, Scope: f.scope(), Files: f.state.dispatch.Files().Predicates,
		Memory: f.e.ports.Memory, Patterns: NativePredicatePatterns{Memory: f.e.ports.Memory},
		Secrets: f.e.ports.SecretComparison, Marks: f.e.ports.SecretMarks,
	}
}

func (f *frame) testExpression(ctx context.Context, s commandsurface.Statement, c commandsurface.TestExpression) error {
	// A word that could not be expanded leaves no answer to settle as a status.
	var unexpanded error
	err := f.inProcess(ctx, s, "[[", func(ctx context.Context, inv toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
		res, err := f.predicates().TestExpression(ctx, inv, c)
		var substitution *SubstitutionError
		if errors.As(err, &substitution) {
			unexpanded = f.expansionRefusal(ctx, s.SyntaxLocation, err)
			return ownerResult(err), unexpanded
		}
		if stop, stopped := f.unanswered(ctx, s.SyntaxLocation, err); stopped {
			return ownerResult(err), stop
		}
		return res, err
	})
	if err == nil {
		err = unexpanded
	}
	return err
}

// inProcess runs a native host builtin as its own dynamic execution.
func (f *frame) inProcess(ctx context.Context, s commandsurface.Statement, name string, run func(context.Context, toolcontract.OperationInvocation) (toolcontract.ProducerResult, error)) error {
	child := f.activeHost
	local := false
	if child != nil && child.inv.Identity.NodeID == string(s.ID) && child.inv.SourceUnitID == f.parent.SourceUnitID {
		f.activeHost = nil
	} else {
		var err error
		child, err = f.begin(s.SyntaxLocation, name)
		if err != nil {
			return err
		}
		local = true
	}
	result, err := run(ctx, child.inv)
	if err != nil && result.Validate() != nil {
		result = ownerResult(err)
	}
	if local && !f.failureHandled && !f.errexitIgnored && result.Status != 0 &&
		!(result.Terminal == toolcontract.ProducerCompleted && result.Complete && result.PublicationEligible) &&
		!(f.producerPipe != nil && consumerClosedStream(f.producerPipe, err)) {
		f.e.unrecordedLostFailure.Store(true)
	}
	return f.settle(ctx, child, CallOutcome{Producer: result}, err)
}

// dispatch hands one bound native operation, or a confined external program,
// to its owner. Admission and child receipts happen per call inside the owner.
func (f *frame) dispatch(ctx context.Context, s commandsurface.Statement, fields Fields, assigns []assignment) error {
	spec, native, err := ResolveCommand(fields)
	if err != nil {
		return err
	}
	if native {
		if owner, ok := f.state.dispatch.(OperandRouting); ok && owner.DeviceOperand(spec, fields) {
			spec = toolcontract.CommandSpecification{}
			native = false
		}
	}
	operation := toolcontract.ExternalLaunchForm()
	launches := !native || spec.ProgramSelector
	if native {
		operation = spec.Name
	}
	var bound BoundArgv
	var bindErr error
	if native {
		bound, bindErr = f.e.ports.Binder.Bind(spec, fields)
		if bindErr == nil && !launches {
			if unsetErr := checkUnsetNativeCredentialSlots(f, s, bound, assigns); unsetErr != nil {
				return unsetErr
			}
		}
	}
	if launches {
		if unsetErr := checkUnsetExternalCredentialSlots(f, s, fields, assigns); unsetErr != nil {
			return unsetErr
		}
	}
	if err := f.e.charge(f, s.SyntaxLocation, "child_executions", 1); err != nil {
		return err
	}
	child, err := f.begin(s.SyntaxLocation, operation)
	if err != nil {
		return err
	}
	var gap *toolcontract.NativeGap
	if native && bindErr != nil {
		var argv *ArgvError
		if !errors.As(bindErr, &argv) {
			child.close(ctx)
			return bindErr
		}
		gap = f.nativeGap(ctx, spec, argv, fields, assigns)
		if gap == nil {
			f.hostRefusal(ctx, spec.Name, argv.Word, argv.Expected, argv.Code)
			child.settle(ctx, toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: argv.Code, EffectCertainty: toolcontract.EffectNone}, bindErr)
			refusal := f.refuse(s.SyntaxLocation, argv.Code, argv.Expected, bindErr)
			refusal.Command, refusal.Option, refusal.Form = spec.Name, f.e.ports.SecretMarks.Shown(argv.Word), spec.Argv
			return refusal
		}
		if unsetErr := checkUnsetExternalCredentialSlots(f, s, fields, assigns); unsetErr != nil {
			child.close(ctx)
			return unsetErr
		}
	}
	environment, unresolved, releaseEnvironment, err := f.environment(ctx, assigns)
	if err != nil {
		child.close(ctx)
		return f.expansionRefusal(ctx, s.SyntaxLocation, err)
	}
	defer releaseEnvironment()
	streams := f.streamsFor(s)
	if len(fields) > 0 && fields[0].Value != "" {
		child.displayName = f.e.ports.SecretMarks.Shown(fields[0].Value)
	}
	request := OperationRequest{Wait: f.wait, Invocation: child.inv, OperationID: operation, Statement: s, Argv: fields, Environment: environment, UnresolvedEnvironment: unresolved, Exported: exportedText(f.state.vars.values, f.prefix, assigns), EffectMode: effectMode(spec, native), Pipeline: f.pipelinePosition, Gap: gap, FailureHandled: f.failureHandled || f.errexitIgnored, StreamPreparation: streams,
		Process: ChildProcess{Limits: f.state.limits.pinned(), Times: f.times}, Check: f.judged}
	request.Marks = f.e.ports.SecretMarks
	request.Origins = f.state.vars.taken
	if launches || gap != nil || operation == "printenv" {
		request.Origins = request.Origins.and(f.state.vars.exportedOrigins())
		if len(f.prefix) > 0 {
			request.Origins.Add(f.given)
		}
	}
	if f.producerPipe != nil {
		request.Process.ConsumerClosed = f.producerPipe.rejected
	}
	var call CallOutcome
	if !launches && gap == nil {
		call, err = f.state.dispatch.Invoke(ctx, request, f.io.streams)
		if syncErr := f.syncDirectory(ctx, spec.Name == "cd" && err == nil && call.Producer.Status == 0); syncErr != nil {
			child.settle(ctx, call.Producer, errors.Join(err, syncErr))
			return f.expansionRefusal(ctx, s.SyntaxLocation, syncErr)
		}
	} else {
		if err := f.e.charge(f, s.SyntaxLocation, "concurrent_processes", 1); err != nil {
			child.close(ctx)
			return err
		}
		call, err = f.state.dispatch.Launch(ctx, request, f.io.streams)
		f.e.release("concurrent_processes", 1)
	}
	if inputErr := applyEffectiveInputError(streams.effectiveInput(), &call); inputErr != nil {
		return errors.Join(f.settle(ctx, child, call, errors.Join(err, inputErr)), inputErr)
	}
	return f.settle(ctx, child, call, err)
}

// effectMode names the catalog mode when the command has exactly one; otherwise
// the owner selects it from the bound form.
func effectMode(spec toolcontract.CommandSpecification, native bool) string {
	if native && len(spec.Effects) == 1 {
		return spec.Effects[0].Mode
	}
	return ""
}

// settle records an owner's result. An ordinary failure with a diagnostic stays
// handleable; refusal, interruption, owner stops and invalid results latch and
// return the owner's own error so its rejection code reaches feedback.
func (f *frame) settle(ctx context.Context, child *childRun, call CallOutcome, err error) error {
	result := call.Producer
	f.work.note(result.Bookkeeping)
	var streamLimit *StreamLimitError
	if errors.As(err, &streamLimit) {
		loc := commandsurface.SyntaxLocation{ID: commandsurface.NodeID(child.inv.Identity.NodeID), Span: child.inv.Span}
		refusal := f.refuseLimit(loc, streamLimit.Limit, streamLimit.Observed)
		child.settle(ctx, toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, StopCode: policycode.CommandLimitExceeded, EffectCertainty: result.EffectCertainty}, refusal)
		return refusal
	}
	if invalid := result.Validate(); invalid != nil {
		_ = f.state.latch.Record(child.inv.Identity.ExecutionID, result, true)
		child.settle(ctx, result, errors.Join(err, invalid))
		return errors.Join(err, invalid)
	}
	call = call.Checked(err)
	control := call.Control()
	cause := interruptionCause(ctx, f.producerPipe, control, err)
	consumerClosed := cause == InterruptConsumerClosed && f.producerPipe != nil && f.producerPipe.Completion().Termination == StreamConsumerClosed
	if !consumerClosed {
		var publishReason string
		if !call.OutputPublishable() {
			cmdName := child.displayName
			if cmdName == "" {
				cmdName = child.record.Command
			}
			publishReason = ineligibilityReason(cmdName, result)
		}
		f.publish.markWithReason(call.OutputPublishable(), publishReason)
	}
	f.state.setSinglePipeStatus(result.Status)
	// Preserve an interruption or refusal before closing a child whose receipt failed.
	recordErr := f.state.control.RecordWithCause(child.inv.Identity.ExecutionID, control, true, false, cause)
	child.settle(ctx, result, err)
	if stop, stopped := f.state.latch.Stop(); stopped {
		if stop.ExecutionID == child.inv.Identity.ExecutionID && err != nil {
			return err
		}
		return errors.Join(err, &AdmissionStoppedError{Stop: stop})
	}
	if recordErr == nil && f.producerPipe != nil && errors.Is(err, ErrConsumerClosed) && f.producerPipe.Completion().Termination == StreamConsumerClosed {
		return ErrConsumerClosed
	}
	return recordErr
}

func interruptionCause(ctx context.Context, producerPipe *BytePipe, result toolcontract.ProducerResult, err error) InterruptionCause {
	if result.Terminal != toolcontract.ProducerInterrupted {
		return InterruptProgramStopped
	}
	if ctx.Err() != nil {
		if errors.Is(context.Cause(ctx), ErrConsumerClosed) {
			return InterruptConsumerClosed
		}
		return InterruptProgramStopped
	}
	if producerPipe != nil && consumerClosedStream(producerPipe, err) {
		return InterruptConsumerClosed
	}
	return InterruptProgramStopped
}

func consumerClosedStream(producerPipe *BytePipe, err error) bool {
	if producerPipe != nil && producerPipe.Completion().Termination == StreamConsumerClosed && errors.Is(err, ErrConsumerClosed) {
		return true
	}
	var executor ExecutorClosure
	return errors.As(err, &executor) && executor.ExpectedConsumerClosure()
}

// controlBuiltin implements exit, return, break and continue. A malformed or
// out-of-range operand is an ordinary usage status 2, never modulo wrapping.
func (f *frame) controlBuiltin(s commandsurface.Statement, name string, fields Fields) (signal, error) {
	args := fields.Values()[1:]
	n, ok := f.state.control.Status(), len(args) <= 1
	if ok && len(args) == 1 {
		n, ok = builtinOperand(args[0], name == "exit" || name == "return")
	}
	switch {
	case !ok:
		return signal{}, f.builtinStatus(s.SyntaxLocation, name, 2)
	case name == "exit":
		return signal{}, f.state.control.Exit(n)
	case name == "return":
		if !f.returnable {
			return signal{}, f.builtinStatus(s.SyntaxLocation, name, 2)
		}
		return signal{kind: signalReturn}, f.builtinStatus(s.SyntaxLocation, name, n)
	default:
		levels := 1
		if len(args) == 1 {
			levels = n
		}
		if f.loops == 0 {
			return signal{}, f.builtinStatus(s.SyntaxLocation, name, 2)
		}
		kind := signalBreak
		if name == "continue" {
			kind = signalContinue
		}
		return signal{kind: kind, levels: min(levels, f.loops)}, f.builtinStatus(s.SyntaxLocation, name, 0)
	}
}

// builtinOperand accepts unsigned decimal digits: a status 0..255, or a loop
// count of at least one.
func builtinOperand(value string, status bool) (int, bool) {
	if value == "" || strings.Trim(value, "0123456789") != "" || len(value) > 3 {
		return 0, false
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	if status {
		return n, n <= 255
	}
	return n, n >= 1
}

func (f *frame) unset(s commandsurface.Statement, fields Fields) error {
	args, functions := fields.Values()[1:], false
	if len(args) > 0 && (args[0] == "-v" || args[0] == "-f") {
		functions, args = args[0] == "-f", args[1:]
	}
	for _, name := range args {
		if !VariableName(name) {
			return f.builtinStatus(s.SyntaxLocation, "unset", 2)
		}
	}
	for _, name := range args {
		if functions {
			delete(f.state.functions, name)
		} else {
			f.state.vars.Unset(name)
		}
	}
	return f.builtinStatus(s.SyntaxLocation, "unset", 0)
}

func (f *frame) exportDeclaration(ctx context.Context, s commandsurface.Statement, c commandsurface.EnvironmentDeclaration) error {
	var assigns, names []assignment
	prevented, err := f.expanding(ctx, s.SyntaxLocation, func(g *frame) error {
		var err error
		if assigns, err = expandAssignmentList(ctx, g, c.Assignments); err != nil {
			return err
		}
		for _, word := range c.Words {
			field, err := g.state.expander.ExpandScalarField(ctx, g.scope(), word)
			if err != nil {
				return err
			}
			if name, val, hasValue := strings.Cut(field.Value, "="); hasValue {
				assigns = append(assigns, assignment{loc: word.SyntaxLocation, name: name, value: val, missingFolder: g.state.expander.missingFolder(field.SliceFrom(len(name) + 1))})
			} else {
				names = append(names, assignment{loc: word.SyntaxLocation, name: name})
			}
		}
		return nil
	})
	if prevented || err != nil {
		return err
	}
	if len(assigns) == 0 && len(names) == 1 && names[0].name == "--help" {
		if spec, native, err := ResolveCommand(Fields{{Value: "export"}, {Value: "--help"}}); err == nil && native {
			return f.inProcess(ctx, s, spec.Name, func(context.Context, toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
				return WriteCatalogHelp(spec, f.io.streams.Output)
			})
		}
	}
	all := append(append([]assignment(nil), assigns...), names...)
	for _, a := range all {
		if !VariableName(a.name) {
			return f.builtinStatus(s.SyntaxLocation, "export", 1)
		}
	}
	for _, a := range assigns {
		if err := a.apply(ctx, f.state.vars); err != nil {
			return f.expansionRefusal(ctx, a.loc, err)
		}
	}
	for _, a := range all {
		if err := f.state.vars.Export(ctx, a.name); err != nil {
			return f.expansionRefusal(ctx, a.loc, err)
		}
	}
	return f.builtinStatus(s.SyntaxLocation, "export", 0)
}

// call runs a declared function with invocation-local positional arguments.
// The body shares variables, functions and exit control with its caller.
func (f *frame) call(ctx context.Context, s commandsurface.Statement, fn declaredFunction, fields Fields, assigns []assignment) error {
	decl := fn.decl
	if int64(f.functions+1) > f.e.limits["function_depth"] {
		return f.refuseLimit(s.SyntaxLocation, "function_depth", int64(f.functions+1))
	}
	child, err := f.beginRecorded(ctx, s.SyntaxLocation, decl.Name)
	if err != nil {
		return err
	}
	defer child.close(ctx)
	g := *f
	g.parent, g.positional, g.functions, g.loops, g.returnable = child.inv, fields.Values()[1:], f.functions+1, 0, true
	g.given, g.written = f.state.vars.taken, fn.written
	if len(f.prefix) > 0 {
		g.given = g.given.and(f.given)
	}
	if fn.sourceUnit != "" {
		g.parent.SourceUnitID = fn.sourceUnit
	}
	if fn.unit != "" {
		g.unit = fn.unit
	}
	if len(assigns) > 0 {
		g.prefix = make(map[string]scalarAssignment, len(f.prefix)+len(assigns))
		maps.Copy(g.prefix, f.prefix)
		for _, a := range assigns {
			g.prefix[a.name] = a.scalar()
		}
	}
	_, err = g.statement(ctx, decl.Body)
	result := ordinaryResult(f.state.control.Status())
	if stop, ok := f.state.latch.Stop(); ok {
		result = stop.Result
	}
	child.settle(ctx, result, err)
	if err == nil {
		f.state.setPipeStatus(result.Status)
	}
	return err
}

// setOptions applies set -e/-u/-o errexit/-o nounset and their + forms;
// -o pipefail is the fixed pipeline semantics. Other operands are usage 2.
func (f *frame) setOptions(s commandsurface.Statement, fields Fields) error {
	options := f.state.options
	args := fields.Values()[1:]
	for i := 0; i < len(args); i++ {
		flags, enable := strings.CutPrefix(args[i], "-")
		if !enable {
			flags, _ = strings.CutPrefix(args[i], "+")
		}
		if flags == "" || flags == args[i] {
			return f.builtinStatus(s.SyntaxLocation, "set", 2)
		}
		for _, flag := range flags {
			name := ""
			switch flag {
			case 'e':
				name = "errexit"
			case 'u':
				name = "nounset"
			case 'o':
				if i+1 >= len(args) {
					return f.builtinStatus(s.SyntaxLocation, "set", 2)
				}
				i++
				name = args[i]
			}
			switch {
			case name == "errexit":
				options.errexit = enable
			case name == "nounset":
				options.nounset = enable
			case name == "pipefail" && enable:
			default:
				return f.builtinStatus(s.SyntaxLocation, "set", 2)
			}
		}
	}
	f.state.options = options
	return f.builtinStatus(s.SyntaxLocation, "set", 0)
}

// nativeGap is the gap an unsupported native form becomes when dispatch can
// run the installed program instead; nil keeps the refusal.
func (f *frame) nativeGap(ctx context.Context, spec toolcontract.CommandSpecification, argv *ArgvError, fields Fields, assigns []assignment) *toolcontract.NativeGap {
	if argv.Code.String() != policycode.CommandOptionUnsupported.String() && argv.Code != policycode.CommandNativeFormUnsupported {
		return nil
	}
	gaps, ok := f.state.dispatch.(NativeGaps)
	if !ok {
		return nil
	}
	environment, unresolved, releaseEnvironment, err := f.environment(ctx, assigns)
	if err != nil {
		return nil
	}
	defer releaseEnvironment()
	gap := &toolcontract.NativeGap{Command: spec.Name, Code: argv.Code.String(), Form: argv.Word}
	if !gaps.GapLaunchable(OperationRequest{OperationID: toolcontract.ExternalLaunchForm(), Argv: fields, Environment: environment, UnresolvedEnvironment: unresolved, Gap: gap, StreamPreparation: f.io}) {
		return nil
	}
	return gap
}

// hostRefusal writes a host refusal to the statement's stderr in shell voice.
func (f *frame) hostRefusal(ctx context.Context, command string, form string, expected string, code policycode.Code) {
	if report := f.e.ports.Refusals; report != nil {
		report(ctx, f.io.streams.Error, RefusalReport{Operation: command, Operand: form, Code: code, Expected: expected})
	}
}
