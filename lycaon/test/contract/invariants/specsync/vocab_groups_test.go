package specsync

import (
	"strings"
	"testing"
)

func TestOrderedGroupDriftDistinguishesDriftKinds(t *testing.T) {
	t.Parallel()
	want := []string{"pending", "queued", "running", "waiting_for_owner"}

	cases := []struct {
		name        string
		got         []string
		wantFinding string
	}{
		{name: "exact match", got: []string{"pending", "queued", "running", "waiting_for_owner"}},
		{name: "missing member", got: []string{"pending", "queued", "running"}, wantFinding: "missing=[waiting_for_owner]"},
		{name: "extra member", got: []string{"pending", "queued", "running", "waiting_for_owner", "completed"}, wantFinding: "extra=[completed]"},
		{name: "duplicate member", got: []string{"pending", "queued", "queued", "running", "waiting_for_owner"}, wantFinding: "duplicate=[queued]"},
		{name: "order drift", got: []string{"waiting_for_owner", "running", "queued", "pending"}, wantFinding: "order drift"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg := orderedGroupDrift("WatchRunStatusUnsettledValues", want, tc.got)
			if tc.wantFinding == "" {
				if msg != "" {
					t.Fatalf("unexpected drift: %q", msg)
				}
				return
			}
			if !strings.Contains(msg, tc.wantFinding) {
				t.Fatalf("drift %q missing expected marker %q", msg, tc.wantFinding)
			}
		})
	}
}
