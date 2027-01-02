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

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var _ commandprogram.NestedCommand = (*ProgramDispatcher)(nil)

// RunNested runs a utility's command operand (env COMMAND) as its own child
// of the parent statement, with exactly the given environment, through the
// same admission and receipts as any reached command.
func (d *ProgramDispatcher) RunNested(ctx context.Context, parent commandprogram.OperationRequest, argv commandprogram.Fields, environment map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	if len(argv) == 0 {
		return refusedResult(policycode.CommandOperandInvalid), fmt.Errorf("nested command requires a program")
	}
	// Shared destinations serialize writes. A write can block while another
	// child needs dispatch state to record a refusal or finish.
	request := nestedRequest(parent, argv, environment)
	// Its words come from what the parent was given and has read.
	request.Origins = commandprogram.ContentOrigins(opTrackerFromContext(ctx).readOrigins())
	nested := func(call commandprogram.CallOutcome, err error) (toolcontract.ProducerResult, error) {
		return call.Checked(err).Control(), err
	}
	request.ReviewedInputs = nil
	if resolved, ok, err := commandprogram.ResolveCommand(argv); err == nil && ok && !resolved.ProgramSelector {
		if bound, err := d.binder.Bind(resolved, argv); err == nil && bound.Help {
			request.OperationID = resolved.Name
			return nested(d.Invoke(ctx, request, streams))
		}
	}
	spec, native := d.run.commands[argv[0].Value]
	if !native || spec.ProgramSelector {
		request.OperationID = toolcontract.ExternalLaunchForm()
		return nested(d.Launch(ctx, request, streams))
	}
	request.OperationID = spec.Name
	if !leadingOptionCommand(spec.Name) {
		if _, err := d.binder.Bind(spec, argv); err != nil {
			if gap := unsupportedForm(spec, err); gap != nil && d.GapLaunchable(request) {
				request.Gap = gap
				return nested(d.Launch(ctx, request, streams))
			}
			return d.refuseArgv(ctx, spec, request, err, streams)
		}
	}
	return nested(d.Invoke(ctx, request, streams))
}

// nestedRequest leaves Nested for bindReachedDirectory in the child frame.
// The effect mode and gap come from the child argv. The child writes to the
// prepared streams. A variable keeps its lost reserved folder only while
// the child inherits the parent's value unchanged.
func nestedRequest(parent commandprogram.OperationRequest, argv commandprogram.Fields, environment map[string]string) commandprogram.OperationRequest {
	entries := make([]string, 0, len(environment))
	for name, value := range environment {
		entries = append(entries, name+"="+value)
	}
	sort.Strings(entries)
	inherited := environmentMap(parent.Environment)
	var unresolved []string
	for _, name := range parent.UnresolvedEnvironment {
		if value, ok := environment[name]; ok && value == inherited[name] {
			unresolved = append(unresolved, name)
		}
	}
	child := commandprogram.NextExecution(parent.Invocation, parent.Invocation.Identity.NodeID, parent.Invocation.Span)
	child.Scope = parent.Invocation.Scope
	// A prefix passes its marks on; another parent only knows what it stated.
	stated := parent.StatedSecrets
	if commandprogram.CarriesSecretArguments(parent.Argv[0].Value) {
		stated = nil
	}
	return commandprogram.OperationRequest{Wait: parent.Wait, Invocation: child, OperationID: argv[0].Value, Statement: parent.Statement, Argv: argv,
		Environment: entries, UnresolvedEnvironment: unresolved, Exported: parent.Exported, EffectMode: "", Pipeline: parent.Pipeline, Gap: nil, Nested: nil, StreamPreparation: nil, ReviewedInputs: parent.ReviewedInputs, Process: parent.Process, Check: parent.Check, Marks: parent.Marks, StatedSecrets: stated}
}

// stage is what admission, policy and detection read about one execution.
func (d *ProgramDispatcher) stage(request commandprogram.OperationRequest, operation string, argv []string) toolcontract.ExecutionStage {
	assignments := request.Exported
	if command, ok := request.Statement.Command.(commandsurface.SimpleCommand); ok {
		assignments = strings.TrimSpace(assignments + " " + command.AssignmentText)
	}
	return toolcontract.ExecutionStage{ExecutionID: request.Invocation.Identity.ExecutionID, OperationID: operation, Argv: argv,
		Directory: d.paths.Cwd().Abs, Assignments: assignments, Pipeline: request.Pipeline}
}

