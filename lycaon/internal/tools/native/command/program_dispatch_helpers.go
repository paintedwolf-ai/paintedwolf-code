package command

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var _ commandprogram.NestedCommand = (*ProgramDispatcher)(nil)

// RunNested runs a utility's command operand (env COMMAND) as its own child
// of the parent statement, with exactly the given environment, through the
// same admission and receipts as any reached command.
func (d *ProgramDispatcher) RunNested(ctx context.Context, parent commandprogram.OperationRequest, argv commandprogram.Fields, environment map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	if len(argv) == 0 {
		return refusedResult("COMMAND_OPERAND_INVALID"), fmt.Errorf("nested command requires a program")
	}
	streams.Output = d.syncWriter(streams.Output)
	streams.Error = d.syncWriter(streams.Error)
	entries := make([]string, 0, len(environment))
	for name, value := range environment {
		entries = append(entries, name+"="+value)
	}
	sort.Strings(entries)
	child := commandprogram.NextExecution(parent.Invocation, parent.Invocation.Identity.NodeID, parent.Invocation.Span)
	child.Scope = parent.Invocation.Scope
	request := commandprogram.OperationRequest{Wait: parent.Wait, Invocation: child, OperationID: argv[0].Value, Statement: parent.Statement, Argv: argv, Environment: entries, Process: parent.Process}
	if resolved, ok, err := commandprogram.ResolveCommand(argv); err == nil && ok && resolved.Name != "external" {
		if bound, err := d.binder.Bind(resolved, argv); err == nil && bound.Help {
			request.OperationID = resolved.Name
			return d.Invoke(ctx, request, streams)
		}
	}
	spec, native := d.run.commands[argv[0].Value]
	if !native || spec.Name == "external" {
		request.OperationID = "external"
		return d.Launch(ctx, request, streams)
	}
	request.OperationID = spec.Name
	if !leadingOptionCommand(spec.Name) {
		if _, err := d.binder.Bind(spec, argv); err != nil {
			if gap := unsupportedForm(spec, err); gap != nil && d.GapLaunchable(request) {
				request.Gap = gap
				return d.Launch(ctx, request, streams)
			}
			return d.refuseArgv(ctx, spec, request, err, streams)
		}
	}
	return d.Invoke(ctx, request, streams)
}

func leadingOptionCommand(name string) bool {
	return name == "echo" || name == "printf" || name == "ps" || name == "jobs"
}

