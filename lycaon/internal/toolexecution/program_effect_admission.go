package toolexecution

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramSurface pins exposure and effect restrictions for one program. It
// carries no filesystem, network or once-use effect permit.
type ProgramSurface struct {
	selection NativeOperationSelection
	allowed   toolcontract.CommandEffects
	// heldByPosture are the profile's effects that the session's posture withholds.
	heldByPosture toolcontract.CommandEffects
	// heldByStep are the effects that the profile and the posture leave and the
	// surface withholds.
	heldByStep toolcontract.CommandEffects
	// heldByAskMode are the effects that the profile, posture, and step leave
	// and Ask mode withholds.
	heldByAskMode      toolcontract.CommandEffects
	askMode            bool
	profile            string
	surfaceID          string
	workflowPhase      string
	laterPhaseSurfaces []string
	table              *frozenProgramTable
}

// admitEffects reports whether effects may happen on this surface, and the code
// that refuses them otherwise: a coordinating surface's own code when it
// withholds an effect class, not when the profile lacks a token.
func (s ProgramSurface) admitEffects(effects toolcontract.CommandEffects) (policycode.Code, bool) {
	if s.allowed.Allows(effects) {
		return policycode.Code{}, true
	}
	if len((effects&^s.allowed).Classes()) > 0 && s.profile == toolcontract.CoordinatorProfileID && surfacecatalog.ExecutionMode(s.surfaceID) == surfacecatalog.ExecutionModeOrchestrate {
		return policycode.CoordinatorOrchestrateWriteDenied, false
	}
	return policycode.CommandEffectNotAllowed, false
}

// Effects returns the command effects admitted on this program surface.
func (s ProgramSurface) Effects() toolcontract.CommandEffects {
	return s.allowed
}

// ReadOnly retains the subset of the surface permitted to inspect sources and
// use the profile's tokens, attributing removed effects to Ask mode.
func (s ProgramSurface) ReadOnly() ProgramSurface {
	read, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	restricted := s.allowed.RestrictClasses(read)
	s.heldByAskMode |= s.allowed &^ restricted
	s.allowed = restricted
	s.askMode = true
	return s
}

// AllowsEffects reports the frozen profile and surface restriction only.
// Reached operations still require full native admission.
func (s ProgramSurface) AllowsEffects(effects toolcontract.CommandEffects) bool {
	return s.allowed.Allows(effects)
}

// ProgramTable returns the program and effect-mode admission the turn guard
// computes for this surface's profile and surface, built once per surface.
func (s ProgramSurface) ProgramTable(ctx context.Context) (*toolreach.ProgramTable, error) {
	if s.table == nil {
		return nil, fmt.Errorf("program surface has no frozen admission")
	}
	return s.table.get(ctx)
}

// frozenProgramTable builds a surface's admission table at most once.
type frozenProgramTable struct {
	once  sync.Once
	build func(context.Context) (*toolreach.ProgramTable, error)
	table *toolreach.ProgramTable
	err   error
}

func (f *frozenProgramTable) get(ctx context.Context) (*toolreach.ProgramTable, error) {
	f.once.Do(func() { f.table, f.err = f.build(ctx) })
	return f.table, f.err
}

// ValidateOperation admits already compiled immutable effect metadata. It is
// also the static-unit check; callers run it for every known prohibited effect
// before starting any program operation. It invokes no authority or owner.
func (s ProgramSurface) ValidateOperation(bound toolcontract.BoundOperation) error {
	definition, invocation := bound.Definition(), bound.Invocation()
	if err := s.selection.known.Validate(definition, invocation); err != nil {
		return err
	}
	facts := definition.ReadOnlyFacts()
	if s.selection.identityDenied[facts.Identity] || bound.Publication() == toolcontract.NoPublication && s.selection.denied[facts.Identity][bound.Command()] {
		return s.boundEffectReject(policycode.CommandOperationNotAllowed, facts, invocation, bound)
	}
	if code, ok := s.admitEffects(bound.Effects()); !ok {
		return s.boundEffectReject(code, facts, invocation, bound)
	}
	return nil
}

