package modelcall

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/turnclass"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestClassifyTurnReadsTheDeclaredClass(t *testing.T) {
	withTools := []tools.ToolMeta{{Name: "update_progress"}}
	for _, declared := range []turnclass.Class{turnclass.Orchestration, turnclass.Open, ""} {
		if got := ClassifyTurn(CompletionRequest{TurnClass: declared}); got != turnclass.Open {
			t.Fatalf("declared %q without tools = %q, want open", declared, got)
		}
		want := declared
		if want == "" {
			want = turnclass.Orchestration
		}
		if got := ClassifyTurn(CompletionRequest{Tools: withTools, TurnClass: declared}); got != want {
			t.Fatalf("declared %q with tools = %q, want %q", declared, got, want)
		}
	}
}