func (d *ProgramDispatcher) syncWriter(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return &lockedWriter{mu: &d.shared.mu, w: w}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

var (
	_ commandprogram.ExecutionRecorder   = (*ProgramDispatcher)(nil)
	_ commandprogram.SourceUnitRegistrar = (*ProgramDispatcher)(nil)
)

// RegisterSourceUnit records a reached sourced unit and its static nodes in the
// program ledger and retains its source text for child span display.
func (d *ProgramDispatcher) RegisterSourceUnit(ctx context.Context, _ toolcontract.OperationInvocation, source commandprogram.CapturedSource, plan commandsurface.ProgramSnapshot) error {
	unitID := source.Pin.SourceID
	d.run.setSourceText(unitID, string(source.Bytes))
	if d.run.recorder == nil {
		return nil
	}
	locations := commandsurface.ExecutionLocations(plan.Statements)
	nodes := make([]toolcontract.ProgramNode, 0, len(locations))
	for _, loc := range locations {
		nodes = append(nodes, toolcontract.ProgramNode{ID: string(loc.ID), SourceUnitID: unitID, Span: loc.Span})
	}
	sourceRef := "output:program-source:" + d.run.root.Identity.ProgramID
	return d.run.recorder.RegisterSourceUnit(ctx, d.run.root.Identity.ProgramID, toolcontract.ProgramSource{UnitID: unitID, Pin: source.Pin, DetailReference: sourceRef}, nodes)
}

// BeginExecution records an execution the evaluator runs itself. A catalog
// builtin (true, test, [[, export) also commits its owner-start marker; a
// structural execution (pipeline, group, function, substitution, job,
// redirection) owns no effect of its own.
func (d *ProgramDispatcher) BeginExecution(ctx context.Context, invocation toolcontract.OperationInvocation, command string) error {
	spec, native := d.run.commands[command]
	var (
		definition toolcontract.OperationDefinition
		err        error
	)
	if native {
		definition, err = toolcontract.CatalogCommandOperation(spec, d.run.catalog.Language.Limits)
	} else {
		definition, err = d.structuralDefinition(command)
	}
	if err != nil {
		return err
	}
	display := d.run.sourceText(invocation.SourceUnitID)
	if span := invocation.Span; span.StartByte >= 0 && span.EndByte <= len(display) && span.StartByte <= span.EndByte {
		display = display[span.StartByte:span.EndByte]
	}
	inputs := map[string]any{"operation_id": command}
	invoked := false
	var child programChild
	if native && len(spec.Effects) > 0 {
		bound, bindErr := toolcontract.BindOperation(definition, invocation, spec.Name, spec.Effects[0].Mode, nil)
		if bindErr == nil && d.run.tc.Identity.ToolCallID != "" {
			if prepared, prepErr := d.prepareInvocationWithOwner(ctx, definition, invocation, display, inputs, nil, &bound); prepErr == nil {
				prepared.bound = bound
				child = prepared
				invoked = true
			}
		}
		if !invoked {
			child, err = d.prepareInvocation(ctx, definition, invocation, display, inputs, nil)
			if err != nil {
				return err
			}
			child.bound = bound
			if bindErr != nil {
				err = bindErr
			} else {
				err = d.start(ctx, child)
			}
			if err != nil {
				_ = d.settle(ctx, child, ownerFailure(err), false, "")
				child.release()
				return err
			}
			invoked = true
		}
	} else {
		child, err = d.prepareInvocation(ctx, definition, invocation, display, inputs, nil)
		if err != nil {
			return err
		}
	}
	d.shared.mu.Lock()
	if d.shared.evaluated == nil {
		d.shared.evaluated = map[string]evaluatedChild{}
	}
	d.shared.evaluated[invocation.Identity.ExecutionID] = evaluatedChild{child: child, ownerInvoked: invoked}
	d.shared.mu.Unlock()
	return nil
}

// SettleExecution settles a recorded execution once with the evaluator's record.
func (d *ProgramDispatcher) SettleExecution(ctx context.Context, invocation toolcontract.OperationInvocation, record commandprogram.ChildRecord) error {
	d.shared.mu.Lock()
	entry, ok := d.shared.evaluated[invocation.Identity.ExecutionID]
	delete(d.shared.evaluated, invocation.Identity.ExecutionID)
	d.shared.mu.Unlock()
	if !ok {
		return fmt.Errorf("execution %s was not recorded", invocation.Identity.ExecutionID)
	}
	defer entry.child.release()
	result := record.Result
	if !record.Executed || result.Validate() != nil {
		result = toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}
	}
	if !entry.ownerInvoked && result.EffectCertainty == toolcontract.EffectCompleted {
		// Descendants own their effects; a structural node only aggregates them.
		result.EffectCertainty = toolcontract.EffectUnknown
	}
	return d.settleWith(ctx, entry.child, toolcontract.ProgramChildSettlement{
		Result: result, OwnerInvoked: entry.ownerInvoked, JobHandle: record.JobHandle,
		Conflict: revisionConflict(record.Diagnostic), ConsumerClosedExecutions: record.ConsumerClosedExecutions,
	})
}

var compiledStructuralDefinitions sync.Map

