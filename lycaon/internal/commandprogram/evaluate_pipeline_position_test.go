package commandprogram

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Every command knows the whole pipeline it stands in: its own words expanded,
// its neighbors as they were written.
func TestEveryCommandKnowsItsWholePipeline(t *testing.T) {
	stage := func(argv []string, position toolcontract.PipelinePosition) string {
		return toolcontract.ExecutionStage{Argv: argv, Pipeline: position}.PipelineCommandLine()
	}
	for program, want := range map[string]map[string]string{
		"echo one":                    {"echo": "echo one"},
		"echo one; basename two":      {"echo": "echo one", "basename": "basename two"},
		"W=one; echo $W | cat | head": {"echo": "echo one | cat | head", "cat": "echo $W | cat | head", "head": "echo $W | cat | head"},
		"{ echo one; } | cat":         {"echo": "echo one | cat", "cat": "{ echo one; } | cat"},
		"( basename a | cat ) | head": {"basename": "basename a | cat | head", "cat": "basename a | cat | head", "head": "( basename a | cat ) | head"},
		"f() { echo one; }; f | cat":  {"echo": "echo one | cat", "cat": "f | cat"},
		"echo one | while read v; do basename $v; done": {
			"echo": "echo one | while read v; do basename $v; done", "basename": "echo one | basename one",
		},
		"trap 'basename a | cat' EXIT; echo one": {"echo": "echo one", "basename": "basename a | cat", "cat": "basename a | cat"},
	} {
		t.Run(program, func(t *testing.T) {
			f := newEvalFixture(t)
			_, err := f.run(t, t.Context(), program)
			testutil.FailErr(t, "run program", err)
			for operation, line := range want {
				call := f.log.find(t, operation)
				if got := stage(call.argv, call.pipeline); got != line {
					t.Errorf("%s stands in %q, want %q", operation, got, line)
				}
			}
		})
	}
}
