package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRestoreProgressBoundsRepeatedFilesAndBytes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "pending.json")
	restore := &pendingRestore{markerPath: path, marker: PendingMarker{StagingDir: t.TempDir()}, appliedSet: map[string]struct{}{}}
	testutil.FailErr(t, "seed pending decision", writeMarker(path, restore.marker))
	read := func() int {
		raw, err := os.ReadFile(filepath.Join(restore.marker.StagingDir, restoreProgressName))
		if os.IsNotExist(err) {
			return 0
		}
		testutil.FailErr(t, "read durable cursor", err)
		var progress restoreProgress
		testutil.FailErr(t, "decode durable cursor", json.Unmarshal(raw, &progress))
		return progress.Completed
	}
	for i := range restoreProgressFiles - 1 {
		testutil.FailErr(t, "record bounded small file", restore.recordApplied(fmt.Sprint(i), 1, i+1))
		if read() != 0 {
			t.Fatal("rewrote complete manifest for an individual small file")
		}
	}
	testutil.FailErr(t, "checkpoint file-count boundary", restore.recordApplied("count-boundary", 1, restore.completed+1))
	if read() != restoreProgressFiles {
		t.Fatal("file-count progress was not durable")
	}
	testutil.FailErr(t, "record partial byte batch", restore.recordApplied("first-half", restoreProgressBytes/2, restore.completed+1))
	if read() != restoreProgressFiles {
		t.Fatal("partial byte batch forced a checkpoint")
	}
	testutil.FailErr(t, "checkpoint byte boundary", restore.recordApplied("second-half", restoreProgressBytes/2, restore.completed+1))
	if read() != restoreProgressFiles+2 {
		t.Fatal("byte-bound progress was not durable")
	}
	testutil.FailErr(t, "checkpoint large file immediately", restore.recordApplied("large", restoreProgressBytes*4, restore.completed+1))
	if read() != restoreProgressFiles+3 {
		t.Fatal("large file left for avoidable replay")
	}
	testutil.FailErr(t, "record final partial batch", restore.recordApplied("partial", 1, restore.completed+1))
	restore.recordFailure(errors.New("interrupted operation"))
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read failed marker", err)
	var marker PendingMarker
	testutil.FailErr(t, "decode failed marker", json.Unmarshal(raw, &marker))
	if len(marker.Applied) != restoreProgressFiles+4 || marker.FailedAt == "" {
		t.Fatal("reported failure lost completed progress")
	}
}

func TestRestoreReplaysUncheckpointedDurableFiles(t *testing.T) {
	t.Parallel()
	for _, prefix := range []int{restoreProgressFiles - 1, restoreProgressFiles + 1} {
		t.Run(fmt.Sprint(prefix), func(t *testing.T) { t.Parallel(); testRestoreReplayPrefix(t, prefix, "") })
	}
}

func TestRestoreCompletesWithUnusableProgress(t *testing.T) {
	t.Parallel()
	for _, damage := range []string{"cursor", "destination", "directory", "destination-directory", "destination-loop", "folder-link"} {
		t.Run(damage, func(t *testing.T) { t.Parallel(); testRestoreReplayPrefix(t, restoreProgressFiles+1, damage) })
	}
}

