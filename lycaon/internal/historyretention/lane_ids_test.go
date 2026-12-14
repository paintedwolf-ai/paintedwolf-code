package historyretention

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/pkg/api"
)

// Lanes named by a directory or a local-data bucket must be declared lane ids,
// so Storage settings can label every lane the host reports.
func TestEveryReportedLaneIsADeclaredLaneID(t *testing.T) {
	declared := api.AllHistoryStorageLaneIdValues()
	var named []string
	named = append(named, directoryLanes()...)
	for _, id := range localdata.Catalog() {
		if id != localdata.BucketWorkerBranches {
			named = append(named, id)
		}
	}
	for _, file := range databaseLanes {
		named = append(named, string(file.id))
	}
	for _, name := range named {
		if !slices.Contains(declared, api.HistoryStorageLaneId(name)) {
			t.Errorf("lane %q is not a declared HistoryStorageLaneId", name)
		}
	}
}
