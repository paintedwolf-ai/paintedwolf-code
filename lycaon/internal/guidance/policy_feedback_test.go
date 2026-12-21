package guidance

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/pongoplain"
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

func TestComposedFieldAndContextCarrier(t *testing.T) {
	call := hostsyntax.NewToolCall("recall", map[string]any{"query": "a"}, false)
	if plain, ok := composedField("plain", 0, nil).(string); !ok || plain != "plain" {
		t.Fatalf("composedField without values = %T(%v), want plain string", composedField("plain", 0, nil), composedField("plain", 0, nil))
	}
	span := pongoplain.EmittedValue{Start: 2, End: 2 + len(call.String()), Value: call}
	if _, ok := composedField(call.String(), 2, []pongoplain.EmittedValue{span}).(pongoplain.ComposedValue); !ok {
		t.Fatalf("composedField with values did not return pongoplain.ComposedValue")
	}
	fields := map[string][]pongoplain.EmittedValue{"fix": {span}}
	ctx := WithEmittedCopyFields(t.Context(), fields)
	if roundTrip := emittedCopyFieldsFromContext(ctx); len(roundTrip) != 1 || len(roundTrip["fix"]) != 1 {
		t.Fatalf("WithEmittedCopyFields round-trip = %#v, want %#v", roundTrip, fields)
	}
}
