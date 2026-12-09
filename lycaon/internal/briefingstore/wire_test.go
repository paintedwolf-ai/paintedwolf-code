package briefingstore

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The wire requires a result's summary list, so a record without section text sends an empty list.
func TestSnapshotResultSummaryIsAListWithoutSections(t *testing.T) {
	f := newFixture(t)
	ctx, epoch := t.Context(), f.epoch(t)
	req, _ := request("card", "change", "evidence")
	record := briefing.Record{ID: briefing.RecordID(req.ProfileID, req.Version, nil), ProfileID: req.ProfileID, Version: req.Version}
	testutil.FailErr(t, "put record", f.store.PutRecord(ctx, project, epoch, record))
	settled, err := f.store.Resolve(ctx, req, epoch, nil, record.ID)
	testutil.FailErr(t, "resolve", err)
	if !settled.Applied {
		t.Fatal("resolve did not apply")
	}
	snapshot, err := f.store.Snapshot(ctx, SnapshotQuery{ProjectID: project, ProfileID: req.ProfileID, Version: req.Version, Policy: briefing.QueuedPolicy, TargetKey: "card"})
	testutil.FailErr(t, "snapshot", err)
	if snapshot.Result == nil {
		t.Fatal("snapshot has no result")
	}
	encoded, err := json.Marshal(snapshot.Result)
	testutil.FailErr(t, "encode result", err)
	var wire struct {
		Summary *[]json.RawMessage `json:"summary"`
	}
	testutil.FailErr(t, "decode result", json.Unmarshal(encoded, &wire))
	if wire.Summary == nil || len(*wire.Summary) != 0 {
		t.Fatalf("summary = %s", encoded)
	}
}
