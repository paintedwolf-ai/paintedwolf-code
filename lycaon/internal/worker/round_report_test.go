package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A stored report says that a round's changes are unread exactly when something of
// them is not known: reading them failed, or a recovery record does not name all it
// moved. What the round changed, where it was saved, and whether the record came
// before or after the report was stored make no difference.
func TestAStoredReportTellsUnreadChangesFromNone(t *testing.T) {
	records := map[string]*recovery.InterruptedWorkingRecord{
		"none": nil,
		"whole": {
			QuarantineDir: "recovered", AffectedPaths: []layeredfs.QualifiedPath{{RootID: "root", Rel: "b.go"}},
		},
		"partial": {
			QuarantineDir: "recovered", AffectedPaths: []layeredfs.QualifiedPath{{RootID: "root", Rel: "b.go"}}, UnknownScope: true,
		},
		"unnamed": {QuarantineDir: "recovered", UnknownScope: true},
	}
	yesNo := []bool{true, false}
	for _, failed := range yesNo {
		for _, files := range yesNo {
			for _, refs := range yesNo {
				for _, saved := range yesNo {
					for name, record := range records {
						for _, later := range yesNo {
							t.Run(fmt.Sprintf("failed=%v/files=%v/refs=%v/saved=%v/record=%s/later=%v", failed, files, refs, saved, name, later), func(t *testing.T) {
								kept := keptChanges{changes: RoundChanges{observed: true, gitOnly: refs}}
								if files {
									kept.changes.Paths, kept.changes.changed = []string{"a.go"}, &api.ChangedPathSummary{Files: 1}
								}
								if failed {
									kept.changes = RoundChanges{Err: errors.New("disk gone")}
								}
								if record != nil && !later {
									kept.recovered(workspace.RecoveredFiles(*record))
								}
								report := kept.applyStorageLocations(kept.changes.report(nil, saved))
								if record != nil && later {
									addRecovered(report, workspace.RecoveredFiles(*record))
								}
								raw, err := json.Marshal(report)
								testutil.FailErr(t, "store the report", err)
								var stored api.WorkerChangeReport
								testutil.FailErr(t, "read the report", json.Unmarshal(raw, &stored))
								want := failed || record != nil && record.UnknownScope
								if got := workercompletion.ChangesUnread(&stored); got != want {
									t.Fatalf("unread = %v from %s", got, raw)
								}
								if stored.ChangesInRecoveryFolder != (record != nil) {
									t.Fatalf("recovery folder = %v from %s", stored.ChangesInRecoveryFolder, raw)
								}
								if record != nil {
									for _, path := range record.AffectedPaths {
										if !slices.Contains(stored.ChangedPaths, path.Rel) {
											t.Fatalf("recovered %s is not in %s", path.Rel, raw)
										}
									}
								}
							})
						}
					}
				}
			}
		}
	}
}
