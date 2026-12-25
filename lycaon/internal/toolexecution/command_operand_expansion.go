package toolexecution

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcommand"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// expandCommandOperands refuses retired unquoted @scratch operands before any
// effect, then expands unquoted glob patterns within the working directory.
// Folder variables are NOT rewritten in the executable command source so
// parameter expansion (including custom IFS and quoting) stays with the
// evaluator; pre-run readers receive proven folder-variable values via
// inspectionArgsForFolderVariables. The call keeps arguments as written for
// display.
func (e *Boundary) expandCommandOperands(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc *tools.ToolContext,
) (map[string]any, error) {
	if !toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		return args, nil
	}
	if err := e.rejectRetiredScratchOperands(ctx, tool, profileID, args); err != nil {
		return nil, err
	}
	if err := e.rejectRetiredFolderVariables(ctx, tool, profileID, args, *tc); err != nil {
		return nil, err
	}
	// A plan that does not parse has nothing to expand: the handler refuses
	// that call with its own structured reason.
	if plan, err := commandsurface.ParsePlan(args); err == nil {
		return e.expandPlanOperands(ctx, tool, profileID, args, plan, tc)
	}
	return args, nil
}

// rejectRetiredScratchOperands refuses retired unquoted @scratch operands in
// command, verify, and terminal_open before any native or external execution.
func (e *Boundary) rejectRetiredScratchOperands(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
) error {
	if !toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		return nil
	}
	if retired, ok := commandsurface.FindRetiredScratchOperand(args); ok {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, retiredScratchReject(retired, tools.CommandRunsAsWritten(tool, args)))
	}
	return nil
}

// rejectRetiredFolderVariables refuses a command, verify, or terminal_open
// program before any effect when it expands a folder variable name retired in
// this engine run (via projectroot.History). It inspects both the full typed
// command program and pipeline stage forms so compound programs refuse before
// their first statement runs, while preserving args as written for display.
func (e *Boundary) rejectRetiredFolderVariables(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
) error {
	if !toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		return nil
	}
	retired := tc.Source.RootHistory.RetiredVariables()
	if len(retired) == 0 {
		return nil
	}
	checkSource := func(src string) error {
		name, rawRef, found := commandsurface.FindExpandedRetiredVariable(ctx, src, retired)
		if !found {
			return nil
		}
		rec, stale := tc.Source.RootHistory.StaleVariable(tc.Source.Roots, name)
		if !stale {
			return nil
		}
		reject := tools.RootNotAttachedCommandReject(tc, rawRef, rec, tools.CommandRunsAsWritten(tool, args))
		if e.Rejections != nil {
			return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
		}
		return reject
	}
	if cmd, _ := args["command"].(string); strings.TrimSpace(cmd) != "" {
		return checkSource(cmd)
	}
	switch raw := args["pipeline"].(type) {
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if err := checkSource(s); err != nil {
					return err
				}
			}
		}
	case []string:
		for _, s := range raw {
			if err := checkSource(s); err != nil {
				return err
			}
		}
	}
	return nil
}

// inspectionArgsForFolderVariables returns a read-only copy of args with
// proven folder-variable references resolved for pre-run readers (detection,
// approval, confinement, package preflight, secret inspection) without
// mutating the executable command source passed to the evaluator.
// Supports both the command string and pipeline array input forms.
// A command that runs as written is read as written.
func (e *Boundary) inspectionArgsForFolderVariables(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) map[string]any {
	if !toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) || tools.CommandRunsAsWritten(tool, args) {
		return args
	}
	vars := projectpaths.FolderVariables(tc)
	if len(vars) == 0 {
		return args
	}
	if cmd, _ := args["command"].(string); strings.TrimSpace(cmd) != "" {
		if updated, changed := commandsurface.ResolveFolderVariables(ctx, cmd, vars); changed {
			cloned := maps.Clone(args)
			cloned["command"] = updated
			return cloned
		}
		return args
	}
	switch raw := args["pipeline"].(type) {
	case []any:
		changed := false
		out := make([]any, len(raw))
		for i, item := range raw {
			if s, ok := item.(string); ok {
				if updated, ok := commandsurface.ResolveFolderVariables(ctx, s, vars); ok {
					out[i] = updated
					changed = true
					continue
				}
			}
			out[i] = item
		}
		if changed {
			cloned := maps.Clone(args)
			cloned["pipeline"] = out
			return cloned
		}
	case []string:
		changed := false
		out := make([]string, len(raw))
		for i, s := range raw {
			if updated, ok := commandsurface.ResolveFolderVariables(ctx, s, vars); ok {
				out[i] = updated
				changed = true
			} else {
				out[i] = s
			}
		}
		if changed {
			cloned := maps.Clone(args)
			cloned["pipeline"] = out
			return cloned
		}
	}
	return args
}

func (e *Boundary) expandPlanOperands(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	plan commandsurface.Plan,
	tc *tools.ToolContext,
) (map[string]any, error) {
	stages := plan.Stages
	expanded := false
	var err error
	if dir, ok := commandDir(plan, *tc); ok {
		confReq := e.actionConfineRequest(ctx, *tc)
		stages, expanded, err = commandsurface.ExpandGlobs(ctx, stages, commandsurface.GlobScope{
			Dir: dir, Readable: globReadable(confReq),
		})
		if err != nil {
			if reject := toolcommand.ArgvShapeObservation(tool, err); reject != nil {
				return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
			}
			return nil, err
		}
	}
	if !expanded {
		return args, nil
	}
	tc.Effects.RequestedArgs = args
	return withStages(args, stages), nil
}

// commandDir resolves the directory a plan runs in. A cwd that does not
// resolve has nothing to expand against: the handler refuses it.
func commandDir(plan commandsurface.Plan, tc tools.ToolContext) (string, bool) {
	cwd := plan.IO.Cwd
	if cwd == "" {
		cwd = "."
	}
	dir, err := tools.ApprovalFolderVariablePath(tc, cwd)
	return dir, err == nil
}

// withStages returns args carrying stages in the argument form they came in.
func withStages(args map[string]any, stages []exec.Stage) map[string]any {
	out := maps.Clone(args)
	if command, _ := args["command"].(string); strings.TrimSpace(command) != "" {
		out["command"] = commandsurface.RenderStages(stages)
		return out
	}
	lines := make([]any, len(stages))
	for i := range stages {
		lines[i] = stages[i].CommandLine()
	}
	out["pipeline"] = lines
	return out
}

// retiredScratchReject builds the structured refusal for a retired @scratch
// operand matched before execution.
func retiredScratchReject(retired commandsurface.RetiredScratchOperand, asWritten bool) *toolrejection.ToolReject {
	successor := retired.Successor
	if asWritten {
		successor = retired.Relative
	}
	return &toolrejection.ToolReject{
		Code: policycode.CommandScratchOperandRetired,
		Data: map[string]any{
			"retired_word":    retired.Word,
			"successor_word":  successor,
			"runs_as_written": asWritten,
		},
	}
}

// globReadable is the read verdict of the boundary the command launches under.
func globReadable(confReq confine.Request) func(string) bool {
	confinement, _ := confine.ConfinementFor(confReq, "operand_expansion")
	rules := confine.BoundaryOf(confinement).Filesystem
	return func(abs string) bool {
		return !confine.ControlPlanePathDenied(abs, false, confReq.SessionScratchRoot, confReq.SessionOutputRoot) &&
			rules.Verdict(confine.AccessRead, abs).Allowed
	}
}
