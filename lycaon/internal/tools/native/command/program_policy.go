package command

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/commandprogram"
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
		child, _ := d.childEffectSet(ctx, spec, requirement.Mode, request)
		effects, err := requirement.CommandEffects(child)
		if err != nil {
			return err
		}
		mutation := slices.Contains(effects.Classes(), toolcontract.CommandMutation) || slices.Contains(effects.Classes(), toolcontract.CommandExternalExec)
		rootID := reachedRootID(d.run.tc, cwd)
		if cwd.External {
			rootID = ""
		}
		targets := []agentpolicy.Target{{RootID: rootID, Path: cwd.Abs, Mutation: mutation}}
		for _, target := range review.PathTargets {
			targets = append(targets, agentpolicy.Target{Path: target.Path, Mutation: target.Write})
		}
		return tc.CheckPolicyTargets(ctx, targets)
	}
	return fmt.Errorf("native policy scope has no catalog effect mode")
}

func bindReachedDirectory(paths *projectpaths.ProgramPaths, tc tools.ToolContext, request commandprogram.OperationRequest) (commandprogram.OperationRequest, error) {
	cwd := paths.Cwd()
	request.Invocation.Scope.Directory = cwd.Abs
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
