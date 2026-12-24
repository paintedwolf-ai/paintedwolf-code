package detectionpack

import (
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// boundProcesses projects the stages the host is about to run from the argv it
// runs them with. Only a script handed to a shell is split as text.
func boundProcesses(stages []toolcontract.ExecutionStage) []commandProcess {
	out := make([]commandProcess, 0, len(stages))
	for _, stage := range stages {
		out = append(out, commandProcess{
			argv: append([]string(nil), stage.Argv...), commandLine: hitl.StageCommandLine(stage),
			pipelineLine: NormalizeCommandLine(hitl.StagePipelineLine(stage)),
			directory:    stage.Directory, actionID: stage.ExecutionID,
		})
		script, ok := inlineShellScript(resolveBoundStage(stage.Argv))
		if !ok {
			continue
		}
		for _, inner := range expandInlineShellScripts(textProcesses(script, stage.Directory), 1) {
			inner.pipelineLine = NormalizeCommandLine(stage.Pipeline.Around(inner.pipelineLine))
			inner.actionID = stage.ExecutionID
			out = append(out, inner)
		}
	}
	return out
}
