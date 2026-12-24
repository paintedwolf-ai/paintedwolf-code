package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// stageDraftRestore stages a restore of the store and numbered drafts, and
// returns the published decision.
func stageDraftRestore(t *testing.T, drafts int) (string, PendingMarker) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, storeRelPath)
	database := testdbfixture.OpenPath(t, path)
	testutil.FailErr(t, "create retained drafts", os.Mkdir(filepath.Join(root, "drafts"), 0o700))
	for i := range drafts {
		testutil.FailErr(t, "seed retained body", os.WriteFile(filepath.Join(root, "drafts", fmt.Sprint(i)), []byte(fmt.Sprint(i)), 0o600))
	}
	plan, err := db.PlanUpgrade(t.Context(), database)
	testutil.FailErr(t, "plan fixture recovery", err)
	testutil.FailErr(t, "capture fixture recovery", CaptureUpgradeRecovery(t.Context(), CreateOpts{ConfigDir: root, DBPath: path, SQLDB: database, SchemaUserVersion: db.SchemaVersion}, plan, "test"))
	_, err = StageLatestUpgradeRecovery(t.Context(), StageOpts{ConfigDir: root, DBPath: path, SQLDB: database, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage fixture recovery", err)
	testutil.FailErr(t, "close source", database.Close())
	return root, readPendingDecision(t, root)
}

func readPendingDecision(t *testing.T, root string) PendingMarker {
	t.Helper()
	raw, err := os.ReadFile(PendingMarkerPath(root))
	testutil.FailErr(t, "read pending decision", err)
	var marker PendingMarker
	testutil.FailErr(t, "decode pending decision", json.Unmarshal(raw, &marker))
	return marker
}

func requireRestored(t *testing.T, root string, decision PendingMarker) {
	t.Helper()
	for _, entry := range decision.Files {
		sum, size, err := installedDigest(filepath.Join(root, filepath.FromSlash(decision.liveRelPath(entry.RelPath))), entry.Kind)
		testutil.FailErr(t, "read restored "+entry.RelPath, err)
		if sum != entry.SHA256 || size != entry.Size {
			t.Fatalf("restore completed although %s differs from its decision", entry.RelPath)
		}
	}
	for _, rel := range decision.DeleteRelPaths {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("restore completed although %s was not deleted: %v", rel, err)
		}
	}
	if _, err := os.Lstat(PendingMarkerPath(root)); !os.IsNotExist(err) {
		t.Fatalf("restore decision remains: %v", err)
	}
}

// stageSmallRestore publishes a decision with every kind of step, without a store.
func stageSmallRestore(t *testing.T) (string, PendingMarker) {
	t.Helper()
	root := t.TempDir()
	staging, recovery := makeRestoreTransactionDirs(t, root, "7da85e16-85da-4c89-9aa6-9aed13fcdcf9")
	decision := PendingMarker{
		LiveStoreFilename: storeRelPath, Operation: PendingOperationRestore,
		StagingDir: staging, RecoveryDir: recovery,
		DeleteRelPaths: []string{"approvals.yaml", "app-state-v1/646973706c6179.json"},
		ReplaceRelDirs: []string{"drafts"},
	}
	for _, entry := range []PendingFile{
		{RelPath: "limits.yaml", Kind: fileKindRegular},
		{RelPath: "drafts/project/run", Kind: fileKindRegular},
		{RelPath: "drafts/project/link", Kind: fileKindSymlink},
	} {
		body := []byte("staged " + entry.RelPath)
		if entry.Kind == fileKindSymlink {
			body = []byte("run")
		}
		entry.Mode, entry.SHA256, entry.Size = uint32(fileMode), sha256Hex(body), int64(len(body))
		decision.Files = append(decision.Files, entry)
		writeFixture(t, filepath.Join(staging, filepath.FromSlash(entry.RelPath)), string(body))
		if entry.Kind == fileKindRegular {
			writeFixture(t, filepath.Join(root, filepath.FromSlash(entry.RelPath)), "live")
		}
	}
	for _, rel := range append([]string{"drafts/stale/file"}, decision.DeleteRelPaths...) {
		writeFixture(t, filepath.Join(root, filepath.FromSlash(rel)), "live")
	}
	testutil.FailErr(t, "publish decision", writeMarkerExclusive(PendingMarkerPath(root), decision))
	return root, decision
}

