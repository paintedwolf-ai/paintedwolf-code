package toolcontract

import (
	"strings"

	"github.com/lycaon/lycaon/internal/argv"
)

// ExecutionStage is bound execution-plane data shared by admission, dispatch
// and detection. Argv is decoded data, never reparsed shell text. The command
// line and the pipeline are canonical projections of that data, not evidence.
// The retaining execution caller meters and freezes these values for its lifetime.
type ExecutionStage struct {
	ExecutionID string
	OperationID string
	Argv        []string
	// Directory is the absolute directory the stage runs in. Empty is unknown.
	Directory string
	// Assignments is the source text of the variables set for this command
	// alone. Their values stay unexpanded: one may be a secret.
	Assignments string
	Pipeline    PipelinePosition
}

// PipelinePosition is the source text of the commands a pipe connects a stage
// to, on either side. The zero value stands alone.
type PipelinePosition struct {
	Before, After string
}

// Within places a position inside a command that itself stands in a pipeline.
func (p PipelinePosition) Within(outer PipelinePosition) PipelinePosition {
	return PipelinePosition{Before: joinPipeline(outer.Before, p.Before), After: joinPipeline(p.After, outer.After)}
}

// Around renders the whole pipeline with command in this position.
func (p PipelinePosition) Around(command string) string {
	return joinPipeline(p.Before, command, p.After)
}

func joinPipeline(commands ...string) string {
	present := make([]string, 0, len(commands))
	for _, command := range commands {
		if command != "" {
			present = append(present, command)
		}
	}
	return strings.Join(present, " | ")
}

// CommandLine renders the stage's argv so that it parses back to itself.
func (s ExecutionStage) CommandLine() string {
	if len(s.Argv) == 0 {
		return ""
	}
	return argv.JoinCommandLine(nil, s.Argv[0], s.Argv[1:])
}

// PipelineCommandLine renders the whole pipeline around the stage, with the
// variables set for it. Only the stage's own words are expanded; its neighbors
// expand in their own turn.
func (s ExecutionStage) PipelineCommandLine() string {
	command := s.CommandLine()
	if s.Assignments != "" {
		command = s.Assignments + " " + command
	}
	return s.Pipeline.Around(command)
}

// CloneExecutionStages detaches stage argv at an invocation boundary. The caller
// includes these retained bytes in its existing program memory reservation.
func CloneExecutionStages(stages []ExecutionStage) []ExecutionStage {
	result := append([]ExecutionStage(nil), stages...)
	for index := range result {
		result[index].Argv = append([]string(nil), result[index].Argv...)
	}
	return result
}