// structuralDefinition compiles one definition per evaluator construct.
func (d *ProgramDispatcher) structuralDefinition(construct string) (toolcontract.OperationDefinition, error) {
	key := "construct " + construct
	if cached, ok := compiledStructuralDefinitions.Load(key); ok {
		return cached.(toolcontract.OperationDefinition), nil
	}
	d.shared.mu.Lock()
	defer d.shared.mu.Unlock()
	if definition, ok := d.shared.definitions[key]; ok {
		return definition, nil
	}
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		return toolcontract.OperationDefinition{}, fmt.Errorf("command contract missing")
	}
	var commands []toolcontract.CommandSpecification
	definition, err := toolcontract.NewOperationDefinition(toolcontract.OperationFacts{
		Identity: "program " + construct, Version: 1, Contract: contract, Arguments: json.RawMessage(`{"type":"object"}`),
		Commands: commands, Resources: d.run.catalog.Language.Limits, ProgressGate: toolcontract.ProgressNotRequired, RejectionContract: "command",
		Streams: toolcontract.StreamContract{Input: "program streams", Output: "program streams", Error: "typed owner rejection; prose is diagnostic", Statuses: map[int]string{0: "aggregate status of the construct"}},
	})
	if err != nil {
		return toolcontract.OperationDefinition{}, err
	}
	if d.shared.definitions == nil {
		d.shared.definitions = map[string]toolcontract.OperationDefinition{}
	}
	d.shared.definitions[key] = definition
	compiledStructuralDefinitions.Store(key, definition)
	return definition, nil
}

var _ commandprogram.FrameRedirections = (*ProgramDispatcher)(nil)

// Redirections binds redirect targets from this frame's current directory.
func (d *ProgramDispatcher) Redirections() (commandprogram.InputRedirection, commandprogram.OutputPublication) {
	if d.redirections == nil {
		return nil, nil
	}
	forkPaths := d.paths.Fork()
	in, out := d.redirections(forkPaths, d.outputAdmission())
	return d.wrapInputRedirection(in, forkPaths), d.wrapOutputPublication(out, forkPaths)
}

// NativeBindings reports whether a program binds a name to a native owner.
type NativeBindings interface {
	NativeBound(name string) bool
	BaseEnvironment() []string
}

// NativeBound reports whether dispatch reaches a native owner for name:
// evaluator built-ins and every catalog command with a wired owner.
func (d *ProgramDispatcher) NativeBound(name string) bool {
	if commandprogram.EvaluatorBuiltin(name) {
		return true
	}
	spec, native := d.run.commands[name]
	if !native || spec.Name == "external" {
		return spec.Name == "external"
	}
	return d.natives[spec.Name].Prepare != nil || pathCommands[spec.Name] || d.builtins[spec.Name] != nil
}

func (d *ProgramDispatcher) BaseEnvironment() []string {
	return d.run.baseEnv
}

type trackingWriter struct {
	w     io.Writer
	wrote bool
}

func (t *trackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.wrote = true
	}
	return t.w.Write(p)
}

// markingWriter records on tracker that the producer wrote, while writing to
// the stream the producer was given. That stream may already route through
// tracker, so tracker itself is never rewired to it.
type markingWriter struct {
	w       io.Writer
	tracker *trackingWriter
}

func (m markingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		m.tracker.wrote = true
	}
	return m.w.Write(p)
}

func selectEffectMode(spec toolcontract.CommandSpecification, requested string) string {
	for _, effect := range spec.Effects {
		if effect.Mode == requested && requested != "" {
			return requested
		}
	}
	if len(spec.Effects) > 0 {
		return spec.Effects[0].Mode
	}
	return ""
}

// programPublicationTool is offered to programs with its structured
// definition, because accepted document publication binds that definition.
const programPublicationTool = "write"

// offeredProgramDefinition is the exact definition a program surface offers
// for a registered tool, so a child bound through it passes surface admission.
func offeredProgramDefinition(tool string, definition toolcontract.OperationDefinition, secretSlots []string) toolcontract.OperationDefinition {
	if tool == programPublicationTool {
		return definition
	}
	return programOperationDefinition(definition, secretSlots)
}