func writeFixture(t *testing.T, path, body string) {
	t.Helper()
	testutil.FailErr(t, "create fixture parent", os.MkdirAll(filepath.Dir(path), 0o700))
	testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(body), 0o600))
}

// stopRestoreAfter leaves the disk as a restore that stopped after that many
// steps: each file, each deletion, then the directories.
func stopRestoreAfter(t *testing.T, root string, steps int, record func(*pendingRestore)) {
	t.Helper()
	restore, err := loadPendingRestore(root)
	testutil.FailErr(t, "load pending restore", err)
	_, err = restore.progressBinding()
	testutil.FailErr(t, "bind complete decision", err)
	decision := restore.marker
	files := min(steps, len(decision.Files))
	restore.marker.Files = decision.Files[:files]
	restore.marker.DeleteRelPaths = decision.DeleteRelPaths[:min(steps-files, len(decision.DeleteRelPaths))]
	testutil.FailErr(t, "prepare destinations", restore.prepareFileDestinations(root))
	testutil.FailErr(t, "install files", restore.installFiles(t.Context(), root))
	testutil.FailErr(t, "delete files", restore.deleteFiles(root))
	restore.marker = decision
	if steps > len(decision.Files)+len(decision.DeleteRelPaths) {
		testutil.FailErr(t, "replace directories", restore.replaceDirectories(root))
	}
	record(restore)
}

// Whatever step a restore stopped after, whatever it recorded and whatever
// happened to a path since then, the next start ends at the staged decision.
func TestStoppedRestoreEndsAtItsDecisionFromEveryStep(t *testing.T) {
	t.Parallel()
	records := map[string]func(*testing.T, *pendingRestore){
		"nothing": func(*testing.T, *pendingRestore) {},
		"progress and failure": func(t *testing.T, restore *pendingRestore) {
			testutil.FailErr(t, "checkpoint progress", restore.checkpointProgress())
			testutil.FailErr(t, "record failure", restore.recordFailure(errors.New("stopped")))
		},
		// Released builds list finished paths in the marker of a failed restore.
		"released list": func(t *testing.T, restore *pendingRestore) {
			raw, err := json.Marshal(restore.marker)
			testutil.FailErr(t, "encode marker", err)
			var released map[string]any
			testutil.FailErr(t, "decode marker", json.Unmarshal(raw, &released))
			released["applied"], released["failed_at"] = decisionPaths(restore.marker)[:restore.completed], "2026-01-01T00:00:00Z"
			raw, err = json.Marshal(released)
			testutil.FailErr(t, "encode released marker", err)
			testutil.FailErr(t, "write released marker", os.WriteFile(restore.markerPath, raw, 0o600))
		},
	}
	changes := map[string]func(*testing.T, string){
		"missing": func(t *testing.T, path string) { testutil.FailErr(t, "remove path", os.RemoveAll(path)) },
		"changed": func(t *testing.T, path string) { replaceFixture(t, path); writeFixture(t, path, "changed") },
		"unreadable": func(t *testing.T, path string) {
			replaceFixture(t, path)
			writeFixture(t, path, "changed")
			testutil.FailErr(t, "deny reading", os.Chmod(path, 0))
		},
		"other link": func(t *testing.T, path string) {
			replaceFixture(t, path)
			testutil.FailErr(t, "create parent", os.MkdirAll(filepath.Dir(path), 0o700))
			testutil.FailErr(t, "replace with link", os.Symlink("elsewhere", path))
		},
	}
	_, shape := stageSmallRestore(t)
	for steps := range len(decisionPaths(shape)) + 2 {
		for recordName, record := range records {
			t.Run(fmt.Sprintf("after %d steps/%s", steps, recordName), func(t *testing.T) {
				t.Parallel()
				resume := func(changeName, rel string, change func(*testing.T, string)) {
					root, decision := stageSmallRestore(t)
					stopRestoreAfter(t, root, steps, func(restore *pendingRestore) { record(t, restore) })
					change(t, filepath.Join(root, filepath.FromSlash(rel)))
					if err := ApplyPending(t.Context(), root); err != nil {
						t.Fatalf("resume with %s %s: %v", rel, changeName, err)
					}
					requireRestored(t, root, decision)
					if _, err := os.Lstat(filepath.Join(root, "drafts", "stale")); !os.IsNotExist(err) {
						t.Fatalf("restore with %s %s kept a replaced directory's file: %v", rel, changeName, err)
					}
				}
				resume("untouched", "", func(*testing.T, string) {})
				for _, entry := range shape.Files {
					for changeName, change := range changes {
						resume(changeName, entry.RelPath, change)
					}
				}
				for _, rel := range shape.DeleteRelPaths {
					resume("changed", rel, changes["changed"])
				}
			})
		}
	}
}

