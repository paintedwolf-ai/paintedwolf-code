package command

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func (d *ProgramDispatcher) checkPreparedPolicy(ctx context.Context, tc tools.ToolContext, spec toolcontract.CommandSpecification, mode string, request commandprogram.OperationRequest, cwd projectpaths.Resolved, review commandprogram.ArgvReview) error {
	for _, requirement := range spec.Effects {
		if requirement.Mode != selectEffectMode(spec, mode) {
			continue
		}
		effects, err := requirement.CommandEffects(d.effects.effectSet(ctx, spec, requirement.Mode, request))
		if err != nil {
			return err
		}
		return tc.CheckPolicyTargets(ctx, preparedPolicyTargets(d.run.tc, cwd, effects, review.PathTargets))
	}
	return fmt.Errorf("native policy scope has no catalog effect mode")
}

// preparedPolicyTargets combines the invocation directory with the physical
// operands classified by the native owner. Virtual operands never add paths.
func preparedPolicyTargets(tc tools.ToolContext, cwd projectpaths.Resolved, effects toolcontract.CommandEffects, paths []commandprogram.PathTarget) []agentpolicy.Target {
	mutation := slices.Contains(effects.Classes(), toolcontract.CommandMutation) || slices.Contains(effects.Classes(), toolcontract.CommandExternalExec)
	rootID := reachedRootID(tc, cwd)
	if cwd.External {
		rootID = ""
	}
	targets := []agentpolicy.Target{{RootID: rootID, Path: cwd.Abs, Mutation: mutation}}
	for _, target := range paths {
		targets = append(targets, agentpolicy.Target{Path: target.Path, Mutation: target.Write})
	}
	return targets
}

func (d *ProgramDispatcher) bindReachedDirectory(request commandprogram.OperationRequest) (commandprogram.OperationRequest, error) {
	cwd := d.paths.Cwd()
	tc := d.run.tc
	request.Invocation.Scope.Directory = cwd.Abs
	request.Nested = d
	if request.Invocation.Scope.Kind == toolcontract.ProjectOperationScope && !cwd.External && cwd.Root.ID != "" {
		rootID := reachedRootID(tc, cwd)
		branch, err := tc.SourceBranch(rootID)
		if err != nil {
			return request, err
		}
		request.Invocation.Scope.RootID = rootID
		request.Invocation.Scope.BranchID = branch.String()
	}
	return request, nil
}

// reachedRootID names the project root a directory belongs to. A worker branch
// resolves under a synthetic root, so it maps back to the root it mirrors.
func reachedRootID(tc tools.ToolContext, cwd projectpaths.Resolved) string {
	if tc.Source.WorkerBranchRoot != "" {
		if root, _, ok := tc.SourceLocation(cwd.Abs); ok && root.ID != "" {
			return root.ID
		}
	}
	return cwd.Root.ID
}

// Native owners may open files only after approval, but the approval
// itself must never ask for a host grant on a session database. Check the
// owner's typed paths before converting them to absolute device names.
// Data such as grep patterns, SQL text and printf arguments is not a path.
func checkPhysicalTargets(paths *projectpaths.ProgramPaths, targets []commandprogram.PathTarget) error {
	for _, target := range targets {
		if err := projectpaths.RequireDevicePath(paths, target); err != nil {
			return err
		}
	}
	return nil
}

// DeviceOperand preserves an ordinary database file's external identity and permissions.
// Unsupported switches cannot turn a protected operand into an external argv.
func (d *ProgramDispatcher) DeviceOperand(spec toolcontract.CommandSpecification, fields commandprogram.Fields) bool {
	if !spec.SessionDatabases || len(fields) == 0 || missingDatabaseNamespace(fields[1:]) {
		return false
	}
	// Help names no database, so the command's own catalog answers it.
	if bound, err := d.binder.Bind(spec, fields); err == nil && bound.Help {
		return false
	}
	args := fields.Values()[1:]
	_, device := projectpaths.DeviceDatabaseOperand(d.paths, args)
	if !device || projectpaths.MissingReadOnlyDatabaseFile(d.paths, args) {
		return false
	}
	return true
}