func testRestoreReplayPrefix(t *testing.T, prefix int, damage string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, storeRelPath)
	database := testdbfixture.OpenPath(t, path)
	testutil.FailErr(t, "create retained drafts", os.Mkdir(filepath.Join(root, "drafts"), 0o700))
	for i := range restoreProgressFiles + 1 {
		testutil.FailErr(t, "seed retained body", os.WriteFile(filepath.Join(root, "drafts", fmt.Sprint(i)), []byte(fmt.Sprint(i)), 0o600))
	}
	plan, err := db.PlanUpgrade(t.Context(), database)
	testutil.FailErr(t, "plan fixture recovery", err)
	testutil.FailErr(t, "capture fixture recovery", CaptureUpgradeRecovery(t.Context(), CreateOpts{ConfigDir: root, DBPath: path, SQLDB: database, SchemaUserVersion: db.SchemaVersion}, plan, "test"))
	_, err = StageLatestUpgradeRecovery(t.Context(), StageOpts{ConfigDir: root, DBPath: path, SQLDB: database, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage fixture recovery", err)
	testutil.FailErr(t, "close source", database.Close())
	restore, err := loadPendingRestore(root)
	testutil.FailErr(t, "load pending restore", err)
	testutil.FailErr(t, "prepare destinations", restore.prepareFileDestinations(root))
	_, err = restore.progressBinding()
	testutil.FailErr(t, "bind complete restore decision", err)
	restore.marker.Files = restore.marker.Files[:prefix]
	testutil.FailErr(t, "install interrupted batch", restore.installFiles(t.Context(), root))
	switch damage {
	case "cursor":
		testutil.FailErr(t, "damage optional cursor", os.WriteFile(filepath.Join(restore.marker.StagingDir, restoreProgressName), []byte("{bad"), 0600))
	case "directory":
		progress := filepath.Join(restore.marker.StagingDir, restoreProgressName)
		testutil.FailErr(t, "remove cursor fixture", os.Remove(progress))
		testutil.FailErr(t, "replace cursor with unexpected directory", os.Mkdir(progress, 0700))
	case "destination-directory", "destination-loop":
		destination := filepath.Join(root, restore.marker.Files[0].RelPath)
		testutil.FailErr(t, "remove checkpointed destination", os.Remove(destination))
		if damage == "destination-directory" {
			testutil.FailErr(t, "replace destination with directory", os.Mkdir(destination, 0700))
		} else {
			testutil.FailErr(t, "replace destination with symlink loop", os.Symlink(filepath.Base(destination), destination))
		}
	case "folder-link":
		moved := filepath.Join(t.TempDir(), "drafts")
		testutil.FailErr(t, "move restored folder", os.Rename(filepath.Join(root, "drafts"), moved))
		testutil.FailErr(t, "link restored folder", os.Symlink(moved, filepath.Join(root, "drafts")))
	case "destination":
		testutil.FailErr(t, "change checkpointed destination", os.WriteFile(filepath.Join(root, restore.marker.Files[0].RelPath), []byte("wrong"), 0600))
	}
	// Discard all in-memory progress as a process interruption would.
	resumed, err := loadPendingRestore(root)
	testutil.FailErr(t, "reload original decision", err)
	expected := (prefix / restoreProgressFiles) * restoreProgressFiles
	if damage != "" {
		expected = 0
	}
	if len(resumed.applied) != expected {
		t.Fatal("durable cursor did not preserve exactly the checkpointed prefix")
	}
	testutil.FailErr(t, "replay durable files and complete", ApplyPending(t.Context(), root))
	for i := range restoreProgressFiles + 1 {
		raw, err := os.ReadFile(filepath.Join(root, "drafts", fmt.Sprint(i)))
		testutil.FailErr(t, "read restored body", err)
		if string(raw) != fmt.Sprint(i) {
			t.Fatal("replayed restore changed a retained body")
		}
	}
	if _, err := os.Stat(PendingMarkerPath(root)); !os.IsNotExist(err) {
		t.Fatalf("restore decision remains: %v", err)
	}
}

// An upper folder that is closed or replaced by a file or a link means the file
// below it is not installed. Applying puts the folders back, so inspection must
// not stop there.
func TestInstalledFileIsNotSeenThroughAReplacedUpperFolder(t *testing.T) {
	t.Parallel()
	entry := PendingFile{RelPath: "projects/one/body", SHA256: sha256Hex([]byte("body")), Size: 4}
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, upper string)
		valid   bool
	}{
		{"intact", func(*testing.T, string) {}, true},
		{"missing", func(t *testing.T, upper string) { testutil.FailErr(t, "remove", os.RemoveAll(upper)) }, false},
		{"file", func(t *testing.T, upper string) {
			testutil.FailErr(t, "remove", os.RemoveAll(upper))
			testutil.FailErr(t, "write file", os.WriteFile(upper, nil, 0o600))
		}, false},
		{"closed folder", func(t *testing.T, upper string) {
			testutil.FailErr(t, "close", os.Chmod(upper, 0o200))
		}, false},
		{"link loop", func(t *testing.T, upper string) {
			testutil.FailErr(t, "remove", os.RemoveAll(upper))
			testutil.FailErr(t, "link to itself", os.Symlink(filepath.Base(upper), upper))
		}, false},
		{"link to moved folder", func(t *testing.T, upper string) {
			moved := filepath.Join(t.TempDir(), "moved")
			testutil.FailErr(t, "move", os.Rename(upper, moved))
			testutil.FailErr(t, "link", os.Symlink(moved, upper))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			body := filepath.Join(root, filepath.FromSlash(entry.RelPath))
			testutil.FailErr(t, "create folders", os.MkdirAll(filepath.Dir(body), 0o700))
			testutil.FailErr(t, "write body", os.WriteFile(body, []byte("body"), 0o600))
			tc.replace(t, filepath.Join(root, "projects"))
			restore := &pendingRestore{markerPath: filepath.Join(root, "pending.json")}
			valid, err := restore.verifyInstalledEntry(entry)
			if err != nil || valid != tc.valid {
				t.Fatalf("installed = %v, %v; want %v", valid, err, tc.valid)
			}
			testutil.FailErr(t, "put the folders back", ensureDirectoryPath(root, filepath.Dir(body)))
			info, err := os.Lstat(filepath.Dir(body))
			testutil.FailErr(t, "inspect folder", err)
			if !info.IsDir() {
				t.Fatalf("folder is %v", info.Mode())
			}
		})
	}
}

