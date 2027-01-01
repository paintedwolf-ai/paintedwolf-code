package toolexecution

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools"
)

// refuseProjectChange refuses a call that the project's own rule stops, where a
// person would otherwise be asked about it first.
func (e *Boundary) refuseProjectChange(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) error {
	if tc.Files.ChangeRule == nil {
		return nil
	}
	command := ""
	if tc.Invocation.NativeOperation != nil {
		command = tc.Invocation.NativeOperation.Command()
	}
	targets := nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation)
	if plan, err := commandsurface.ParsePlan(args); err == nil {
		for _, file := range plan.InlineWrites() {
			targets = append(targets, hitl.NativePathTarget{Path: file.Path, Write: true})
		}
	}
	return e.Approvals.refuseProjectChange(ctx, tool, args, tc, command, targets)
}

func (e *Approvals) refuseProjectChange(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, command string, targets []hitl.NativePathTarget) error {
	if tc.Files.ChangeRule == nil {
		return nil
	}
	var changed []string
	for _, target := range targets {
		if !target.Write || target.Change == hitl.FileStaging {
			continue
		}
		path, err := tools.ApprovalFilePath(tc, target.Path)
		if err != nil {
			continue // The command refuses the operand itself.
		}
		// A Git command names its repository for what Git records there.
		if strings.HasPrefix(command, "git ") {
			if repo, err := gitrepo.Discover(path); err == nil && repo.Root == path {
				continue
			}
		}
		changed = append(changed, path)
	}
	reject := tc.RefusedProjectChange(changed...)
	if reject == nil {
		return nil
	}
	return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
}
