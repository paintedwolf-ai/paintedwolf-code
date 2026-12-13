package capabilityadmin

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A row suggests a host pattern only when every decision in it recorded the same one.
func TestRecentAskHostPatternIsSharedRecordedPattern(t *testing.T) {
	patterns := []string{"", "example.com", "other.org"}
	for _, first := range patterns {
		for _, second := range patterns {
			var events []authzcontext.Event
			for i, pattern := range []string{first, second} {
				raw, err := json.Marshal(authzcontext.BuildEventDetail(authzcontext.DetailInput{
					Tool: "network", Gate: string(wire.GateSecretOutbound), HostPattern: pattern,
					SubjectTitle: fmt.Sprintf("subject %d", i),
				}))
				testutil.FailErr(t, "json.Marshal failed", err)
				events = append(events, authzcontext.Event{SessionID: "s1", Outcome: authzcontext.EventOutcomeAllowed, DetailJSON: string(raw)})
			}
			rows := aggregateRecentAsks(events, nil)
			if len(rows) != 1 || rows[0].Asks != 2 {
				t.Fatalf("%q, %q: rows %+v", first, second, rows)
			}
			want := ""
			if first != "" && first == second {
				want = first
			}
			if got := rows[0].HostPattern; got != want {
				t.Errorf("%q, %q: host pattern %q, want %q", first, second, got, want)
			}
		}
	}
}