// FreezeCommandEffects resolves the profile's command effects and narrows them
// by the surface restriction when filter.SurfaceID is set.
func (e *Metadata) FreezeCommandEffects(ctx context.Context, filter platform.ToolFilter) (context.Context, toolcontract.CommandEffects, error) {
	frozen, allowed, _, err := e.freezeStepEffects(ctx, filter)
	return frozen, allowed, err
}

// freezeStepEffects resolves what FreezeCommandEffects admits and the profile's
// effects that the surface withholds.
func (e *Metadata) freezeStepEffects(ctx context.Context, filter platform.ToolFilter) (frozen context.Context, allowed, heldByStep toolcontract.CommandEffects, err error) {
	if e == nil {
		return ctx, 0, 0, fmt.Errorf("command metadata required")
	}
	source, ok := e.policy.(interface {
		FreezeCommandProfile(context.Context, string) (context.Context, toolcontract.CommandEffects, error)
	})
	if !ok {
		return ctx, 0, 0, fmt.Errorf("command profile effect boundary required")
	}
	frozen, granted, err := source.FreezeCommandProfile(ctx, filter.ProfileID)
	if err != nil {
		return ctx, 0, 0, err
	}
	if filter.ProfileID == toolcontract.CoordinatorProfileID && filter.SurfaceID == "" {
		return ctx, 0, 0, fmt.Errorf("coordinator program requires captured surface")
	}
	allowed, err = surfacecatalog.RestrictCommandEffects(granted, filter.SurfaceID)
	if err != nil {
		return ctx, 0, 0, err
	}
	return frozen, allowed, granted &^ allowed, nil
}

// FreezeProgramSurface uses the effective profile boundary and explicit native
// definitions. Existing profile/path grants remain separate executing checks.
func (e *Metadata) FreezeProgramSurface(ctx context.Context, filter platform.ToolFilter, active []toolcontract.OperationDefinition) (ProgramSurface, error) {
	frozen, surface, err := e.freezeEffects(ctx, filter)
	if err != nil {
		return ProgramSurface{}, err
	}
	selection, err := e.SelectNativeOperations(frozen, filter, active)
	if err != nil {
		return ProgramSurface{}, err
	}
	frozenFilter := filter
	table := &frozenProgramTable{build: func(context.Context) (*toolreach.ProgramTable, error) {
		return e.ProgramTable(frozen, frozenFilter)
	}}
	surface.selection, surface.table = selection, table
	return surface, nil
}

// freezeEffects resolves the effects a profile and surface admit, without any
// operation.
func (e *Metadata) freezeEffects(ctx context.Context, filter platform.ToolFilter) (context.Context, ProgramSurface, error) {
	frozen, allowed, heldByStep, err := e.freezeStepEffects(ctx, filter)
	if err != nil {
		return ctx, ProgramSurface{}, err
	}
	surface := ProgramSurface{
		allowed:            allowed,
		heldByStep:         heldByStep,
		profile:            filter.ProfileID,
		surfaceID:          strings.TrimSpace(filter.SurfaceID),
		workflowPhase:      strings.TrimSpace(filter.WorkflowPhase),
		laterPhaseSurfaces: slices.Clone(filter.LaterPhaseSurfaces),
	}
	if source, ok := e.policy.(interface {
		EffectsHeldByPosture(context.Context, string) toolcontract.CommandEffects
	}); ok {
		surface.heldByPosture = source.EffectsHeldByPosture(frozen, filter.ProfileID)
	}
	if source, ok := e.policy.(interface {
		EffectsHeldByAskMode(context.Context, string) toolcontract.CommandEffects
	}); ok {
		rawAsk := source.EffectsHeldByAskMode(frozen, filter.ProfileID)
		if rawAsk != 0 {
			surface.askMode = true
			beforeAsk := allowed | heldByStep | rawAsk
			stepAllowed, stepErr := surfacecatalog.RestrictCommandEffects(beforeAsk, filter.SurfaceID)
			if stepErr == nil {
				surface.heldByStep = beforeAsk &^ stepAllowed
				surface.heldByAskMode = stepAllowed &^ allowed
			}
		}
	}
	return frozen, surface, nil
}

