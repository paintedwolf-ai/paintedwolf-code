package inject

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/pkg/api"
)

// For every catalog tool and every way its call can end, a refused change is
// resolved exactly when that call is recorded as changing the refused path.
func TestRefusedChangeFollowsRecordedChanges(t *testing.T) {
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native tool manifest: %v", err)
	}
	for _, row := range cfg.ToolContractRows() {
		for _, code := range []string{"", "COMMAND_FAILED"} {
			for _, recorded := range []string{"a.go", "b.go", ""} {
				later := receiptMessage(receiptSpec{batch: "later", call: "later", tool: row.Tool, digest: "later", code: code, args: map[string]any{"path": "a.go"}})
				changes := PathChanges{}
				if recorded != "" {
					changes[recorded] = map[string]bool{"later": true}
				}
				got := projectExecutionState([]api.Message{rejectedWrite("refused", "a.go"), later}, "", changes)
				state, retired := retiredState(got, "refused")
				if resolved := retired && state == reminderResolved; resolved != (recorded == "a.go") {
					t.Errorf("%s ending %q recorded as changing %q: resolved = %v", row.Tool, code, recorded, resolved)
				}
			}
		}
	}
}

// Only calls after a refused change can have made it, and a window without a
// refused path reads nothing.
func TestPathChangesAskAboutLaterCalls(t *testing.T) {
	command := func(call string) api.Message {
		return receiptMessage(receiptSpec{batch: call, call: call, tool: "command", digest: call})
	}
	var reads int
	var calls, paths []string
	read := func(_ context.Context, _ *api.Session, toolCallIDs, refused []string) (map[string]map[string]bool, error) {
		reads++
		calls, paths = toolCallIDs, refused
		return nil, nil
	}
	if _, err := ReadPathChanges(t.Context(), read, &api.Session{}, []api.Message{command("one"), command("two")}); err != nil || reads != 0 {
		t.Fatalf("a window without a refused path read %d times, err %v", reads, err)
	}
	window := []api.Message{command("before"), rejectedWrite("refused", "a.go"), command("after")}
	if _, err := ReadPathChanges(t.Context(), read, &api.Session{}, window); err != nil {
		t.Fatal(err)
	}
	if reads != 1 || !slices.Equal(calls, []string{"after"}) || !slices.Equal(paths, []string{"a.go"}) {
		t.Fatalf("read %d times for calls %v and paths %v", reads, calls, paths)
	}
}
