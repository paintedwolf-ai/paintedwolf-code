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

func TestSummaryCommandFollowupPreservesPatternAndMultiplePaths(t *testing.T) {
	single := NextAction{
		Tool: "summarize", Path: "pkg/a", Task: "find tokens", Pattern: "AuthToken", Cursor: "cur-1",
		Why: "continue the pattern briefing",
	}
	gotSingle, err := single.CommandFollowup()
	testutil.FailErr(t, "single-path pattern follow-up", err)
	if !strings.Contains(gotSingle.Command, "--path 'pkg/a'") ||
		!strings.Contains(gotSingle.Command, "--pattern 'AuthToken'") ||
		!strings.Contains(gotSingle.Command, "--cursor 'cur-1'") {
		t.Fatalf("single-path follow-up missing flags: %q", gotSingle.Command)
	}

	multi := NextAction{
		Tool: "summarize", Paths: []string{"pkg/a", "pkg/b"}, Task: "find tokens", Pattern: "AuthToken", Cursor: "cur-2",
		Why: "continue the pattern briefing",
	}
	gotMulti, err := multi.CommandFollowup()
	testutil.FailErr(t, "multi-path pattern follow-up", err)
	if !strings.Contains(gotMulti.Command, "--path 'pkg/a'") ||
		!strings.Contains(gotMulti.Command, "--path 'pkg/b'") ||
		!strings.Contains(gotMulti.Command, "--pattern 'AuthToken'") ||
		!strings.Contains(gotMulti.Command, "--cursor 'cur-2'") {
		t.Fatalf("multi-path follow-up missing flags: %q", gotMulti.Command)
	}
	program, err := commandsurfacetest.Admit(t, []byte(gotMulti.Command), commandsurface.ParseOptions{})
	testutil.FailErr(t, "parse multi-path follow-up", err)
	if len(program.View(t).Statements) != 1 {
		t.Fatalf("multi-path follow-up produced %d statements", len(program.View(t).Statements))
	}
}
