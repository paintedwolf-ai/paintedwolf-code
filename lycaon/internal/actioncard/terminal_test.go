package actioncard

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every call on one terminal shares the session's fold key, whether the
// handle came back from terminal_open or is named by a later call.
func TestTerminalCallsShareTheirSession(t *testing.T) {
	open := ForResult(ResultInput{Result: api.ToolResult{Tool: "terminal_open", ToolArgs: map[string]any{"command": "python3 game.py"}, Content: "{}",
		Process: &api.ToolProcessHandle{Handle: "term-7", Running: true}}})
	send := ForResult(ResultInput{Result: api.ToolResult{Tool: "terminal_send", ToolArgs: map[string]any{"id": "term-7", "input": "1\n"}, DisplaySubject: "term-7", Content: "{}"}})
	other := ForResult(ResultInput{Result: api.ToolResult{Tool: "terminal_read", ToolArgs: map[string]any{"id": "term-8"}, DisplaySubject: "term-8", Content: "{}"}})
	closed := ForResult(ResultInput{Result: api.ToolResult{Tool: "terminal_close", CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeCompleted}}, ToolArgs: map[string]any{"id": "term-7"}, DisplaySubject: "term-7", Content: "{}"}})
	if open.FoldKey != "terminal:term-7" || send.FoldKey != open.FoldKey || closed.FoldKey != open.FoldKey || other.FoldKey == open.FoldKey {
		t.Fatalf("fold keys %q %q %q %q", open.FoldKey, send.FoldKey, closed.FoldKey, other.FoldKey)
	}
	if open.Label == "" || open.Ran.Text != "python3 game.py" {
		t.Fatalf("open card %+v", open)
	}
	for name, d := range map[string]*api.ActionDescriptor{"open": open, "send": send, "close": closed} {
		steps, _ := fact(d.Facts, api.ActionFactSteps)
		if len(steps.Sequence) != 1 || steps.Unit != "actions" {
			t.Fatalf("%s steps %+v", name, steps)
		}
		if d.Opener == nil || d.Opener.Kind != "terminal" || d.Opener.ProcessHandle != "term-7" {
			t.Fatalf("%s opener %+v", name, d.Opener)
		}
	}
	if result, _ := fact(closed.Facts, api.ActionFactResult); result.Outcome != "completed" {
		t.Fatalf("closed session result %+v", result)
	}
}

// A process can have exited before it is closed. Missing evidence says
// nothing about the process, and a failed invocation outranks stale success.
func TestTerminalObservationAndSettlementAreIndependent(t *testing.T) {
	tools := toolcontract.ToolsByOwner(toolcontract.OwnerTerminals)
	if len(tools) == 0 {
		t.Fatal("no terminal controls selected")
	}
	for _, tool := range tools {
		step := toolpresentation.SessionStep(tool)
		if step == "" {
			t.Fatalf("missing declared session step for %q", tool)
		}
		for _, tc := range []struct {
			outcome api.ToolResultOutcome
			facts   []api.ActionFact
			want    api.ActionResultOutcome
		}{
			{api.ToolResultOutcomeCompleted, nil, ""},
			{api.ToolResultOutcomeCompleted, []api.ActionFact{processFact("finished")}, ""},
			{"unknown", []api.ActionFact{resultFact(api.ActionResultOutcomeCompleted)}, ""},
			{api.ToolResultOutcomeRejected, []api.ActionFact{resultFact(api.ActionResultOutcomeCompleted)}, api.ActionResultOutcomeRefused},
			{api.ToolResultOutcomeError, []api.ActionFact{resultFact(api.ActionResultOutcomeCompleted)}, api.ActionResultOutcomeFailed},
		} {
			card := ForResult(ResultInput{Result: api.ToolResult{Tool: tool, ToolArgs: map[string]any{"id": "term-7"}, Outcome: tc.outcome, CardFacts: tc.facts}})
			if card == nil {
				t.Fatalf("%s has no card", tool)
			}
			steps, ok := fact(card.Facts, api.ActionFactSteps)
			if !ok || len(steps.Sequence) != 1 || steps.Sequence[0] != step || card.FoldKey != "terminal:term-7" {
				t.Errorf("%s %s lost the session or step: %+v", tool, tc.outcome, card)
			}
			result, ok := fact(card.Facts, api.ActionFactResult)
			if ok != (tc.want != "") || result.Outcome != tc.want {
				t.Errorf("%s %s: %+v", tool, tc.outcome, card.Facts)
			}
			process, ok := fact(card.Facts, api.ActionFactProcess)
			wantProcess, stated := fact(tc.facts, api.ActionFactProcess)
			if ok != stated || process.State != wantProcess.State {
				t.Errorf("%s %s process: %+v", tool, tc.outcome, card.Facts)
			}
		}
	}
}
