package toolcommand

import (
	"errors"
	"strconv"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ArgvShapeObservation maps command/verify argv-shape errors to agent-public codes.
func ArgvShapeObservation(toolName string, err error) *toolrejection.ToolReject {
	if err == nil {
		return nil
	}
	if observation := ProgramSyntaxObservation(toolName, err); observation != nil {
		return observation
	}
	var redirection *argv.RedirectionError
	var budget *commandsurface.GlobBudgetError
	switch {
	case errors.Is(err, commandsurface.ErrArgvRequired):
		switch toolName {
		case toolcontract.ToolCommand:
			return toolrejection.RejectInvalidArguments(policycode.CommandArgvRequired, map[string]any{"tool": toolName})
		case toolcontract.ToolVerify:
			return &toolrejection.ToolReject{Code: policycode.VerifyCommandUndeclared, Data: map[string]any{"tool": toolName}}
		}
	case errors.Is(err, commandsurface.ErrArgvConflict):
		if toolcontract.IsClass(toolName, toolcontract.ClassProgramExecution) {
			return toolrejection.RejectInvalidArguments(policycode.CommandArgvConflict, map[string]any{"tool": toolName})
		}
	case errors.Is(err, commandsurface.ErrPipelineShape),
		errors.Is(err, commandsurface.ErrStdinSources),
		errors.Is(err, commandsurface.ErrAppendWithoutTarget):
		if toolcontract.IsClass(toolName, toolcontract.ClassProgramExecution) {
			return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": err.Error(), "tool": toolName})
		}
	case errors.As(err, &redirection):
		if toolcontract.IsClass(toolName, toolcontract.ClassCommandSurface) {
			return toolrejection.RejectInvalidArguments(policycode.CommandRedirectionUnsupported, map[string]any{
				"tool": toolName, "redirection_issue": string(redirection.Issue), "operator": redirection.Operator,
				"redirection_conflict": redirection.Issue == argv.IssueStdoutConflict ||
					redirection.Issue == argv.IssueStderrConflict || redirection.Issue == argv.IssueStdinConflict,
				"redirection_pipe":     redirection.Issue == argv.IssuePipeStdout || redirection.Issue == argv.IssuePipeStdin,
				"redirection_terminal": redirection.Issue == argv.IssueSurfaceUnsupported,
			})
		}
	case errors.As(err, &budget):
		if toolcontract.IsClass(toolName, toolcontract.ClassProgramExecution) {
			return toolrejection.RejectInvalidArguments(policycode.CommandGlobBudgetExceeded, map[string]any{
				"tool": toolName, "pattern": budget.Pattern, "glob_limit": budget.Limit, "max": strconv.Itoa(budget.Max),
			})
		}
	}
	return nil
}

func ArgvShapeReject(tool string, args map[string]any) *toolrejection.ToolReject {
	if !toolcontract.IsClass(tool, toolcontract.ClassProgramExecution) {
		return nil
	}
	_, err := commandsurface.ParsePlan(args)
	return ArgvShapeObservation(tool, err)
}
