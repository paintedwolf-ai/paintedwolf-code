package commandprogram

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// retiredCheckTool ran one check a call before verify was a command.
const retiredCheckTool = "verify"

// RecordedCheck reads the check a recorded call stated, from its arguments
// alone. Text is what it checks; a check without a command of its own answers
// with the project's declared command. A check that is only part of its program
// answers with the whole program, whose other parts may move or change what it
// checks. Calls recorded before verify was a command keep the
// meaning they were made with.
func RecordedCheck(ctx context.Context, tool string, args map[string]any, declared string) (text string, stated bool) {
	source, _ := args["command"].(string)
	if tool == retiredCheckTool {
		if line := commandsurface.PrimaryCommandLine(args, nil); line != "" {
			return line, true
		}
		return declared, true
	}
	if tool != toolcontract.ToolCommand {
		return source, false
	}
	if requested, _ := args["verification"].(bool); requested {
		return source, true
	}
	if !strings.Contains(source, CheckCommand) {
		return source, false
	}
	checks, whole := submittedChecks(ctx, source)
	switch all := checks.All(); {
	case len(all) == 0:
		return source, false
	case !whole:
		return source, true
	case all[0].Piped:
		return all[0].Text, true
	case all[0].Objective == "":
		return declared, true
	default:
		return source, true
	}
}

// submittedChecks reads the checks of source, and whether one check is all of
// it. Text the engine would refuse states none.
func submittedChecks(ctx context.Context, source string) (_ *Checks, whole bool) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil, false
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil, false
	}
	parsed, err := commandsurface.ParseAdmitted(ctx, memory, []byte(source), commandsurface.ParseOptions{SourceName: "record"})
	if err != nil {
		return nil, false
	}
	defer func() { _ = parsed.Close() }()
	snapshot, err := parsed.SnapshotWithMemory(ctx, memory)
	if err != nil {
		return nil, false
	}
	defer func() { _ = snapshot.Close() }()
	checks, err := ReadChecks(source, snapshot.Plan.Statements)
	if err != nil {
		return nil, false
	}
	return checks, len(snapshot.Plan.Statements) == 1 && onePipeline(snapshot.Plan.Statements[0])
}

func onePipeline(s commandsurface.Statement) bool {
	if pipe, ok := s.Command.(commandsurface.BinaryCommand); ok && pipe.Operator == "|" {
		stages := pipelineStages(pipe)
		last, ok := stages[len(stages)-1].Command.(commandsurface.SimpleCommand)
		return ok && checkStatement(last)
	}
	command, ok := s.Command.(commandsurface.SimpleCommand)
	return ok && checkStatement(command)
}