func missingDatabaseNamespace(fields commandprogram.Fields) bool {
	for _, word := range fields {
		if projectpaths.MissingDatabaseNamespace(word) {
			return true
		}
	}
	return false
}

// DatabaseScope binds the selected command surface and the whole submitted
// operation before SQL runs. Scratch access cannot widen either decision.
type DatabaseScope struct {
	Writable   bool
	Standalone bool
}

func DatabaseScopeFor(dispatch commandprogram.Dispatch, req commandprogram.OperationRequest) DatabaseScope {
	d, ok := dispatch.(*ProgramDispatcher)
	if !ok || d == nil || d.run == nil {
		return DatabaseScope{}
	}
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	return DatabaseScope{
		Writable:   !d.run.tc.Source.ReadOnly && !d.run.tc.Source.AskMode && d.run.surface.AllowsEffects(mutation),
		Standalone: standaloneDatabase(req, len(d.run.source)),
	}
}

// standaloneDatabase accepts only a single direct operation. Embedded commands,
// substitutions, redirections, pipelines and earlier effects cannot establish
// a safe next command from the database statement's own receipt alone.
func standaloneDatabase(req commandprogram.OperationRequest, sourceBytes int) bool {
	if req.Invocation.SourceUnitID != "submitted" || req.Invocation.Span.StartByte != 0 || req.Invocation.Span.EndByte != sourceBytes {
		return false
	}
	simple, ok := req.Statement.Command.(commandsurface.SimpleCommand)
	if !ok || len(simple.Assignments) > 0 || len(req.Statement.Redirects) > 0 || req.Statement.Background || req.Statement.Negated {
		return false
	}
	for _, word := range simple.Words {
		if !plainDatabaseWord(word.Parts) {
			return false
		}
	}
	return true
}
func plainDatabaseWord(parts []commandsurface.WordNode) bool {
	for _, part := range parts {
		switch p := part.(type) {
		case commandsurface.LiteralPart, commandsurface.SingleQuotedPart:
		case commandsurface.DoubleQuotedPart:
			if !plainDatabaseWord(p.Parts) {
				return false
			}
		case commandsurface.ParameterPart:
			if p.Operator != "" || p.Subscript != "" || p.Index != nil || p.Slice != nil || p.Argument != nil || p.Replacement != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// reviewableInputs returns the files behind the command's own "<" redirects that
// its review can answer for, as written and as absolute paths. A command that
// changes files is reviewed for its change, so its redirect asks for itself. Host
// state, and for a worker a file outside its branch, stays with the redirect too,
// which refuses it.
func reviewableInputs(ctx context.Context, paths *projectpaths.ProgramPaths, contract toolcontract.Contract, request commandprogram.OperationRequest) (written, absolute []string) {
	if contract.Supports(toolcontract.CapabilityFileChange) {
		return nil, nil
	}
	tc := paths.ToolContext()
	for _, input := range request.InputFiles() {
		path := absolutePathTargets(paths.Cwd().Abs, tc.Host.SessionScratchDir, []commandprogram.PathTarget{{Path: input}})[0].Path
		if _, err := pathgrant.InputRedirectSubject(path); err != nil {
			continue
		}
		if confine.ControlPlanePathDenied(path, false, tc.Host.SessionScratchDir, tc.Host.SessionOutputDir) {
			continue
		}
		if tc.Source.WorkerBranchRoot != "" {
			if _, err := paths.Bind(ctx, input, false); err != nil {
				continue
			}
		}
		written, absolute = append(written, input), append(absolute, path)
	}
	return written, absolute
}

var _ commandprogram.DirectoryFrame = (*ProgramDispatcher)(nil)

// Directory is this frame's absolute working directory, which PWD holds.
func (d *ProgramDispatcher) Directory() string { return d.paths.Directory() }