// AdmitTerminalProgram gives a call that starts or drives a program in a
// terminal the answer that command gives to starting an installed program.
func (e *Metadata) AdmitTerminalProgram(ctx context.Context, tool, profileID string, tc tools.ToolContext) (*toolrejection.ToolReject, error) {
	return e.admitTerminalProgram(ctx, tool, profileID, tc)
}

// admitTerminalProgram gives a call that starts or drives a program in a
// terminal the answer that command gives to starting an installed program.
func (e *Metadata) admitTerminalProgram(ctx context.Context, tool, profileID string, tc tools.ToolContext) (*toolrejection.ToolReject, error) {
	if !toolcontract.IsClass(tool, toolcontract.ClassTerminalProgram) {
		return nil, nil
	}
	_, surface, err := e.freezeEffects(ctx, platform.ToolFilter{
		ProfileID:          profileID,
		SurfaceID:          tc.Turn.TurnSurfaceID,
		WorkflowPhase:      tc.Turn.WorkflowPhase,
		LaterPhaseSurfaces: tc.Turn.LaterPhaseSurfaces,
	})
	if err != nil {
		return nil, err
	}
	if tc.Source.AskMode {
		surface = surface.ReadOnly()
	}
	effects, err := toolcontract.ExternalLaunchEffects()
	if err != nil {
		return nil, err
	}
	code, admitted := surface.admitEffects(effects)
	if admitted {
		return nil, nil
	}
	data := tc.Turn.OrchestrationFacts(profileID, tool)
	surface.describeDenied(data, effects)
	if tc.Source.AskMode && data[commandsurface.RejectRefusalCause] == string(toolrejection.RefusalCauseAskMode) {
		if cause, causeErr := tools.AskModeRefusalCause(ctx, tc, nil); causeErr == nil {
			data[commandsurface.RejectRefusalCause] = string(cause)
		}
	}
	if e.openTerminals != nil {
		data = toolrejection.WithOpenHandles(data, e.openTerminals(tc.Identity.SessionID))
	}
	return &toolrejection.ToolReject{Code: code, FailureClass: api.FailureClassPolicyRejection, OwnerRef: tc.Invocation.Contract.Owner, Data: data}, nil
}

func (s ProgramSurface) causeForClass(class toolcontract.CommandEffectClass) toolrejection.RefusalCause {
	bit, err := toolcontract.NewCommandEffects(class)
	if err != nil || bit == 0 {
		return toolrejection.RefusalCauseProfile
	}
	switch {
	case s.heldByAskMode&bit != 0:
		return toolrejection.RefusalCauseAskMode
	case s.heldByStep&bit != 0:
		return toolrejection.RefusalCauseStep
	case s.heldByPosture&bit != 0:
		return toolrejection.RefusalCausePosture
	default:
		return toolrejection.RefusalCauseProfile
	}
}

func (s ProgramSurface) laterStepAllows(denied toolcontract.CommandEffects) bool {
	if len(s.laterPhaseSurfaces) == 0 || denied == 0 {
		return false
	}
	if s.heldByPosture&denied != 0 || s.heldByAskMode&denied != 0 {
		return false
	}
	available := s.allowed | s.heldByStep
	if s.askMode {
		ro, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
		if err != nil {
			return false
		}
		available = available.RestrictClasses(ro)
	}
	if !available.Allows(denied) {
		return false
	}
	cat, err := surfacecatalog.Load()
	if err != nil {
		return false
	}
	for _, id := range s.laterPhaseSurfaces {
		id = strings.TrimSpace(id)
		if id == "" || id == s.surfaceID {
			continue
		}
		row, rowErr := cat.Surface(id)
		if rowErr != nil {
			continue
		}
		if row.RequiresAgent && s.askMode {
			continue
		}
		laterAllowed, err := surfacecatalog.RestrictCommandEffects(available, id)
		if err == nil && laterAllowed.Allows(denied) {
			return true
		}
	}
	return false
}

