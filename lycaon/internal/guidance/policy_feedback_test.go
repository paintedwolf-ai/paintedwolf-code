package guidance

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveEmittedDataValuesUsesFormatterSpansWithoutInventing(t *testing.T) {
	if got := resolveEmittedDataValues(nil, map[string]any{"a": "b"}); got != nil {
		t.Fatalf("resolveEmittedDataValues(nil, ...) = %#v, want nil", got)
	}
	directCall := hostsyntax.NewToolCall("watch_control", map[string]any{"handle": "w-1", "operation": "inspect"}, false)
	unusedCall := hostsyntax.NewToolCall("read", map[string]any{"path": "unused.go"}, false)
	shellA := hostsyntax.ShellCommand("ls", "-la")
	shellB := hostsyntax.ShellCommand("git", "status")
	reachCall := toolreach.Call{Tool: "preview_overlay", Args: map[string]any{"overlay_id": "ov-1"}}

	data := map[string]any{
		"watch_inspect_call":       directCall,
		"unused_call":              unusedCall,
		"admitted_file_read_forms": []hostsyntax.Shell{shellA, shellB},
		api.ToolFeedbackNextCalls:  []toolreach.Call{reachCall},
		"plain_dup":                directCall.String(),
		"show_real":                true,
	}

	// Plain duplicate precedes the real binding, with multibyte UTF-8 whitespace & punctuation,
	// conditional composition, repeated host binding, and slice elements formatted by oarcore.
	tmpl := "\u2003⚠️ {{ plain_dup }} — {% if show_real %}{{ paintedwolf.watch_inspect_call }} / {{ paintedwolf.watch_inspect_call }} / {{ paintedwolf.admitted_file_read_forms }} / {{ paintedwolf.next_steps }}{% endif %} \n"
	facts := map[string]any{
		"plain_dup":                            directCall.String(),
		"show_real":                            true,
		"paintedwolf.watch_inspect_call":       directCall.String(),
		"paintedwolf.admitted_file_read_forms": []string{shellA.String(), shellB.String()},
		"paintedwolf.next_steps":               reachCall.Text().String(),
	}
	trimmed, lead, bindings := renderFieldTemplateWithBindings(tmpl, facts)
	rawSpans := resolveEmittedDataValues(bindings, data)

	// Expect exact 4 spans: 2x directCall + shellA + shellB.
	// plain_dup (preceding) and next_steps (no formatter spans in data) must NOT be credited/invented.
	if len(rawSpans) != 4 {
		t.Fatalf("resolveEmittedDataValues returned %d spans (%#v), want 4 (no plain_dup, no invented next_steps)", len(rawSpans), rawSpans)
	}
	var gotVals []hostsyntax.Encoded
	for _, ev := range rawSpans {
		s := ev.Start - lead
		e := ev.End - lead
		if trimmed[s:e] != ev.Value.String() {
			t.Errorf("trimmed[%d:%d]=%q != %q", s, e, trimmed[s:e], ev.Value.String())
		}
		gotVals = append(gotVals, ev.Value)
	}
	if slices.Contains(gotVals, hostsyntax.Encoded(unusedCall)) {
		t.Errorf("unused_call must not be returned: %#v", rawSpans)
	}
	if slices.Contains(gotVals, hostsyntax.Encoded(reachCall.Text())) {
		t.Errorf("next_steps without formatter spans must not be invented: %#v", rawSpans)
	}
	// Verify the first occurrence (plain_dup) is strictly before the first credited directCall span.
	firstPlainIdx := strings.Index(trimmed, directCall.String())
	if firstPlainIdx < 0 || rawSpans[0].Start-lead <= firstPlainIdx {
		t.Fatalf("first credited span %d must be strictly after preceding plain duplicate at %d", rawSpans[0].Start-lead, firstPlainIdx)
	}

	// Mismatched shell element spans (provenance unavailable) must not invent spans.
	if got := appendEncodedSpans(nil, oarcore.EmittedBinding{Name: "admitted_file_read_forms", Start: 0, End: 20}, []hostsyntax.Shell{shellA, shellB}); len(got) != 0 {
		t.Fatalf("shell slice without formatter Elements must not invent spans: %#v", got)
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
