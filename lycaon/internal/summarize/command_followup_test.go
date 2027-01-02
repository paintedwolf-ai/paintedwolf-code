package summarize

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSummaryCommandFollowupPreservesContinuationAndLiteralArguments(t *testing.T) {
	original := NextAction{Tool: "summarize", Path: "src/quote'$(false).go", Task: "explain 'quotes'", Cursor: "opaque'cursor", Why: "Continue coverage"}
	action, err := original.CommandFollowup()
	testutil.FailErr(t, "project follow-up", err)
	raw, err := json.Marshal(action)
	testutil.FailErr(t, "marshal follow-up", err)
	var wire actionWire
	testutil.FailErr(t, "read follow-up", json.Unmarshal(raw, &wire))
	if wire.Tool != "command" || wire.Kind != "continue" || wire.Args.Path != "" || wire.Args.Cursor != "" || !strings.Contains(wire.Args.Command, "--cursor") {
		t.Fatalf("follow-up=%s", raw)
	}
	program, err := commandsurfacetest.Admit(t, []byte(wire.Args.Command), commandsurface.ParseOptions{})
	testutil.FailErr(t, "parse literal follow-up", err)
	if len(program.View(t).Statements) != 1 {
		t.Fatal("follow-up arguments injected statements")
	}
	var restored NextAction
	testutil.FailErr(t, "restore action", json.Unmarshal(raw, &restored))
	roundtrip, err := json.Marshal(restored)
	testutil.FailErr(t, "marshal restored action", err)
	if string(raw) != string(roundtrip) {
		t.Fatalf("continuation roundtrip changed: %s", roundtrip)
	}
	if original.Tool != "summarize" || original.Cursor == "" {
		t.Fatal("projection changed routing identity")
	}
}

func TestSummaryCommandFollowupPreservesMultiplePathsAndPattern(t *testing.T) {
	original := NextAction{
		Tool:    "summarize",
		Paths:   []string{"dir/alpha.go", "dir/beta's.go"},
		Task:    "trace callers",
		Pattern: "needle'1",
		Cursor:  "cur-2",
		Why:     "Continue multi-path pattern briefing",
	}
	action, err := original.CommandFollowup()
	testutil.FailErr(t, "project multi-path follow-up", err)
	if action.Tool != "command" || !action.Continue {
		t.Fatalf("unexpected follow-up action: %+v", action)
	}
	for _, want := range []string{
		"--path 'dir/alpha.go'",
		"--path 'dir/beta'\\''s.go'",
		"--focus 'trace callers'",
		"--pattern 'needle'\\''1'",
		"--cursor 'cur-2'",
	} {
		if !strings.Contains(action.Command, want) {
			t.Fatalf("command %q missing %q", action.Command, want)
		}
	}
	program, err := commandsurfacetest.Admit(t, []byte(action.Command), commandsurface.ParseOptions{})
	testutil.FailErr(t, "parse multi-path follow-up", err)
	if len(program.View(t).Statements) != 1 {
		t.Fatal("follow-up command injected extra statements")
	}
}
