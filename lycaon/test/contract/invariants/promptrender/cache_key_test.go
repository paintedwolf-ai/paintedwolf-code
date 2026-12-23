package promptrender

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// An uncacheable input beside a host value takes the projected key; the host
// value must still key by its text there.
func TestProjectedRenderKeyFollowsHostValueText(t *testing.T) {
	key := func(resultID string) string {
		return renderCacheKeyForVars("tpl", "r1", nil, map[string]any{
			"uncacheable": func() {},
			"call":        hostsyntax.NewToolCall("update_progress", map[string]any{"acknowledge_results": []string{resultID}}, false),
		})
	}
	first, again, other := key("res-1"), key("res-1"), key("res-2")
	if first == "" || first != again || first == other {
		t.Fatalf("projected keys: res-1=%q res-1 again=%q res-2=%q", first, again, other)
	}
}