// describeDenied names the refused effect classes (or tokens) and the single
// closed-list cause (or per-effect causes when mixed) that withheld them.
func (s ProgramSurface) describeDenied(data map[string]any, effects toolcontract.CommandEffects) {
	denied := effects &^ s.allowed
	names := denied.Names()
	if len(names) == 0 {
		return
	}
	data["class"] = strings.Join(names, ", ")
	if s.surfaceID != "" {
		data["surface"] = s.surfaceID
	}
	if s.workflowPhase != "" {
		data["phase"] = s.workflowPhase
	}
	if allowedClasses := s.allowed.Classes(); len(allowedClasses) > 0 {
		allowedNames := make([]string, len(allowedClasses))
		for i, c := range allowedClasses {
			allowedNames[i] = string(c)
		}
		data["allowed_effects"] = strings.Join(allowedNames, ", ")
	}
	classes := denied.Classes()
	if len(classes) == 0 {
		cause := toolrejection.RefusalCauseProfile
		switch {
		case denied&^s.heldByAskMode == 0:
			cause = toolrejection.RefusalCauseAskMode
		case denied&^s.heldByStep == 0:
			cause = toolrejection.RefusalCauseStep
		case denied&^s.heldByPosture == 0:
			cause = toolrejection.RefusalCausePosture
		}
		data[commandsurface.RejectRefusalCause] = string(cause)
		return
	}
	var firstCause toolrejection.RefusalCause
	mixed := false
	perClass := make(map[toolcontract.CommandEffectClass]toolrejection.RefusalCause, len(classes))
	for i, cls := range classes {
		cause := s.causeForClass(cls)
		perClass[cls] = cause
		if i == 0 {
			firstCause = cause
		} else if cause != firstCause {
			mixed = true
		}
	}
	if mixed {
		data["refusal_cause_mixed"] = true
		for cls, cause := range perClass {
			data["denied_"+string(cls)+"_cause"] = string(cause)
		}
		return
	}
	data[commandsurface.RejectRefusalCause] = string(firstCause)
	if firstCause == toolrejection.RefusalCauseStep && s.laterStepAllows(denied) {
		data["later_step_allows_effect"] = true
	}
}

// ProgramReach freezes which native programs a profile and surface admit.
func (e *Metadata) ProgramReach(ctx context.Context, filter platform.ToolFilter) (toolreach.Programs, error) {
	reachable, _, _, err := e.catalogProgramAdmission(ctx, filter)
	if err != nil {
		return nil, err
	}
	return func(name string) bool { return reachable[name] }, nil
}

// ProgramTable freezes program and effect-mode admission for one profile and surface.
func (e *Metadata) ProgramTable(ctx context.Context, filter platform.ToolFilter) (*toolreach.ProgramTable, error) {
	frozen, _, err := e.FreezeCommandEffects(ctx, filter)
	if err != nil {
		return nil, err
	}
	reachable, modes, redirectAllowed, err := e.catalogProgramAdmission(frozen, filter)
	if err != nil {
		return nil, err
	}
	records, err := e.turnRecords(frozen, filter)
	if err != nil {
		return nil, err
	}
	if records.reach.CommandScope == recordrelations.CommandScopeRecords {
		for name := range reachable {
			if _, ok := recordrelations.LookupRecordsCommandForm(name); !ok {
				reachable[name] = false
				delete(modes, name)
			}
		}
		redirectAllowed = false
	}
	return toolreach.NewProgramTable(reachable, modes).
		WithRedirectPublication(redirectAllowed).
		WithRecordsDatabase(filter.RecordsDatabase).
		WithRootDatabases(filter.RootDatabases).
		WithRecordRelations(records.relation).
		WithRecordWrites(records.reach.WriteOperations).
		WithDatabaseCommands(records.command), nil
}

// turnRecords freezes what one turn may read and write of the host records.
type turnRecords struct {
	reach  recordrelations.Reach
	writes shell.TurnWrites
}

