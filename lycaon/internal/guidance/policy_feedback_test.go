package guidance

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveEmittedDataValuesIgnoresUnusedKeys(t *testing.T) {
	if got := resolveEmittedDataValues("", nil, map[string]any{"a": "b"}); got != nil {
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

	rendered := directCall.String() + " " + shellCmd.String() + " " + reachCall.Text().String() + " " + directCall.String()
	s0 := 0
	e0 := len(directCall.String())
	s1 := e0 + 1
	e1 := s1 + len(shellCmd.String())
	s2 := e1 + 1
	e2 := s2 + len(reachCall.Text().String())
	s3 := e2 + 1
	e3 := s3 + len(directCall.String())

	got := resolveEmittedDataValues(rendered, []oarcore.EmittedBinding{
		{Name: "paintedwolf.watch_inspect_call", Start: s0, End: e0},
		{Name: "paintedwolf.admitted_file_read_forms", Start: s1, End: e1},
		{Name: "paintedwolf.next_steps", Start: s2, End: e2},
		{Name: "plain_string", Start: s3, End: e3},
	}, data)

	want := []hostsyntax.Encoded{directCall, shellCmd, reachCall.Text()}
	if len(got) != len(want) {
		t.Fatalf("resolveEmittedDataValues returned %d values (%#v), want %d", len(got), got, len(want))
	}
	var gotVals []hostsyntax.Encoded
	for _, ev := range got {
		if rendered[ev.Start:ev.End] != ev.Value.String() {
			t.Errorf("span [%d:%d]=%q != %q", ev.Start, ev.End, rendered[ev.Start:ev.End], ev.Value.String())
		}
		gotVals = append(gotVals, ev.Value)
	}
	for _, w := range want {
		if !slices.Contains(gotVals, w) {
			t.Errorf("missing %T (%s) in %#v", w, w.String(), got)
		}
	}
	if slices.Contains(gotVals, hostsyntax.Encoded(unusedCall)) {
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