func TestRestoreProgressCursorSizeIndependentOfInventory(t *testing.T) {
	t.Parallel()
	var expected int
	for _, count := range []int{64, 8192} {
		restore := &pendingRestore{marker: PendingMarker{StagingDir: t.TempDir()}, completed: 64}
		for i := range count {
			restore.marker.Files = append(restore.marker.Files, PendingFile{RelPath: fmt.Sprintf("drafts/%d", i)})
		}
		testutil.FailErr(t, "checkpoint inventory cursor", restore.checkpointProgress())
		raw, err := os.ReadFile(filepath.Join(restore.marker.StagingDir, restoreProgressName))
		testutil.FailErr(t, "read bounded cursor", err)
		if expected == 0 {
			expected = len(raw)
		}
		if len(raw) != expected || len(raw) > 256 {
			t.Fatalf("progress grew with inventory: %d bytes", len(raw))
		}
	}
}

func TestRestoreProgressReplaysUnusableCursor(t *testing.T) {
	t.Parallel()
	for _, invalid := range []string{"identity", "count", "version", "absent", "json"} {
		t.Run(invalid, func(t *testing.T) {
			t.Parallel()
			restore := &pendingRestore{marker: PendingMarker{StagingDir: t.TempDir(), Files: []PendingFile{{RelPath: "drafts/body"}}}, appliedSet: map[string]struct{}{}}
			identity, err := restore.progressBinding()
			testutil.FailErr(t, "bind decision", err)
			progress := restoreProgress{Version: 1, Identity: identity, Completed: 1}
			switch invalid {
			case "identity":
				progress.Identity = "other"
			case "count":
				progress.Completed = 2
			case "version":
				progress.Version = 2
			}
			raw, err := json.Marshal(progress)
			testutil.FailErr(t, "encode invalid cursor", err)
			if invalid == "json" {
				raw = []byte("{broken")
			}
			testutil.FailErr(t, "seed invalid cursor", os.WriteFile(filepath.Join(restore.marker.StagingDir, restoreProgressName), raw, 0o600))
			if err := restore.loadProgress(); err != nil || len(restore.applied) != 0 {
				t.Fatal("invalid cursor skipped work")
			}
		})
	}
}

func TestRestoreProgressChecksCheckpointedDeletion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	restore := &pendingRestore{markerPath: filepath.Join(root, "pending.json"), marker: PendingMarker{StagingDir: t.TempDir(), DeleteRelPaths: []string{"approvals.yaml"}}, appliedSet: map[string]struct{}{}, completed: 1}
	testutil.FailErr(t, "checkpoint deletion", restore.checkpointProgress())
	path := filepath.Join(root, "approvals.yaml")
	testutil.FailErr(t, "seed incomplete deletion", os.WriteFile(path, []byte("retained"), 0o600))
	if err := restore.loadProgress(); err != nil || len(restore.applied) != 0 {
		t.Fatal("cursor prevented replay of a deletion still present")
	}
	testutil.FailErr(t, "finish deletion", os.Remove(path))
	testutil.FailErr(t, "resume completed deletion", restore.loadProgress())
	if len(restore.applied) != 1 {
		t.Fatal("completed deletion not resumed")
	}
}

func TestRestoreProgressPreservesDeletionInspectionError(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "not-a-directory")
	testutil.FailErr(t, "seed invalid destination parent", os.WriteFile(root, []byte("kept"), 0o600))
	restore := &pendingRestore{markerPath: filepath.Join(root, "pending.json"), marker: PendingMarker{StagingDir: t.TempDir(), DeleteRelPaths: []string{"approvals.yaml"}}, appliedSet: map[string]struct{}{}, completed: 1}
	testutil.FailErr(t, "checkpoint deletion", restore.checkpointProgress())
	var pathError *os.PathError
	if err := restore.loadProgress(); !errors.As(err, &pathError) {
		t.Fatalf("lost deletion inspection cause: %v", err)
	}
}