func (e *Metadata) turnRecords(ctx context.Context, filter platform.ToolFilter) (turnRecords, error) {
	sessionID := sandbox.SessionIDFromContext(ctx)
	policy, ok := e.policy.(interface {
		PinnedRecordsReach(context.Context, string, string, recordrelations.Topology) (recordrelations.Reach, bool)
	})
	if !ok {
		return turnRecords{}, fmt.Errorf("host records authority required")
	}
	reach, ok := policy.PinnedRecordsReach(ctx, sessionID, filter.ProfileID, filter.RecordTopology)
	if !ok {
		reach = recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{}}
	}
	return turnRecords{reach: reach, writes: shell.TurnWrites{Mode: filter.RecordWriteMode, Serves: e.recordServes}}, nil
}

func (r turnRecords) relation(name, _ string) bool {
	return r.reach.CanRead(recordrelations.Name(name))
}

func (r turnRecords) command(ctx context.Context, words []string) bool {
	return shell.CanRun(ctx, words, r.reach, r.writes)
}

func (e *Metadata) catalogProgramAdmission(ctx context.Context, filter platform.ToolFilter) (map[string]bool, map[string]map[string]bool, bool, error) {
	if e == nil {
		return nil, nil, false, fmt.Errorf("command metadata required")
	}
	policy, ok := e.policy.(interface {
		FreezeCommandProfile(context.Context, string) (context.Context, toolcontract.CommandEffects, error)
		CommandOperationAllowed(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return nil, nil, false, fmt.Errorf("command profile effect boundary required")
	}
	frozen, allowed, err := policy.FreezeCommandProfile(ctx, filter.ProfileID)
	if err != nil {
		return nil, nil, false, err
	}
	allowed, err = surfacecatalog.RestrictCommandEffects(allowed, filter.SurfaceID)
	if err != nil {
		return nil, nil, false, err
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, nil, false, err
	}
	reachable := make(map[string]bool, len(catalog.Commands))
	modeReach := make(map[string]map[string]bool, len(catalog.Commands))
	for _, spec := range catalog.Commands {
		permitted, err := policy.CommandOperationAllowed(frozen, filter.ProfileID, spec.Name, spec.Name)
		if err != nil {
			return nil, nil, false, err
		}
		if e.externalHidden && spec.ProgramSelector {
			permitted = false
		}
		admittedModes := make(map[string]bool, len(spec.Effects))
		anyAllowed := false
		for _, requirement := range spec.Effects {
			effects, err := requirement.CommandEffects(&allowed)
			modeOK := permitted && err == nil && allowed.Allows(effects)
			admittedModes[requirement.Mode] = modeOK
			anyAllowed = anyAllowed || modeOK
		}
		modeReach[spec.Name] = admittedModes
		reachable[spec.Name] = anyAllowed
	}
	// Output redirection (>, >>) binds registry.Operation("write") with
	// RedirectPublication, which requires CommandMutation and write identity admission.
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	redirectAllowed, err := policy.CommandOperationAllowed(frozen, filter.ProfileID, "write", "")
	if err != nil {
		return nil, nil, false, err
	}
	redirectAllowed = redirectAllowed && allowed.Allows(mutation)
	return reachable, modeReach, redirectAllowed, nil
}

// surfaceTools names the tools a surface keeps on its floor or can load.
// An empty surface has no such limit.
func surfaceTools(surfaceID string) (map[string]bool, error) {
	if strings.TrimSpace(surfaceID) == "" {
		return nil, nil
	}
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return nil, err
	}
	row, err := catalog.Surface(surfaceID)
	if err != nil {
		return nil, err
	}
	tools := make(map[string]bool, len(row.Floor)+len(row.Loadable))
	for _, name := range row.FloorTools() {
		tools[name] = true
	}
	for _, name := range row.LoadableTools() {
		tools[name] = true
	}
	return tools, nil
}

// ValidateBound checks a binder-selected exact catalog mode. The adapter must
// bind actual operands, embedded utility programs and children before calling;
// untaken branches never call admission. Owners still check reached effects.
func (s ProgramSurface) ValidateBound(definition toolcontract.OperationDefinition, invocation toolcontract.OperationInvocation, command, mode string, child *toolcontract.CommandEffects) error {
	if err := s.selection.known.Validate(definition, invocation); err != nil {
		return err
	}
	facts := definition.ReadOnlyFacts()
	if s.selection.denied[facts.Identity][command] {
		rejected := s.profileReject(policycode.CommandOperationNotAllowed, facts, invocation)
		if command != "" {
			rejected.Data["command"] = command
			rejected.Data["native_command"] = command
		}
		return rejected
	}
	bound, err := toolcontract.BindOperation(definition, invocation, command, mode, child)
	if err != nil {
		rejected := s.profileReject(policycode.CommandNativeFormUnsupported, facts, invocation)
		rejected.FailureClass = api.FailureClassHostRejection
		return rejected
	}
	if code, ok := s.admitEffects(bound.Effects()); !ok {
		return s.boundEffectReject(code, facts, invocation, bound)
	}
	return nil
}

func (s ProgramSurface) boundEffectReject(code policycode.Code, facts toolcontract.OperationFacts, invocation toolcontract.OperationInvocation, bound toolcontract.BoundOperation) *toolrejection.ToolReject {
	filtered := facts
	if bound.Publication() == toolcontract.RedirectPublication {
		filtered.Commands = nil
	} else if cmd := bound.Command(); cmd != "" && len(facts.Commands) > 1 {
		for _, spec := range facts.Commands {
			if spec.Name == cmd {
				filtered.Commands = []toolcontract.CommandSpecification{spec}
				break
			}
		}
	}
	rejected := s.profileReject(code, filtered, invocation)
	if mode := bound.Mode(); mode != "" {
		rejected.Data["mode"] = mode
	}
	s.describeDenied(rejected.Data, bound.Effects())
	if bound.Publication() == toolcontract.RedirectPublication {
		rejected.Data["kind"] = "redirect"
		rejected.Data["operator"] = bound.Command()
	} else if cmd := bound.Command(); cmd != "" {
		rejected.Data["command"] = cmd
		rejected.Data["native_command"] = cmd
	}
	return rejected
}

// AdmittedForms words what a reader may use of each command: its whole grammar,
// or its name with the modes that are admitted.
func AdmittedForms(commands []toolcontract.CommandSpecification, admits func(toolcontract.CommandSpecification, toolcontract.EffectRequirement) bool) []string {
	var forms []string
	for _, command := range commands {
		var modes []string
		for _, effect := range command.Effects {
			if admits(command, effect) {
				modes = append(modes, effect.Mode)
			}
		}
		if len(modes) == len(command.Effects) && len(modes) > 0 {
			forms = append(forms, command.Argv)
		} else if len(modes) > 0 {
			forms = append(forms, command.Name+" ["+strings.Join(modes, ", ")+"]")
		}
	}
	return forms
}

func (s ProgramSurface) profileReject(code policycode.Code, facts toolcontract.OperationFacts, invocation toolcontract.OperationInvocation) *toolrejection.ToolReject {
	forms := AdmittedForms(facts.Commands, func(command toolcontract.CommandSpecification, effect toolcontract.EffectRequirement) bool {
		effects, err := effect.CommandEffects(nil)
		return err == nil && s.allowed.Allows(effects) && !s.selection.denied[facts.Identity][command.Name]
	})
	return &toolrejection.ToolReject{Code: code, FailureClass: api.FailureClassPolicyRejection, OwnerRef: facts.Contract.Owner, Data: map[string]any{
		"tool": facts.Identity, "profile": s.profile, "expected_form": strings.Join(forms, "\n"),
		"source_start_byte": invocation.Span.StartByte, "source_end_byte": invocation.Span.EndByte,
		"source_line": invocation.Span.Line, "source_column": invocation.Span.Column, "source_unit_id": invocation.SourceUnitID,
	}}
}
