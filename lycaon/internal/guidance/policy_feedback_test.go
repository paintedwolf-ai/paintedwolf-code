package guidance

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveEmittedDataValuesIgnoresUnusedKeys(t *testing.T) {
	if got := resolveEmittedDataValues(nil, map[string]any{"a": "b"}); got != nil {
		t.Fatalf("resolveEmittedDataValues(nil, ...) = %#v, want nil", got)
	}
	directCall := hostsyntax.NewToolCall("watch_control", map[string]any{"handle": "w-1", "operation": "inspect"}, false)
	unusedCall := hostsyntax.NewToolCall("read", map[string]any{"path": "unused.go"}, false)
	shellCmd := hostsyntax.ShellCommand("ls", "-la")
	reachCall := toolreach.Call{Tool: "preview_overlay", Args: map[string]any{"overlay_id": "ov-1"}}

	data := map[string]any{
		"watch_inspect_call":       directCall,
		"unused_call":              unusedCall,
		"admitted_file_read_forms": []hostsyntax.Shell{shellCmd},
		api.ToolFeedbackNextCalls:  []toolreach.Call{reachCall},
		"plain_string":             directCall.String(),
	}

	got := resolveEmittedDataValues([]string{
		"paintedwolf.watch_inspect_call",
		"paintedwolf.admitted_file_read_forms",
		"paintedwolf.next_steps",
		"plain_string",
	}, data)

	want := []hostsyntax.Encoded{directCall, shellCmd, reachCall.Text()}
	if len(got) != len(want) {
		t.Fatalf("resolveEmittedDataValues returned %d values (%#v), want %d", len(got), got, len(want))
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing %T (%s) in %#v", w, w.String(), got)
		}
	}
	if slices.Contains(got, hostsyntax.Encoded(unusedCall)) {
		t.Errorf("unused_call must not be returned: %#v", got)
	}
}

func TestEmittedRejectValuesFollowsTemplateFieldGuards(t *testing.T) {
	whatCall := hostsyntax.NewToolCall("recall", map[string]any{"query": "a"}, false)
	causeCall := hostsyntax.NewToolCall("read", map[string]any{"path": "b.go"}, false)
	fixCall := hostsyntax.NewToolCall("command", map[string]any{"command": "ls"}, false)
	insteadCall := hostsyntax.NewToolCall("watch_control", map[string]any{"handle": "w-1", "operation": "inspect"}, false)

	fields := map[string][]hostsyntax.Encoded{
		"what":    {whatCall},
		"cause":   {causeCall},
		"why":     {causeCall},
		"fix":     {fixCall},
		"instead": {insteadCall},
	}

	// When cause == what and instead == fix, reject/_reject.md suppresses cause and instead.
	got := emittedRejectValues("same", "same", "same", "do fix", "do fix", "what", fields)
	want := []hostsyntax.Encoded{whatCall, fixCall}
	if !slices.Equal(got, want) {
		t.Fatalf("emittedRejectValues suppressed fields = %#v, want %#v", got, want)
	}

	// Context carrier round-trips fields cleanly.
	ctx := WithEmittedCopyFields(t.Context(), fields)
	if roundTrip := emittedCopyFieldsFromContext(ctx); len(roundTrip) != len(fields) {
		t.Fatalf("WithEmittedCopyFields round-trip = %#v, want %#v", roundTrip, fields)
	}
}