func decisionPaths(decision PendingMarker) []string {
	var paths []string
	for _, entry := range decision.Files {
		paths = append(paths, entry.RelPath)
	}
	return append(paths, decision.DeleteRelPaths...)
}

func replaceFixture(t *testing.T, path string) {
	t.Helper()
	testutil.FailErr(t, "clear path", os.RemoveAll(path))
}

// canceledOnce is a context that ends as soon as its condition holds.
type canceledOnce struct {
	context.Context
	ended func() bool
}

func (c canceledOnce) Err() error {
	if c.ended() {
		return context.Canceled
	}
	return c.Context.Err()
}

func TestRestoreInterruptedByAnEndedStartStaysPending(t *testing.T) {
	t.Parallel()
	root, decision := stageDraftRestore(t, 3)
	first := filepath.Join(root, filepath.FromSlash(decision.Files[0].RelPath))
	testutil.FailErr(t, "remove first live file", os.Remove(first))
	err := ApplyPending(canceledOnce{Context: t.Context(), ended: func() bool {
		_, err := os.Lstat(first)
		return err == nil
	}}, root)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted restore = %v, want the cancellation", err)
	}
	if !HasPendingRestore(root) {
		t.Fatal("an ended start was recorded as a failed restore")
	}
	testutil.FailErr(t, "resume interrupted restore", ApplyPending(t.Context(), root))
	requireRestored(t, root, decision)
}

func TestCompletedRestoreSurvivesStagingThatCannotBeRemoved(t *testing.T) {
	t.Parallel()
	root, decision := stageDraftRestore(t, 3)
	stuck := filepath.Join(decision.StagingDir, "drafts")
	testutil.FailErr(t, "deny removal of staged files", os.Chmod(stuck, 0o500)) //nolint:gosec // A directory needs its search bit.
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })                            //nolint:gosec // A directory needs its search bit.
	testutil.FailErr(t, "complete restore", ApplyPending(t.Context(), root))
	requireRestored(t, root, decision)

	// Work after the restore must not be replaced by the next start.
	edited := filepath.Join(root, "drafts", "0")
	testutil.FailErr(t, "edit after restore", os.WriteFile(edited, []byte("later work"), 0o600))
	_ = CleanupInterruptedTransfers(root)
	testutil.FailErr(t, "start again", ApplyPending(t.Context(), root))
	raw, err := os.ReadFile(edited)
	testutil.FailErr(t, "read later work", err)
	if string(raw) != "later work" {
		t.Fatal("a completed restore was applied again")
	}

	if err := os.Chmod(stuck, 0o700); err != nil && !os.IsNotExist(err) { //nolint:gosec // A directory needs its search bit.
		t.Fatal("allow removal of staged files: ", err)
	}
	testutil.FailErr(t, "clean up at start", CleanupInterruptedTransfers(root))
	if _, err := os.Lstat(decision.StagingDir); !os.IsNotExist(err) {
		t.Fatalf("staging of a completed restore remains: %v", err)
	}
}

func TestCleanupKeepsOnlyTheStagingAPendingRestoreMayNeed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		marker        string
		named, others bool
	}{
		"no marker":         {named: false, others: false},
		"readable marker":   {marker: `{"staging_dir":"/moved/` + localdata.RestoreStagingDirPrefix + `-named"}`, named: true, others: false},
		"unreadable marker": {marker: "{", named: true, others: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.marker != "" {
				testutil.FailErr(t, "seed marker", os.WriteFile(PendingMarkerPath(root), []byte(tc.marker), 0o600))
			}
			want := map[string]bool{localdata.RestoreStagingDirPrefix + "-named": tc.named, localdata.RestoreStagingDirPrefix + "-other": tc.others}
			for dir := range want {
				testutil.FailErr(t, "seed staging", os.Mkdir(filepath.Join(root, dir), 0o700))
			}
			if err := CleanupInterruptedTransfers(root); (err != nil) != tc.others {
				t.Fatalf("cleanup error = %v", err)
			}
			for dir, kept := range want {
				if _, err := os.Lstat(filepath.Join(root, dir)); (err == nil) != kept {
					t.Errorf("%s kept = %t, want %t", dir, err == nil, kept)
				}
			}
		})
	}
}