// programDefinitions maps a registered definition's digest and the command
// form's reference slots to its program form. Definitions are immutable, so
// each derivation runs once.
var programDefinitions sync.Map

func programOperationDefinition(definition toolcontract.OperationDefinition, secretSlots []string) toolcontract.OperationDefinition {
	key := definition.Digest()
	if len(secretSlots) > 0 {
		key += "\x00" + strings.Join(secretSlots, "\x00")
	}
	if cached, ok := programDefinitions.Load(key); ok {
		return cached.(toolcontract.OperationDefinition)
	}
	facts := definition.Facts()
	// A command child retains its structured owner's identity, while the
	// enclosing command may request file authority for that child's paths.
	// These two capabilities are carried only on this program definition.
	facts.Contract.Capabilities |= toolcontract.CapabilityReadPath | toolcontract.CapabilityWriteRoot
	if facts.ProgressGate != toolcontract.ProgressNotRequired {
		facts.ProgressGate = toolcontract.ProgressNotRequired
	}
	// A command form's argv has no structured slots of its own; it names
	// where its record carries references.
	if len(secretSlots) > 0 {
		facts.Contract.SecretReferenceArgs = slices.Clone(secretSlots)
	}
	updated, err := toolcontract.NewOperationDefinition(facts)
	if err != nil {
		return definition
	}
	programDefinitions.Store(key, updated)
	return updated
}

func (d *ProgramDispatcher) childEffectSet(ctx context.Context, spec toolcontract.CommandSpecification, mode string, request commandprogram.OperationRequest) *toolcontract.CommandEffects {
	requiresBound := false
	for _, effect := range spec.Effects {
		if effect.Mode == mode && slices.Contains(effect.Requires, "bound-child-effect-set") {
			requiresBound = true
			break
		}
	}
	var effects toolcontract.CommandEffects
	if requiresBound {
		effects = d.boundChildEffects(ctx, spec, request)
	}
	if request.StreamPreparation != nil {
		effects |= request.StreamPreparation.RequiredEffects()
	}
	if effects == 0 {
		return nil
	}
	return &effects
}

// boundChildEffects is the effect set of the command a dispatcher runs, so the
// outer preflight reviews what the child will do. A child it cannot classify
// counts as every effect.
func (d *ProgramDispatcher) boundChildEffects(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest) toolcontract.CommandEffects {
	readonly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	childArgv, dispatches := childArgv(d.binder, spec, request.Argv)
	if !dispatches {
		return readonly
	}
	if len(childArgv) == 0 {
		return readonly
	}
	return d.commandEffects(ctx, childArgv, 0)
}

// childArgv is the command line a dispatching utility runs; dispatches is false
// for a utility that runs none.
func childArgv(binder commandprogram.ArgvBinder, spec toolcontract.CommandSpecification, argv commandprogram.Fields) ([]string, bool) {
	switch spec.Name {
	case "xargs":
		if bound, err := binder.Bind(spec, argv); err == nil {
			return bound.Operands().Values(), true
		}
		return nil, true
	case "env":
		if bound, err := binder.Bind(spec, argv); err == nil {
			for i, op := range bound.Operands() {
				if idx := strings.IndexByte(op.Value, '='); idx <= 0 {
					return bound.Operands()[i:].Values(), true
				}
			}
		}
		return nil, true
	case "git":
		// Global options end at the subcommand, which resolves as a two-word
		// command the way dispatch resolves it.
		if bound, err := binder.Bind(spec, argv); err == nil && len(bound.Operands()) > 0 {
			return append([]string{"git"}, bound.Operands().Values()...), true
		}
		return nil, false
	case "find":
		values := argv.Values()
		for i := 1; i < len(values); i++ {
			if values[i] == "-exec" && i+1 < len(values) {
				return values[i+1:], true
			}
		}
		return nil, true
	}
	return nil, false
}

// maxChildDepth bounds dispatchers nested in dispatchers (env FOO=1 xargs ...).
const maxChildDepth = 4

