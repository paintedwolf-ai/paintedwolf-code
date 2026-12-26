package hitl

import (
	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// StageCommandLine renders a stage's argv so that it parses back to itself.
func StageCommandLine(stage toolcontract.ExecutionStage) string {
	if len(stage.Argv) == 0 {
		return ""
	}
	return argv.JoinCommandLine(nil, stage.Argv[0], stage.Argv[1:])
}

// StagePipelineLine renders the whole pipeline around the stage, with the
// variables set for it. Only the stage's own words are expanded; its neighbors
// expand in their own turn.
func StagePipelineLine(stage toolcontract.ExecutionStage) string {
	command := StageCommandLine(stage)
	if stage.Assignments != "" {
		command = stage.Assignments + " " + command
	}
	return stage.Pipeline.Around(command)
}

// BoundCommands projects reached execution argv for authored command rules and
// screened approval presentation. Display strings never supply command identity.
func (in ActionInvocation) BoundCommands() []string {
	if in.BoundStages == nil {
		return nil
	}
	commands := make([]string, 0, len(in.BoundStages))
	for _, stage := range in.BoundStages {
		if len(stage.Argv) == 0 || stage.Argv[0] == "" {
			return nil
		}
		commands = append(commands, StageCommandLine(stage))
	}
	return commands
}
