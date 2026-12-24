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

// blockLastDeletion makes the final step of the decision fail until the
// returned function runs.
func blockLastDeletion(t *testing.T, root string, decision PendingMarker) func() {
	t.Helper()
	if len(decision.DeleteRelPaths) < 2 {
		t.Fatalf("fixture deletes %d paths, want one to finish and one to block", len(decision.DeleteRelPaths))
	}
	blocked := filepath.Join(root, filepath.FromSlash(decision.DeleteRelPaths[len(decision.DeleteRelPaths)-1]))
	testutil.FailErr(t, "block deletion", os.MkdirAll(filepath.Join(blocked, "child"), 0o700))
	return func() { testutil.FailErr(t, "unblock deletion", os.RemoveAll(blocked)) }
}

func TestFailedRestoreResumesFromWhatIsOnDisk(t *testing.T) {
	t.Parallel()
	changes := map[string]func(t *testing.T, root string, decision PendingMarker){
		"unchanged": func(*testing.T, string, PendingMarker) {},
		"missing file": func(t *testing.T, root string, decision PendingMarker) {
			for _, entry := range []PendingFile{decision.Files[0], decision.Files[len(decision.Files)-1]} {
				testutil.FailErr(t, "remove installed file", os.Remove(filepath.Join(root, filepath.FromSlash(entry.RelPath))))
			}
		},
		"changed file": func(t *testing.T, root string, decision PendingMarker) {
			for _, entry := range []PendingFile{decision.Files[0], decision.Files[len(decision.Files)-1]} {
				testutil.FailErr(t, "change installed file", os.WriteFile(filepath.Join(root, filepath.FromSlash(entry.RelPath)), []byte("changed"), 0o600))
			}
		},
		"unreadable file": func(t *testing.T, root string, decision PendingMarker) {
			testutil.FailErr(t, "deny reading installed file", os.Chmod(filepath.Join(root, filepath.FromSlash(decision.Files[0].RelPath)), 0))
		},
		"returned deletion": func(t *testing.T, root string, decision PendingMarker) {
			path := filepath.Join(root, filepath.FromSlash(decision.DeleteRelPaths[0]))
			testutil.FailErr(t, "create deletion parent", os.MkdirAll(filepath.Dir(path), 0o700))
			testutil.FailErr(t, "return deleted file", os.WriteFile(path, []byte("returned"), 0o600))
		},
	}
	for checkpoint, drafts := range map[string]int{"before the first checkpoint": 3, "after a checkpoint": restoreProgressFiles + 1} {
		for change, apply := range changes {
			t.Run(checkpoint+"/"+change, func(t *testing.T) {
				t.Parallel()
				root, decision := stageDraftRestore(t, drafts)
				unblock := blockLastDeletion(t, root, decision)
				if err := ApplyPending(t.Context(), root); err == nil {
					t.Fatal("restore completed although a deletion is blocked")
				}
				if readPendingDecision(t, root).FailedAt == "" {
					t.Fatal("failed restore cannot be replaced")
				}
				apply(t, root, decision)
				unblock()
				testutil.FailErr(t, "resume failed restore", ApplyPending(t.Context(), root))
				requireRestored(t, root, decision)
			})
		}
	}
}

// Released builds listed finished paths in the marker of a failed restore.
func TestReleasedMarkerProgressDoesNotStandInForTheDisk(t *testing.T) {
	t.Parallel()
	root, decision := stageDraftRestore(t, 3)
	raw, err := os.ReadFile(PendingMarkerPath(root))
	testutil.FailErr(t, "read marker", err)
	var released map[string]any
	testutil.FailErr(t, "decode marker", json.Unmarshal(raw, &released))
	applied := append([]string{}, decision.DeleteRelPaths...)
	for _, entry := range decision.Files {
		applied = append(applied, entry.RelPath)
		testutil.FailErr(t, "remove live file", os.Remove(filepath.Join(root, filepath.FromSlash(entry.RelPath))))
	}
	released["applied"], released["failed_at"] = applied, "2026-01-01T00:00:00Z"
	raw, err = json.Marshal(released)
	testutil.FailErr(t, "encode released marker", err)
	testutil.FailErr(t, "write released marker", os.WriteFile(PendingMarkerPath(root), raw, 0o600))
	testutil.FailErr(t, "resume released restore", ApplyPending(t.Context(), root))
	requireRestored(t, root, decision)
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
