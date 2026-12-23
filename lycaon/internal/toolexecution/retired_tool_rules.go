package toolexecution

import (
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// evaluateRetiredTools applies the pack rules written for the tool whose work
// this operation does now, such as rm for delete.
func (p *programPolicyObservation) evaluateRetiredTools(ctx context.Context, bp *toolfeedback.BlockPlane, profile string, args map[string]any) error {
	if p == nil || p.operation == nil {
		return nil
	}
	identities, err := toolcontract.CommandPolicyIdentities(p.operation.Command())
	if err != nil {
		return err
	}
	own := p.operation.Definition().ReadOnlyFacts().Identity
	names := map[string]bool{own: true}
	for name := range identities.All {
		names[name] = true
	}
	calls := retiredCalls(args)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if _, retired := toolcontract.Retired(name); !retired {
			continue
		}
		for _, call := range calls {
			if err := bp.EvaluateRetiredTool(ctx, name, profile, call, p.operation, p.frame.retainProgramFacts); err != nil {
				return err
			}
		}
	}
	return nil
}

// retiredCalls gives an operation the arguments a retired tool had: one path
// per call.
func retiredCalls(args map[string]any) []map[string]any {
	if _, named := args["path"]; named {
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
		calls[i]["path"] = target
	}
	return calls
}

// reviewRetiredEdits applies the profile denies and pack rules written for the
// retired editing tools to a prepared change of an existing file, before the
// person is asked about it.
func (e *Executor) reviewRetiredEdits(profileID string, observation *programPolicyObservation, next tools.FileChangeReviewer) tools.FileChangeReviewer {
	return func(ctx context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if !change.EditsExisting() {
				continue
			}
			for _, name := range toolcontract.RetiredEditors() {
				if err := e.checkRetiredEdit(ctx, profileID, name, change.Preview.Path, observation); err != nil {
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
