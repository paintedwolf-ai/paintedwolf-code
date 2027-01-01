package loopwake

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// A wait on a watch that is not open names the open ones of its session.
func TestWaitOnUnknownWatchNamesTheOpenOnes(t *testing.T) {
	t.Parallel()
	h := newWholeSetHarness(t, "parent-unknown-watch")
	var open []string
	for count := range 3 {
		if count > 0 {
			open = append(open, h.registerProcessWatch(t).Handle)
		}
		_, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "watch_match", "handles": []any{"watch-999"}}},
			"timeout_ms": 60000,
		})
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.WatchHandleUnknown || reject.Data["none_open"] != (count == 0) {
			t.Fatalf("%d open: refusal = %+v (err=%v)", count, reject, err)
		}
		named, _ := reject.Data["open_handles"].([]string)
		if !slices.Equal(named, slices.Sorted(slices.Values(open))) {
			t.Fatalf("named watches = %v, want %v", named, open)
		}
	}
}
