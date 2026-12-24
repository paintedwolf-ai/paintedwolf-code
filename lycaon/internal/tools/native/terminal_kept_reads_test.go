package native

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
)

// A read moves the terminal's position, so the text it returned exists nowhere
// else afterwards. Whichever tool read it hands it over to keep.
func TestEveryTerminalReadHandsOverWhatItReturned(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"terminal_open", "terminal_read", "terminal_send", "terminal_snapshot", "terminal_close"}})
	testutil.FailErr(t, "write script", os.WriteFile(filepath.Join(f.Dir, "talk.sh"), []byte("#!/bin/sh\nstty -echo\necho first-words\nwhile IFS= read -r line; do echo \"heard-$line\"; done\n"), 0o700))
	call := func(tool string, args map[string]any, handler tools.ToolHandler, reply any) *tools.KeptResult {
		t.Helper()
		out := &tools.ToolInvocationOut{}
		raw, err := f.Invoke(t, t.Context(), tool, args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Effects.Out = out
			return handler(ctx, args, tc)
		})
		testutil.FailErr(t, tool, err)
		testutil.FailErr(t, "decode reply of "+tool, json.Unmarshal([]byte(raw), reply))
		return out.KeptResult
	}
	keptRead := func(kept *tools.KeptResult) terminal.TerminalReadResult {
		t.Helper()
		if kept == nil || len(kept.Sources) == 0 {
			t.Fatalf("the read was not handed over with its source: %+v", kept)
		}
		var read terminal.TerminalReadResult
		testutil.FailErr(t, "decode kept read", json.Unmarshal([]byte(kept.Text), &read))
		return read
	}

	var opened terminal.OpenResult
	call("terminal_open", map[string]any{"command": "./talk.sh"}, terminal.OpenHandler(f.Background), &opened)

	var sent terminal.SendResult
	kept := call("terminal_send", map[string]any{"id": opened.ID, "input": "one{Enter}", "observe": "delta"}, terminal.SendHandler(f.Background), &sent)
	if sent.Delta == nil || sent.Delta.Text == "" || !reflect.DeepEqual(keptRead(kept), *sent.Delta) {
		t.Fatalf("send returned %+v, kept %+v", sent.Delta, kept)
	}

	call("terminal_send", map[string]any{"id": opened.ID, "input": "two{Enter}", "observe": "ack"}, terminal.SendHandler(f.Background), &sent)
	var heard strings.Builder
	testutil.WaitFor(t, "the answer to be read", func() bool {
		var read terminal.TerminalReadResult
		kept := call("terminal_read", map[string]any{"id": opened.ID}, terminal.ReadHandler(f.Background), &read)
		if read.Text == "" {
			if kept != nil {
				t.Fatalf("a read without new text was kept: %+v", kept)
			}
			return strings.Contains(heard.String(), "heard-two")
		}
		if !reflect.DeepEqual(keptRead(kept), read) {
			t.Fatalf("read returned %+v, kept %+v", read, kept)
		}
		heard.WriteString(read.Text)
		return false
	})

	var shown terminal.SnapshotResult
	kept = call("terminal_snapshot", map[string]any{"id": opened.ID}, terminal.SnapshotHandler(f.Background), &shown)
	var screen terminal.SnapshotResult
	if kept == nil {
		t.Fatal("the screen was not handed over")
	}
	testutil.FailErr(t, "decode kept screen", json.Unmarshal([]byte(kept.Text), &screen))
	if !reflect.DeepEqual(screen, shown) {
		t.Fatalf("screen %+v, kept %+v", shown, screen)
	}
}
