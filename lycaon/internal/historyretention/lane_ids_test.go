package historyretention

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Lanes named by a directory, local-data bucket, or physical SQLite file must
// be declared lane ids, so Storage settings can label every lane the host reports.
func TestEveryReportedLaneIsADeclaredLaneID(t *testing.T) {
	declared := api.AllHistoryStorageLaneIdValues()
	var named []string
	named = append(named, directoryLanes()...)
	for _, id := range localdata.Catalog() {
		if id != localdata.BucketWorkerBranches {
			named = append(named, id)
		}
	}
	const sampleStore = "/tmp/sample.sqlite"
	for _, filePath := range enginepaths.SQLiteFiles(sampleStore) {
		laneID, ok := databaseLaneID(sampleStore, filePath)
		if !ok {
			t.Fatalf("physical SQLite file %q did not project to a declared HistoryStorageLaneId", filePath)
		}
		named = append(named, string(laneID))
	}
	for _, name := range named {
		if !slices.Contains(declared, api.HistoryStorageLaneId(name)) {
			t.Errorf("lane %q is not a declared HistoryStorageLaneId", name)
		}
	}
}

// Physical SQLite files from enginepaths.SQLiteFiles must project bijectively
// onto declared store.db* HistoryStorageLaneId values with exact per-file sizes,
// even when the store uses a nonstandard filename.
func TestDatabaseLanesProjectPhysicalSQLiteFilesToDeclaredIDs(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "custom-archive #2.sqlite")
	database := testdbfixture.OpenPath(t, storePath)

	// Seed an unrelated store.db and an undeclared companion suffix to verify
	// neither leaks into reported database lanes.
	testutil.FailErr(t, "seed unrelated store.db", os.WriteFile(filepath.Join(root, "store.db"), bytes.Repeat([]byte("u"), 777), 0o600))
	testutil.FailErr(t, "seed undeclared companion", os.WriteFile(storePath+"-extra", bytes.Repeat([]byte("x"), 555), 0o600))

	expectedByPath := map[string]api.HistoryStorageLaneId{
		storePath:              api.HistoryStorageLaneStoreDB,
		storePath + "-wal":     api.HistoryStorageLaneStoreDBWAL,
		storePath + "-shm":     api.HistoryStorageLaneStoreDBSHM,
		storePath + "-journal": api.HistoryStorageLaneStoreDBJournal,
	}
	files := enginepaths.SQLiteFiles(storePath)
	if len(files) != len(expectedByPath) {
		t.Fatalf("enginepaths.SQLiteFiles returned %d files (%v), want %d", len(files), files, len(expectedByPath))
	}
	expectedBytes := make(map[api.HistoryStorageLaneId]int64, len(files))
	for i, filePath := range files {
		wantLane, known := expectedByPath[filePath]
		if !known {
			t.Fatalf("unexpected physical SQLite file %q", filePath)
		}
		laneID, ok := databaseLaneID(storePath, filePath)
		if !ok || laneID != wantLane {
			t.Fatalf("databaseLaneID(%q, %q) = (%q, %v), want (%q, true)", storePath, filePath, laneID, ok, wantLane)
		}
		if _, dup := expectedBytes[wantLane]; dup {
			t.Fatalf("duplicate projected lane ID %q for physical file %q", wantLane, filePath)
		}
		if filePath != storePath {
			// Write distinguishable sizes for each SQLite sidecar companion.
			size := 111 * (i + 1)
			testutil.FailErr(t, "seed companion "+filePath, os.WriteFile(filePath, bytes.Repeat([]byte{byte('a' + i)}, size), 0o600))
		}
		info, err := os.Stat(filePath)
		testutil.FailErr(t, "stat physical file "+filePath, err)
		expectedBytes[wantLane] = info.Size()
	}

	// Bidirectional check: projected lanes must equal every declared store.db* lane ID.
	var declaredDB []api.HistoryStorageLaneId
	for _, id := range api.AllHistoryStorageLaneIdValues() {
		if strings.HasPrefix(string(id), string(api.HistoryStorageLaneStoreDB)) {
			declaredDB = append(declaredDB, id)
		}
	}
	if len(expectedBytes) != len(declaredDB) {
		t.Fatalf("projected DB lane count = %d, want declared count = %d (projected=%v declared=%v)", len(expectedBytes), len(declaredDB), expectedBytes, declaredDB)
	}
	for _, id := range declaredDB {
		if _, ok := expectedBytes[id]; !ok {
			t.Fatalf("declared DB lane %q missing from enginepaths.SQLiteFiles projection", id)
		}
	}

	service := New(database, storePath, nil)
	testutil.FailErr(t, "refresh usage with all companions", service.refreshUsage(t.Context()))
	status, err := service.Status(t.Context())
	testutil.FailErr(t, "read usage status", err)

	observed := make(map[api.HistoryStorageLaneId]int64)
	for _, lane := range status.Lanes {
		if !strings.HasPrefix(string(lane.ID), string(api.HistoryStorageLaneStoreDB)) {
			continue
		}
		if _, dup := observed[lane.ID]; dup {
			t.Fatalf("duplicate database lane %q in status", lane.ID)
		}
		observed[lane.ID] = lane.StoredBytes
	}
	if len(observed) != len(expectedBytes) {
		t.Fatalf("reported DB lanes = %v, want %v", observed, expectedBytes)
	}
	for id, want := range expectedBytes {
		if got, ok := observed[id]; !ok || got != want {
			t.Fatalf("lane %q stored bytes = %d (present=%v), want %d", id, got, ok, want)
		}
	}

	// Removing one companion drops only that companion's lane while keeping
	// the remaining lanes with their exact distinguishable sizes.
	removedPath := storePath + "-journal"
	testutil.FailErr(t, "remove journal companion", os.Remove(removedPath))
	delete(expectedBytes, api.HistoryStorageLaneStoreDBJournal)

	testutil.FailErr(t, "refresh usage after removing journal", service.refreshUsage(t.Context()))
	status, err = service.Status(t.Context())
	testutil.FailErr(t, "read status after removing journal", err)

	observedAfter := make(map[api.HistoryStorageLaneId]int64)
	for _, lane := range status.Lanes {
		if strings.HasPrefix(string(lane.ID), string(api.HistoryStorageLaneStoreDB)) {
			observedAfter[lane.ID] = lane.StoredBytes
		}
	}
	if _, present := observedAfter[api.HistoryStorageLaneStoreDBJournal]; present {
		t.Fatalf("removed journal companion still reported in %v", observedAfter)
	}
	if len(observedAfter) != len(expectedBytes) {
		t.Fatalf("reported DB lanes after removal = %v, want %v", observedAfter, expectedBytes)
	}
	for id, want := range expectedBytes {
		if got := observedAfter[id]; got != want {
			t.Fatalf("lane %q stored bytes after removal = %d, want %d", id, got, want)
		}
	}
}