func leadingOptionCommand(name string) bool {
	return name == "echo" || name == "printf" || name == "ps" || name == "jobs"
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
	sourceRef := invocation.ProgramSourceReference(d.run.root.Identity.ProgramID)
	return d.run.recorder.RegisterSourceUnit(ctx, d.run.root.Identity.ProgramID, toolcontract.ProgramSource{UnitID: unitID, Pin: source.Pin, DetailReference: sourceRef}, nodes)
}

// ReachNode records in the program ledger that a run came to a statement or a
// part of one.
func (d *ProgramDispatcher) ReachNode(ctx context.Context, node commandsurface.NodeID) error {
	if d.run.recorder == nil {
		return nil
	}
	return d.run.recorder.ReachNode(context.WithoutCancel(ctx), d.run.root.Identity.ProgramID, string(node))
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
				err = joinSettle(err, d.settle(ctx, child, commandprogram.CallOutcome{Producer: ownerFailure(err)}, false))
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
	settlement := commandprogram.CallOutcome{Producer: result}.Checked(record.Diagnostic).Settlement(entry.ownerInvoked)
	settlement.JobHandle = record.JobHandle
	settlement.Conflict = revisionConflict(record.Diagnostic)
	settlement.ConsumerClosedExecutions = record.ConsumerClosedExecutions
	settlement.FailureHandled = record.FailureHandled
	return d.settleWith(ctx, entry.child, settlement)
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
		Identity: toolcontract.ProgramConstructOperation(construct), Version: 1, Contract: contract, Arguments: json.RawMessage(`{"type":"object"}`),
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

// newProgramDispatcher wires a program's root dispatcher to the collaborators
// it owns: child effect classification and publication of its own writes.
func newProgramDispatcher(run *programRun, builtins map[string]commandprogram.OperationDispatcher, natives map[string]NativeOperation, paths *projectpaths.ProgramPaths, owners ProgramOwners) *ProgramDispatcher {
	binder := commandprogram.CatalogBinder{}
	dispatcher := &ProgramDispatcher{run: run, builtins: builtins, natives: natives, binder: binder, paths: paths, shared: &dispatchShared{}, bindFileIO: owners.BindFileIO, reviewRead: owners.ReviewRead, declareLaunch: owners.DeclareLaunch,
		effects: &childEffects{binder: binder, commands: run.commands, natives: natives, builtins: builtins}}
	dispatcher.publication = &programPublication{run: run, children: dispatcher}
	return dispatcher
}

// Files supplies the evaluator's view of this directory frame. Wildcards
// follow cd in the frame, while prepared redirects retain the reached path.
func (d *ProgramDispatcher) Files() commandprogram.FrameFiles {
	files := commandprogram.FrameFiles{
		Globs: projectpaths.GlobFiles{Paths: d.paths, CheckRead: func(ctx context.Context, path string) error {
			return d.run.checkFile(ctx, d.paths, "glob", path, false)
		}, Review: d.reviewRead},
		Predicates: framePredicates{paths: d.paths, run: d.run, review: d.reviewRead},
	}
	if d.bindFileIO != nil {
		paths := d.paths.Fork()
		bound := d.bindFileIO(paths, d.publication.admission())
		files.Input = d.publication.wrapInput(bound.Input, paths, d.inputUse)
		files.Publication = d.publication.wrapOutput(bound.Publication, paths)
		if bound.Sources != nil {
			files.Sources = scopedSource{bound.Sources, paths, d.run}
		}
	}
	return files
}

func (run *programRun) recordsOnly(ctx context.Context) (limit toolexecution.RecordsLimit, only bool) {
	if run == nil || run.executor == nil {
		return toolexecution.RecordsLimit{}, false
	}
	return run.executor.Metadata.ProfileCommandScope(ctx, run.tc)
}

// File operations performed by the evaluator do not pass through native
// command dispatch. Check the invocation and the live profile at each use.
func (run *programRun) checkFile(ctx context.Context, paths *projectpaths.ProgramPaths, command, path string, write bool) error {
	if limit, only := run.recordsOnly(ctx); only && (write || !isAdmittedSkillPath(ctx, paths, path)) {
		return recordsScopeReject(command, limit)
	}
	return nil
}

func recordsScopeCommand(name string) bool {
	_, ok := recordrelations.LookupRecordsCommandForm(name)
	return ok
}

func recordsScopeReject(cmd string, limit toolexecution.RecordsLimit) *toolrejection.ToolReject {
	// A command this scope knows was refused for its form; any other is refused whole.
	known := recordsScopeCommand(cmd)
	return &toolrejection.ToolReject{
		Code: policycode.CommandRecordsNotAvailable,
		Data: map[string]any{
			"command":                      cmd,
			"records_command_refused":      !known,
			"records_command_form_refused": known,
			"records_kind":                 string(recordrelations.RootKind),
			"records_reader":               limit.Reader,
			"records_without_folder":       limit.WithoutFolder,
		},
		NoFallback: true,
	}
}

func isAdmittedSkillPath(ctx context.Context, paths *projectpaths.ProgramPaths, raw string) bool {
	if paths == nil || strings.TrimSpace(raw) == "" {
		return false
	}
	skillRoots := paths.ToolContext().Files.ReadRoots
	if len(skillRoots) == 0 {
		return false
	}
	bound, err := paths.Bind(ctx, raw, false)
	if err != nil || bound.Null || strings.TrimSpace(bound.Resolved.Abs) == "" {
		return false
	}
	canonicalTarget := fspath.CanonicalPath(bound.Resolved.Abs)
	for _, root := range skillRoots {
		canonicalRoot := fspath.CanonicalPath(root)
		if canonicalRoot != "" && confine.PathAtOrUnder(canonicalTarget, canonicalRoot) {
			return true
		}
	}
	return false
}

func checkRecordsScopePrepared(
	ctx context.Context,
	d *ProgramDispatcher,
	spec toolcontract.CommandSpecification,
	mode string,
	request commandprogram.OperationRequest,
	prepared NativePrepared,
	limit toolexecution.RecordsLimit,
) error {
	form, ok := recordrelations.LookupRecordsCommandForm(spec.Name)
	if !ok {
		return recordsScopeReject(spec.Name, limit)
	}
	if form.ManagedDatabaseOnly {
		if d.DeviceOperand(spec, request.Argv) || mode != "query" {
			return recordsScopeReject(spec.Name, limit)
		}
		return nil
	}
	if form.RequireQuietFlag {
		bound, err := d.binder.Bind(spec, request.Argv)
		if err != nil {
			return recordsScopeReject(spec.Name, limit)
		}
		if len(bound.Options("-n")) == 0 || len(bound.Options("-i")) > 0 || len(bound.Options("-I")) > 0 ||
			mode == "-i" || mode == "w-files" || mode == "w-command" {
			return recordsScopeReject(spec.Name, limit)
		}
	}
	if form.SkillReadOnlyTargets {
		for _, target := range prepared.Review.PathTargets {
			if target.Write || !isAdmittedSkillPath(ctx, d.paths, target.Path) {
				return recordsScopeReject(spec.Name, limit)
			}
		}
	}
	return nil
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
	if !native || spec.ProgramSelector {
		return spec.ProgramSelector
	}
	return d.natives[spec.Name].Prepare != nil || spec.PathFrame != "" || d.builtins[spec.Name] != nil
}

func (d *ProgramDispatcher) BaseEnvironment() []string {
	return d.run.launch.environment
}

// trackingWriter records what a statement's stderr already carries.
type trackingWriter struct {
	w     io.Writer
	wrote bool
	// reported is set once the statement's failure has its own line.
	reported bool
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

// selectEffectMode is the declared mode an owner requested, or the command's
// one mode. A command with several modes and no declared request selects
// none, so binding refuses it rather than classing it as one of them.
func selectEffectMode(spec toolcontract.CommandSpecification, requested string) string {
	if _, ok := spec.Effect(requested); ok {
		return requested
	}
	if len(spec.Effects) == 1 {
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

// bindOperation binds the reached operation with what the children it runs do.
func (d *ProgramDispatcher) bindOperation(ctx context.Context, definition toolcontract.OperationDefinition, spec toolcontract.CommandSpecification, mode string, request commandprogram.OperationRequest) (toolcontract.BoundOperation, error) {
	effects, children := d.effects.effectUse(ctx, spec, mode, request)
	bound, err := toolcontract.BindOperation(definition, request.Invocation, spec.Name, mode, effects)
	if err != nil {
		return bound, err
	}
	return bound.WithChildren(children.reads), nil
}

// childUse is what a dispatched command does: its effects, and whether it may
// read what a file holds.
type childUse struct {
	effects toolcontract.CommandEffects
	reads   bool
}

// effectUse is the effect set a mode takes from outside its own catalog
// entry, and what its children do.
func (c *childEffects) effectUse(ctx context.Context, spec toolcontract.CommandSpecification, mode string, request commandprogram.OperationRequest) (*toolcontract.CommandEffects, childUse) {
	var children childUse
	effect, _ := spec.Effect(mode)
	// find runs what -exec names in its other modes too.
	if effect.DispatchesChild() || spec.Child != nil && spec.Child.Source == toolcontract.ChildFromOptionValues {
		children = c.boundChildUse(ctx, spec, request)
	}
	effects := children.effects
	if request.StreamPreparation != nil {
		effects |= request.StreamPreparation.RequiredEffects()
	}
	if effects == 0 {
		return nil, children
	}
	return &effects, children
}

// boundChildUse is what the commands a dispatcher runs do, so the outer
// preflight reviews what each child will do. A child it cannot classify counts
// as every effect.
func (c *childEffects) boundChildUse(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest) childUse {
	children, _ := commandmode.ChildArgvs(c.binder, spec, request.Argv)
	return c.commandsUse(ctx, children, 0)
}

// commandsUse is the union of what each command line does; none only reads names.
func (c *childEffects) commandsUse(ctx context.Context, commands [][]string, depth int) childUse {
	var use childUse
	for _, argv := range commands {
		child := c.commandUse(ctx, argv, depth)
		use.effects |= child.effects
		use.reads = use.reads || child.reads
	}
	if use.effects == 0 {
		use.effects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	}
	return use
}

func (c *childEffects) commandUse(ctx context.Context, argv []string, depth int) childUse {
	every := childUse{effects: toolcontract.AllCommandEffects(), reads: true}
	spec, ok := c.childSpec(argv)
	if !ok || depth >= maxChildDepth {
		return every
	}
	if spec.ProgramSelector {
		external, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
		return childUse{effects: external, reads: true}
	}
	effects := spec.Effects
	if len(effects) == 0 {
		return every
	}
	if mode, known := c.childMode(ctx, spec, argv); known {
		effects = slices.DeleteFunc(slices.Clone(effects), func(effect toolcontract.EffectRequirement) bool { return effect.Mode != mode })
		if len(effects) == 0 {
			return every
		}
	}
	var union childUse
	for _, effect := range effects {
		var child *toolcontract.CommandEffects
		if effect.DispatchesChild() {
			nested, dispatches := commandmode.ChildArgvs(c.binder, spec, valueFields(argv))
			switch {
			case !dispatches:
				return every
			case len(nested) == 0:
				continue
			}
			use := c.commandsUse(ctx, nested, depth+1)
			child, union.reads = &use.effects, union.reads || use.reads
		}
		compiled, err := effect.CommandEffects(child)
		if err != nil {
			return every
		}
		union.effects |= compiled
		union.reads = union.reads || effect.ReadsContent()
	}
	if union.effects == 0 {
		union.effects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	}
	return union
}
func valueFields(values []string) commandprogram.Fields {
	fields := make(commandprogram.Fields, len(values))
	for i, value := range values {
		fields[i] = commandprogram.Field{Value: value}
	}
	return fields
}

// revisionConflict is a COMMAND_REVISION_CONFLICT refusal's typed facts: the
// destination path and its expected and observed revisions.
func revisionConflict(err error) *toolcontract.RevisionConflict {
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.CommandRevisionConflict {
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
	case policycode.CommandLimitExceeded, policycode.GrepMatchBudget, policycode.JqInputTooLarge:
		return true
	default:
		return false
	}
}

func enrichProgramReject(reject *toolrejection.ToolReject, defaultCommand string, defaultSpan toolcontract.SourceSpan) *toolrejection.ToolReject {
	if reject == nil {
		return nil
	}
	reject = reject.Clone()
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
	return reject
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

// childEffects classifies what a reached command will do, for preflight
// review, from the catalog and its owners' mode choices alone. It holds no
// frame or program state: dispatchers that run a nested command contribute
// that child's effects, and an unclassifiable child counts as every effect.
type childEffects struct {
	binder   commandprogram.ArgvBinder
	commands map[string]toolcontract.CommandSpecification
	natives  map[string]NativeOperation
	builtins map[string]commandprogram.OperationDispatcher
}

// effectSet is the bound child effect set a mode requires, plus the effects
// the statement's own redirections need; nil when neither applies.
func (c *childEffects) effectSet(ctx context.Context, spec toolcontract.CommandSpecification, mode string, request commandprogram.OperationRequest) *toolcontract.CommandEffects {
	requiresBound := false
	for _, effect := range spec.Effects {
		if effect.Mode == mode && slices.Contains(effect.Requires, "bound-child-effect-set") {
			requiresBound = true
			break
		}
	}
	var effects toolcontract.CommandEffects
	if requiresBound {
		effects = c.boundChild(ctx, spec, request)
	}
	if request.StreamPreparation != nil {
		effects |= request.StreamPreparation.RequiredEffects()
	}
	if effects == 0 {
		return nil
	}
	return &effects
}

// boundChild is the effect set of the command a dispatcher runs, so the
// outer preflight reviews what the child will do. A child it cannot classify
// counts as every effect.
func (c *childEffects) boundChild(ctx context.Context, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest) toolcontract.CommandEffects {
	readonly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	children, dispatches := commandmode.ChildArgvs(c.binder, spec, request.Argv)
	if !dispatches || len(children) == 0 {
		return readonly
	}
	var union toolcontract.CommandEffects
	for _, argv := range children {
		if len(argv) == 0 {
			continue
		}
		union |= c.commandEffects(ctx, argv, 0)
	}
	if union == 0 {
		return readonly
	}
	return union
}

// maxChildDepth bounds dispatchers nested in dispatchers (env FOO=1 xargs ...).
const maxChildDepth = 4

// commandEffects is what argv's command will do: the mode its owner selects
// for argv, or the union across its modes when no owner can say from argv
// alone. A dispatcher contributes its own child's effects, and a child that
// needs a nested command it does not name counts as every effect.
func (c *childEffects) commandEffects(ctx context.Context, argv []string, depth int) toolcontract.CommandEffects {
	every := toolcontract.AllCommandEffects()
	spec, ok := c.childSpec(argv)
	if !ok || depth >= maxChildDepth {
		return every
	}
	if spec.ProgramSelector {
		external, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
		return external
	}
	effects := spec.Effects
	if len(effects) == 0 {
		return every
	}
	if mode, known := c.childMode(ctx, spec, argv); known {
		effects = slices.DeleteFunc(slices.Clone(effects), func(effect toolcontract.EffectRequirement) bool { return effect.Mode != mode })
		if len(effects) == 0 {
			return every
		}
	}
	var union toolcontract.CommandEffects
	for _, effect := range effects {
		var child *toolcontract.CommandEffects
		if slices.Contains(effect.Requires, "bound-child-effect-set") {
			nested, dispatches := commandmode.ChildArgvs(c.binder, spec, valueFields(argv))
			switch {
			case !dispatches:
				return every
			case len(nested) == 0:
				continue
			}
			var set toolcontract.CommandEffects
			for _, childArgv := range nested {
				if len(childArgv) == 0 {
					continue
				}
				set |= c.commandEffects(ctx, childArgv, depth+1)
			}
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
func (c *childEffects) childMode(ctx context.Context, spec toolcontract.CommandSpecification, argv []string) (string, bool) {
	if len(spec.Effects) == 1 {
		return spec.Effects[0].Mode, true
	}
	fields := valueFields(argv)
	if native := c.natives[spec.Name]; native.SelectMode != nil {
		return native.SelectMode(ctx, fields)
	}
	if builtin, ok := c.builtins[spec.Name]; ok {
		mode := builtinMode(ctx, spec, builtin, commandprogram.OperationRequest{OperationID: spec.Name, Argv: fields})
		return mode, mode != ""
	}
	return "", false
}

// builtinMode is the mode that a builtin chooses for its words, or else the one
// that its catalog entry selects. A form that does not bind is the builtin's to
// refuse.
func builtinMode(ctx context.Context, spec toolcontract.CommandSpecification, builtin commandprogram.OperationDispatcher, request commandprogram.OperationRequest) string {
	if chooser, ok := builtin.(interface {
		EffectMode(context.Context, commandprogram.OperationRequest) string
	}); ok {
		return chooser.EffectMode(ctx, request)
	}
	if spec.ModeSelector != "" {
		if bound, err := (commandprogram.CatalogBinder{}).Bind(spec, request.Argv); err == nil {
			mode, _ := commandmode.SelectMode(spec, bound)
			return mode
		}
	}
	mode, _ := commandmode.UnresolvedMode(spec)
	return mode
}

// childSpec resolves a child's command the way dispatch does: a two-word
// operation such as "git push" before its one-word family.
func (c *childEffects) childSpec(argv []string) (toolcontract.CommandSpecification, bool) {
	if len(argv) == 0 {
		return toolcontract.CommandSpecification{}, false
	}
	if len(argv) > 1 {
		if spec, ok := c.commands[argv[0]+" "+argv[1]]; ok {
			return spec, true
		}
	}
	spec, ok := c.commands[argv[0]]
	return spec, ok
}
