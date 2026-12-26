package toolexecution

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// evaluateRetiredTools applies the pack rules written for the tool whose work
// this operation does now, such as rm for delete.
func (p *programPolicyObservation) evaluateRetiredTools(ctx context.Context, bp *toolfeedback.BlockPlane, profile string, tc tools.ToolContext, args map[string]any) error {
	if p == nil || p.operation == nil {
		return nil
	}
	names := map[string]bool{}
	for _, name := range toolcontract.FormerTools(p.operation.Command(), false) {
		names[name] = true
	}
	if own := p.operation.Definition().ReadOnlyFacts().Identity; own != "" {
		for _, name := range toolcontract.FormerTools(own, false) {
			names[name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	calls := retiredCalls(tc, args)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		for _, call := range calls {
			if err := bp.EvaluateRetiredTool(ctx, name, profile, call, p.operation, p.frame.retainProgramFacts); err != nil {
				return err
			}
		}
	}
	return nil
}

// qualifyRetiredPath formats a resolved path as the retired tool took it:
// project-relative for the active folder, @label/ for another attached folder,
// and the full address only outside all attached folders.
func qualifyRetiredPath(tc tools.ToolContext, target string) string {
	if target == "" || len(tc.Source.Roots) == 0 {
		return target
	}
	if root, _, ok := tc.SourceLocation(target); ok {
		return projectpaths.QualifyAbs(tc, root, target)
	}
	return target
}

// retiredCalls gives an operation the arguments a retired tool had: one path
// per call, formatted like the retired tool's path argument.
func retiredCalls(tc tools.ToolContext, args map[string]any) []map[string]any {
	if raw, named := args["path"]; named {
		if path, ok := raw.(string); ok && filepath.IsAbs(path) {
			qualified := qualifyRetiredPath(tc, path)
			if qualified != path {
				cloned := maps.Clone(args)
				cloned["path"] = qualified
				return []map[string]any{cloned}
			}
		}
		return []map[string]any{args}
	}
	paths, _ := toolcontract.CommandPathsFrom(args)
	targets := slices.Concat(paths.Writes, paths.Reads)
	if len(targets) == 0 {
		return []map[string]any{args}
	}
	calls := make([]map[string]any, len(targets))
	for i, target := range targets {
		calls[i] = maps.Clone(args)
		calls[i]["path"] = qualifyRetiredPath(tc, target)
	}
	return calls
}

// reviewRetiredEdits applies the profile denies and pack rules written for the
// retired editing tools to a prepared change of an existing file, before the
// person is asked about it.
func (e *Executor) reviewRetiredEdits(profileID string, tc tools.ToolContext, observation *programPolicyObservation, next tools.FileChangeReviewer) tools.FileChangeReviewer {
	return func(ctx context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if !change.EditsExisting() {
				continue
			}
			path := change.Preview.Path
			if change.Path != "" {
				path = qualifyRetiredPath(tc, change.Path)
			}
			for _, root := range tc.Source.Roots {
				if root.ID == change.Preview.RootID && change.Path != "" {
					path = projectpaths.QualifyAbs(tc, root, change.Path)
					break
				}
			}
			for _, name := range toolcontract.FormerTools("", true) {
				if err := e.checkRetiredEdit(ctx, profileID, name, path, observation); err != nil {
					return err
				}
			}
		}
		return next(ctx, changes)
	}
}

func (e *Executor) checkRetiredEdit(ctx context.Context, profileID, name, path string, observation *programPolicyObservation) error {
	if profileID != "" {
		denied, _, err := e.Metadata.explicitToolDenied(ctx, profileID, name)
		if err != nil {
			return err
		}
		if denied {
			return &toolrejection.ToolReject{
				Code: policycode.CommandOperationNotAllowed, FailureClass: api.FailureClassPolicyRejection,
				Data: map[string]any{"tool": name, "profile": profileID, "path": path, "reason": "explicit_tool_denied"},
			}
		}
	}
	args := map[string]any{"path": path}
	if observation == nil {
		return e.Rejections.blockPlane.EvaluateRetiredTool(ctx, name, profileID, args, nil, nil)
	}
	return e.Rejections.blockPlane.EvaluateRetiredTool(ctx, name, profileID, args, observation.operation, observation.frame.retainProgramFacts)
}