// commandEffects is what argv's command will do: the mode its owner selects
// for argv, or the union across its modes when no owner can say from argv
// alone. A dispatcher contributes its own child's effects, and a child that
// needs a nested command it does not name counts as every effect.
func (d *ProgramDispatcher) commandEffects(ctx context.Context, argv []string, depth int) toolcontract.CommandEffects {
	every, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress)
	spec, ok := d.childSpec(argv)
	if !ok || depth >= maxChildDepth {
		return every
	}
	if spec.Name == "external" {
		external, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
		return external
	}
	effects := spec.Effects
	if len(effects) == 0 {
		return every
	}
	if mode, known := d.childMode(ctx, spec, argv); known {
		effects = slices.DeleteFunc(slices.Clone(effects), func(effect toolcontract.EffectRequirement) bool { return effect.Mode != mode })
		if len(effects) == 0 {
			return every
		}
	}
	var union toolcontract.CommandEffects
	for _, effect := range effects {
		var child *toolcontract.CommandEffects
		if slices.Contains(effect.Requires, "bound-child-effect-set") {
			nested, dispatches := childArgv(d.binder, spec, valueFields(argv))
			switch {
			case !dispatches:
				return every
			case len(nested) == 0:
				continue
			}
			set := d.commandEffects(ctx, nested, depth+1)
			child = &set
		}
		compiled, err := effect.CommandEffects(child)
		if err != nil {
			return every
		}
		union |= compiled
	}
	if union == 0 {
		readonly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
		return readonly
	}
	return union
}

// childMode is the mode argv's owner selects, asked of the native owner's
// selector or a builtin's own mode choice.
func (d *ProgramDispatcher) childMode(ctx context.Context, spec toolcontract.CommandSpecification, argv []string) (string, bool) {
	if len(spec.Effects) == 1 {
		return spec.Effects[0].Mode, true
	}
	fields := valueFields(argv)
	if native := d.natives[spec.Name]; native.SelectMode != nil {
		return native.SelectMode(ctx, fields)
	}
	if builtin, ok := d.builtins[spec.Name].(interface {
		EffectMode(context.Context, commandprogram.OperationRequest) string
	}); ok {
		mode := builtin.EffectMode(ctx, commandprogram.OperationRequest{OperationID: spec.Name, Argv: fields})
		return mode, mode != ""
	}
	return "", false
}

func valueFields(values []string) commandprogram.Fields {
	fields := make(commandprogram.Fields, len(values))
	for i, value := range values {
		fields[i] = commandprogram.Field{Value: value}
	}
	return fields
}

// childSpec resolves a child's command the way dispatch does: a two-word
// operation such as "git push" before its one-word family.
func (d *ProgramDispatcher) childSpec(argv []string) (toolcontract.CommandSpecification, bool) {
	if len(argv) == 0 {
		return toolcontract.CommandSpecification{}, false
	}
	if len(argv) > 1 {
		if spec, ok := d.run.commands[argv[0]+" "+argv[1]]; ok {
			return spec, true
		}
	}
	spec, ok := d.run.commands[argv[0]]
	return spec, ok
}

// revisionConflict is a COMMAND_REVISION_CONFLICT refusal's typed facts: the
// destination path and its expected and observed revisions.
func revisionConflict(err error) *toolcontract.RevisionConflict {
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != "COMMAND_REVISION_CONFLICT" {
		return nil
	}
	path, _ := reject.Data["path"].(string)
	expected, _ := reject.Data["expected_revision"].(string)
	observed, _ := reject.Data["observed_revision"].(string)
	if path == "" || expected == "" || observed == "" || expected == observed {
		return nil
	}
	return &toolcontract.RevisionConflict{Path: path, ExpectedRevision: expected, ObservedRevision: observed}
}

func programResourceRefusal(reject *toolrejection.ToolReject) bool {
	if reject == nil {
		return false
	}
	switch reject.Code {
	case "COMMAND_LIMIT_EXCEEDED", "GREP_MATCH_BUDGET", "JQ_INPUT_TOO_LARGE":
		return true
	default:
		return false
	}
}

