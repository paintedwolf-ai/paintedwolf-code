package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramSurface pins exposure and effect restrictions for one program. It
// carries no filesystem, network or once-use effect permit.
type ProgramSurface struct {
	selection NativeOperationSelection
	allowed   toolcontract.CommandEffects
	profile   string
	surfaceID string
	table     *frozenProgramTable
}

func (s ProgramSurface) effectNotAllowedCode() policycode.Code {
	if s.profile == toolcontract.CoordinatorProfileID && surfacecatalog.ExecutionMode(s.surfaceID) == surfacecatalog.ExecutionModeOrchestrate {
		return policycode.CoordinatorOrchestrateWriteDenied
	}
	return policycode.CommandEffectNotAllowed
}

// Effects returns the command effects admitted on this program surface.
func (s ProgramSurface) Effects() toolcontract.CommandEffects {
	return s.allowed
}

// ReadOnly retains the subset of the surface permitted to inspect sources.
func (s ProgramSurface) ReadOnly() ProgramSurface {
	read, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	s.allowed &= read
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
	if !s.allowed.Allows(bound.Effects()) {
		return s.boundEffectReject(s.effectNotAllowedCode(), facts, invocation, bound)
	}
	return nil
}

// ProgramFilter names the turn a program runs in: its profile, surface and
// project, and whether that project has a folder.
func ProgramFilter(tc tools.ToolContext) platform.ToolFilter {
	return platform.ToolFilter{
		ProfileID: tc.ProfileID(), SurfaceID: tc.Turn.TurnSurfaceID, Rootless: tc.Source.Rootless(),
		ProjectID: tc.Identity.ProjectID, ProjectDir: tc.ActiveRootPath(),
		RecordsDatabase: tc.Host.Databases.RecordsOperand(), RecordTopology: recordaccess.Topology(tc),
	}
}

// FreezeCommandAuthority freezes the profile a program runs under and resolves
// what it may do there: the profile's authority narrowed by the turn's surface
// and by a project without a folder. An answer that cannot be had is an error.
func (e *Metadata) FreezeCommandAuthority(ctx context.Context, filter platform.ToolFilter) (context.Context, sandbox.CommandAuthority, error) {
	if e == nil {
		return ctx, sandbox.CommandAuthority{}, fmt.Errorf("command metadata required")
	}
	source, ok := e.policy.(interface {
		FreezeCommandProfile(context.Context, string) (context.Context, sandbox.CommandAuthority, error)
	})
	if !ok {
		return ctx, sandbox.CommandAuthority{}, fmt.Errorf("command profile effect boundary required")
	}
	frozen, authority, err := source.FreezeCommandProfile(ctx, filter.ProfileID)
	if err != nil {
		return ctx, sandbox.CommandAuthority{}, err
	}
	authority, err = surfacecatalog.RestrictCommandAuthority(authority, filter.SurfaceID, filter.Rootless)
	if err != nil {
		return ctx, sandbox.CommandAuthority{}, err
	}
	return frozen, authority, nil
}

// freezeProgramAuthority is FreezeCommandAuthority for a program that runs: the
// coordinator runs one only on a captured surface.
func (e *Metadata) freezeProgramAuthority(ctx context.Context, filter platform.ToolFilter) (context.Context, sandbox.CommandAuthority, error) {
	if filter.ProfileID == toolcontract.CoordinatorProfileID && filter.SurfaceID == "" {
		return ctx, sandbox.CommandAuthority{}, fmt.Errorf("coordinator program requires captured surface")
	}
	return e.FreezeCommandAuthority(ctx, filter)
}

// FreezeProgramSurface uses the effective profile boundary and explicit native
// definitions. Existing profile/path grants remain separate executing checks.
func (e *Metadata) FreezeProgramSurface(ctx context.Context, filter platform.ToolFilter, active []toolcontract.OperationDefinition) (ProgramSurface, error) {
	frozen, authority, err := e.freezeProgramAuthority(ctx, filter)
	if err != nil {
		return ProgramSurface{}, err
	}
	selection, err := e.SelectNativeOperations(frozen, filter, active)
	if err != nil {
		return ProgramSurface{}, err
	}
	table := &frozenProgramTable{build: func(ctx context.Context) (*toolreach.ProgramTable, error) {
		return e.ProgramTable(ctx, filter)
	}}
	return ProgramSurface{selection: selection, allowed: authority.Effects, profile: filter.ProfileID, surfaceID: strings.TrimSpace(filter.SurfaceID), table: table}, nil
}

// ProgramReach freezes which native programs a profile and surface admit.
func (e *Metadata) ProgramReach(ctx context.Context, filter platform.ToolFilter) (toolreach.Programs, error) {
	frozen, authority, err := e.FreezeCommandAuthority(ctx, filter)
	if err != nil {
		return nil, err
	}
	reachable, _, _, err := e.catalogProgramAdmission(frozen, filter, authority)
	if err != nil {
		return nil, err
	}
	return func(name string) bool { return reachable[name] }, nil
}

// ProgramTable freezes program and effect-mode admission for one profile and surface.
func (e *Metadata) ProgramTable(ctx context.Context, filter platform.ToolFilter) (*toolreach.ProgramTable, error) {
	frozen, authority, err := e.freezeProgramAuthority(ctx, filter)
	if err != nil {
		return nil, err
	}
	reachable, modes, redirectAllowed, err := e.catalogProgramAdmission(frozen, filter, authority)
	if err != nil {
		return nil, err
	}
	records, err := e.turnRecords(frozen, filter, authority.Scope)
	if err != nil {
		return nil, err
	}
	return toolreach.NewProgramTable(reachable, modes).
		WithRedirectPublication(redirectAllowed).
		WithRecordsDatabase(filter.RecordsDatabase).
		WithRecordRelations(records.relation).
		WithDatabaseCommands(records.command), nil
}

