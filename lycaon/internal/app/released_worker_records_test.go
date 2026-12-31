package app

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestReleasedWorkerRoundRecords(t *testing.T) {
	testdbfixture.ReleasedWorkers(t, func(t *testing.T, store *db.Store, project string) {
		var readers recordrelations.Readers
		source := appWorkerRosterSource{records: workerrecords.New(store), rootSession: "coord"}
		coordinationrecords.Bind(&readers, coordinationrecords.Deps{SessionID: "coord", Workers: source})
		rows, gaps, err := readers.WorkerRounds(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read released rounds", err)
		if len(gaps) != 0 || len(rows) != 6 {
			t.Fatalf("project %s rows %+v, gaps %v", project, rows, gaps)
		}
		for _, row := range rows {
			if row.ResultHandle == nil || row.OverlayId == nil || *row.ResultHandle != *row.OverlayId {
				t.Fatalf("lost result identity: %+v", row)
			}
			wantChanged := int64(0)
			if *row.ResultHandle == "result-saved" {
				wantChanged = 1
			}
			if row.Changed == nil || *row.Changed != wantChanged {
				t.Fatalf("%s changed = %v, want %d", *row.ResultHandle, row.Changed, wantChanged)
			}
		}
	})
}
