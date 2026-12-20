package guidance

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExtractHostValuesPreservesSealedProvenance(t *testing.T) {
	if got := extractHostValues(nil); got != nil {
		t.Fatalf("extractHostValues(nil) = %#v, want nil", got)
	}
	directCall := hostsyntax.NewToolCall("watch_control", map[string]any{"handle": "w-1", "operation": "inspect"}, false)
	shellCmd := hostsyntax.ShellCommand("ls", "-la")
	reachCall := toolreach.Call{Tool: "preview_overlay", Args: map[string]any{"overlay_id": "ov-1"}}

	got := extractHostValues(map[string]any{
		"watch_inspect_call":       directCall,
		"admitted_file_read_forms": []hostsyntax.Shell{shellCmd},
		api.ToolFeedbackNextCalls:  []toolreach.Call{reachCall},
		"plain_string":             directCall.String(),
	})

	want := []hostsyntax.Encoded{shellCmd, reachCall.Text(), directCall}
	if len(got) != len(want) {
		t.Fatalf("extractHostValues returned %d values (%#v), want %d", len(got), got, len(want))
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing %T (%s) in %#v", w, w.String(), got)
		}
	}
}
