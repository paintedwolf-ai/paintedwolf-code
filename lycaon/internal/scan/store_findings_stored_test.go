package scan

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStoreReadDistinguishesZeroFindingsStoredFromUnknown(t *testing.T) {
	database := testdbfixture.Open(t, "findings-stored.db")
	root := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, root)
	store := NewSQLStore(database)
	ctx := t.Context()

	insertCompleted := func(id, ingestJSON string) *api.CodeScan {
		t.Helper()
		run := authorityScan(id, "assessment-"+id, root, "snapshot", "sast", api.ScanTargetFull, nil)
		testutil.FailErr(t, "insert "+id, store.Runs.Insert(ctx, run, nil, ""))
		_, err := database.ExecContext(ctx,
			`UPDATE code_scans SET status = ?, result_json = ?, ingest_json = ? WHERE id = ?`,
			string(api.CodeScanStatusComplete), `{"findings_count":10}`, ingestJSON, id,
		)
		testutil.FailErr(t, "update "+id, err)
		got, err := store.Reads.Get(ctx, id)
		testutil.FailErr(t, "get "+id, err)
		return got
	}

	// (a) Completed scan with all findings hidden: known count 0 is serialized.
	allHidden := insertCompleted("scan-all-hidden", `{"findings":[],"ignored":[],"findings_count":10,"findings_stored":0}`)
	if allHidden.FindingsCount != 10 {
		t.Fatalf("all-hidden FindingsCount = %d, want 10", allHidden.FindingsCount)
	}
	if allHidden.FindingsStored == nil || *allHidden.FindingsStored != 0 {
		t.Fatalf("all-hidden FindingsStored = %v, want *0", allHidden.FindingsStored)
	}
	rawHidden, err := json.Marshal(allHidden)
	testutil.FailErr(t, "marshal all-hidden", err)
	var hiddenJSON map[string]any
	testutil.FailErr(t, "unmarshal all-hidden", json.Unmarshal(rawHidden, &hiddenJSON))
	if got, ok := hiddenJSON["findings_stored"]; !ok || got != float64(0) {
		t.Fatalf("all-hidden JSON findings_stored = (%v, %v), want (0, true); raw=%s", got, ok, string(rawHidden))
	}

	// (b) Completed scans with empty or unreadable ingest_json: count is unknown and omitted.
	for _, tc := range []struct {
		id     string
		ingest string
	}{
		{id: "scan-empty-ingest", ingest: ""},
		{id: "scan-corrupt-ingest", ingest: "{not-json"},
	} {
		unknown := insertCompleted(tc.id, tc.ingest)
		if unknown.FindingsCount != 10 {
			t.Fatalf("%s FindingsCount = %d, want 10", tc.id, unknown.FindingsCount)
		}
		if unknown.FindingsStored != nil {
			t.Fatalf("%s FindingsStored = %d, want nil", tc.id, *unknown.FindingsStored)
		}
		rawUnknown, err := json.Marshal(unknown)
		testutil.FailErr(t, "marshal "+tc.id, err)
		var unknownJSON map[string]any
		testutil.FailErr(t, "unmarshal "+tc.id, json.Unmarshal(rawUnknown, &unknownJSON))
		if val, ok := unknownJSON["findings_stored"]; ok {
			t.Fatalf("%s JSON unexpectedly included findings_stored=%v; raw=%s", tc.id, val, string(rawUnknown))
		}
	}
}