// turnRecords freezes what one turn may read of the host records.
type turnRecords struct{ reach recordrelations.Reach }

func (e *Metadata) turnRecords(ctx context.Context, filter platform.ToolFilter, scope recordrelations.CommandScope) (turnRecords, error) {
	policy, ok := e.policy.(interface {
		TurnRecordsReach(context.Context, string, recordrelations.CommandScope, hitl.ActionScope, recordrelations.Topology) (recordrelations.Reach, error)
	})
	if !ok {
		return turnRecords{}, fmt.Errorf("host records authority required")
	}
	reach, err := policy.TurnRecordsReach(ctx, filter.ProfileID, scope, hitl.ActionScope{
		ProjectID: filter.ProjectID, ProjectDir: filter.ProjectDir, SessionID: sandbox.SessionIDFromContext(ctx),
	}, filter.RecordTopology)
	if errors.Is(err, recordrelations.ErrUnavailable) {
		return noTurnRecords, nil
	}
	return turnRecords{reach: reach}, err
}

// noTurnRecords withholds every kind, as a read does without its authority.
var noTurnRecords = turnRecords{reach: recordrelations.Reach{DeniedKinds: recordrelations.AllKinds()}}

func (r turnRecords) relation(name, _ string) bool {
	return r.reach.CanRead(recordrelations.Name(name))
}

func (r turnRecords) command(ctx context.Context, words []string) bool {
	return shell.CanRun(ctx, words, r.reach)
}

func (e *Metadata) catalogProgramAdmission(ctx context.Context, filter platform.ToolFilter, authority sandbox.CommandAuthority) (map[string]bool, map[string]map[string]bool, bool, error) {
	policy, ok := e.policy.(interface {
		CommandOperationAllowed(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return nil, nil, false, fmt.Errorf("command profile effect boundary required")
	}
	allowed, recordsOnly := authority.Effects, authority.Scope == recordrelations.CommandScopeRecords
	surfaceTools, err := surfaceCommandFormTools(filter.SurfaceID)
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
		permitted, err := policy.CommandOperationAllowed(ctx, filter.ProfileID, spec.Name, spec.Name)
		if err != nil {
			return nil, nil, false, err
		}
		if !surfaceAllowsCommandForm(surfaceTools, spec.Name) {
			permitted = false
		}
		if e.externalHidden && spec.ProgramSelector {
			permitted = false
		}
		if _, form := recordrelations.LookupRecordsCommandForm(spec.Name); recordsOnly && !form {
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
	redirectAllowed, err := policy.CommandOperationAllowed(ctx, filter.ProfileID, "write", "")
	if err != nil {
		return nil, nil, false, err
	}
	if surfaceTools != nil && toolcontract.CommandFormTool("write") && !surfaceTools["write"] {
		redirectAllowed = false
	}
	redirectAllowed = redirectAllowed && allowed.Allows(mutation)
	return reachable, modeReach, redirectAllowed, nil
}

func surfaceCommandFormTools(surfaceID string) (map[string]bool, error) {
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

func surfaceAllowsCommandForm(surfaceTools map[string]bool, command string) bool {
	if surfaceTools == nil {
		return true
	}
	identities, err := toolcontract.CommandPolicyIdentities(command)
	if err != nil {
		return false
	}
	for candidate := range identities.All {
		if toolcontract.CommandFormTool(candidate) && !surfaceTools[candidate] {
			return false
		}
	}
	return true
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
	if s.allowed.Allows(bound.Effects()) {
		return nil
	}
	return s.boundEffectReject(s.effectNotAllowedCode(), facts, invocation, bound)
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
	denied := bound.Effects() &^ s.allowed
	if classes := denied.Classes(); len(classes) > 0 {
		names := make([]string, len(classes))
		for i, c := range classes {
			names[i] = string(c)
		}
		rejected.Data["class"] = strings.Join(names, ", ")
	}
	if bound.Publication() == toolcontract.RedirectPublication {
		rejected.Data["kind"] = "redirect"
		rejected.Data["operator"] = bound.Command()
	} else if cmd := bound.Command(); cmd != "" {
		rejected.Data["command"] = cmd
		rejected.Data["native_command"] = cmd
	}
	return rejected
}

func (s ProgramSurface) profileReject(code policycode.Code, facts toolcontract.OperationFacts, invocation toolcontract.OperationInvocation) *toolrejection.ToolReject {
	var forms []string
	for _, command := range facts.Commands {
		if s.selection.denied[facts.Identity][command.Name] {
			continue
		}
		var modes []string
		for _, mode := range command.Effects {
			effects, err := mode.CommandEffects(nil)
			if err == nil && s.allowed.Allows(effects) {
				modes = append(modes, mode.Mode)
			}
		}
		if len(modes) == len(command.Effects) && len(modes) > 0 {
			forms = append(forms, command.Argv)
		} else if len(modes) > 0 {
			forms = append(forms, command.Name+" ["+strings.Join(modes, ", ")+"]")
		}
	}
	return &toolrejection.ToolReject{Code: code, FailureClass: api.FailureClassPolicyRejection, OwnerRef: facts.Contract.Owner, Data: map[string]any{
		"tool": facts.Identity, "profile": s.profile, "expected_form": strings.Join(forms, "\n"),
		"source_start_byte": invocation.Span.StartByte, "source_end_byte": invocation.Span.EndByte,
		"source_line": invocation.Span.Line, "source_column": invocation.Span.Column, "source_unit_id": invocation.SourceUnitID,
	}}
}
