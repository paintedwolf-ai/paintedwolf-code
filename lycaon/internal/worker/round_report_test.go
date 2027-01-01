package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A stored report says that a round's changes are unread exactly when reading them
// failed, whatever the round changed and wherever it was saved.
func TestAStoredReportTellsUnreadChangesFromNone(t *testing.T) {
	for _, failed := range []bool{true, false} {
		for _, files := range []bool{true, false} {
			for _, refs := range []bool{true, false} {
				for _, saved := range []bool{true, false} {
					t.Run(fmt.Sprintf("failed=%v/files=%v/refs=%v/saved=%v", failed, files, refs, saved), func(t *testing.T) {
						changes := RoundChanges{observed: true, gitOnly: refs}
						if files {
							changes.Paths, changes.changed = []string{"a.go"}, &api.ChangedPathSummary{Files: 1}
						}
						if failed {
							changes = RoundChanges{Err: errors.New("disk gone")}
						}
						raw, err := json.Marshal(changes.report(nil, saved))
						testutil.FailErr(t, "store the report", err)
						var stored api.WorkerChangeReport
						testutil.FailErr(t, "read the report", json.Unmarshal(raw, &stored))
						if got := workercompletion.ChangesUnread(&stored); got != failed {
							t.Fatalf("unread = %v from %s", got, raw)
						}
					})
				}
			}
		}
	}
}