func enrichProgramReject(reject *toolrejection.ToolReject, defaultCommand string, defaultSpan toolcontract.SourceSpan) {
	if reject == nil {
		return
	}
	if reject.Data == nil {
		reject.Data = map[string]any{}
	}
	if _, ok := reject.Data["tool"]; !ok {
		reject.Data["tool"] = "command"
	}
	cmd := firstStringFact(reject.Data, "command", "native_command", "operation")
	if cmd == "" {
		cmd = defaultCommand
	}
	if cmd == "" {
		cmd = "command"
	}
	reject.Data["command"] = cmd
	word := firstStringFact(reject.Data, "word", "path", "operand", "job", "signal", "pattern")
	if word != "" {
		reject.Data["word"] = word
	}
	line := firstIntFact(reject.Data, defaultSpan.Line, "source_line", "operation_source_line")
	col := firstIntFact(reject.Data, defaultSpan.Column, "source_column", "operation_source_column")
	if line < 1 {
		line = 1
	}
	if col < 1 {
		col = 1
	}
	reject.Data["source_line"] = line
	reject.Data["source_column"] = col
	if _, ok := reject.Data["source_start_byte"]; !ok {
		reject.Data["source_start_byte"] = defaultSpan.StartByte
	}
	if _, ok := reject.Data["source_end_byte"]; !ok {
		reject.Data["source_end_byte"] = defaultSpan.EndByte
	}
}

func firstStringFact(data map[string]any, keys ...string) string {
	for _, key := range keys {
		if val, _ := data[key].(string); val != "" {
			return val
		}
	}
	return ""
}

func firstIntFact(data map[string]any, fallback int, keys ...string) int {
	for _, key := range keys {
		switch v := data[key].(type) {
		case int:
			if v > 0 {
				return v
			}
		case int64:
			if v > 0 {
				return int(v)
			}
		case float64:
			if v > 0 {
				return int(v)
			}
		}
	}
	return fallback
}

type preLaunchCheckKey struct{}

// WithPreLaunchCheck attaches a revalidation hook to ctx that runs after
// approval resumes and before any stage owner launches.
func WithPreLaunchCheck(ctx context.Context, check func() error) context.Context {
	if check == nil {
		return ctx
	}
	prev, _ := ctx.Value(preLaunchCheckKey{}).(func() error)
	if prev == nil {
		return context.WithValue(ctx, preLaunchCheckKey{}, check)
	}
	return context.WithValue(ctx, preLaunchCheckKey{}, func() error {
		if err := prev(); err != nil {
			return err
		}
		return check()
	})
}

func runPreLaunchChecks(ctx context.Context, stageCheck func() error) error {
	if ctxCheck, _ := ctx.Value(preLaunchCheckKey{}).(func() error); ctxCheck != nil {
		if err := ctxCheck(); err != nil {
			return err
		}
	}
	if stageCheck != nil {
		return stageCheck()
	}
	return nil
}

func rebindReviewedFrame(ctx context.Context, paths *projectpaths.ProgramPaths, admitted tools.ToolContext) (*projectpaths.ProgramPaths, error) {
	if err := runPreLaunchChecks(ctx, nil); err != nil {
		return nil, err
	}
	return paths.Rebind(ctx, admitted)
}

func prepareProgramCatalogAndMemory() (toolcontract.LanguageCatalog, map[string]toolcontract.CommandSpecification, *toolcontract.ProgramMemory, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return toolcontract.LanguageCatalog{}, nil, nil, err
	}
	commands, err := compiledCommandIndex()
	if err != nil {
		return toolcontract.LanguageCatalog{}, nil, nil, err
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return toolcontract.LanguageCatalog{}, nil, nil, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return toolcontract.LanguageCatalog{}, nil, nil, err
	}
	return catalog, commands, memory, nil
}
