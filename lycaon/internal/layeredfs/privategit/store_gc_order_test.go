package privategit

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Collection runs once per start, so a turn it gives up is lost until the next one.
func TestCollectionWaitsForAnArchiveAndNeverForAPublication(t *testing.T) {
	t.Parallel()
	stateRoot, source := t.TempDir(), t.TempDir()
	gittest.Init(t, source)
	testutil.FailErr(t, "write content", os.WriteFile(filepath.Join(source, "a.txt"), []byte("a\n"), 0o600))
	gittest.CommitAll(t, source, "only commit")
	head := strings.TrimSpace(gittest.Run(t, source, "rev-parse", "HEAD"))
	store, err := NewRetainedObjectStoreContext(t.Context(), filepath.Join(stateRoot, enginepaths.WorkerBranchesDirName, "store"))
	testutil.FailErr(t, "open store", err)
	_, _, err = store.ImportRepositoryObjects(t.Context(), []string{filepath.Join(source, ".git", "objects")}, []string{head})
	testutil.FailErr(t, "import unleased objects", err)

	defer bloblifecycle.AcquirePublication(stateRoot)()
	archive := bloblifecycle.Folders(stateRoot)
	type outcome struct {
		removed int
		err     error
	}
	done := make(chan outcome, 1)
	func() {
		archive.RLock()
		defer archive.RUnlock()
		go func() {
			removed, err := store.CollectGarbage(t.Context())
			done <- outcome{removed, err}
		}()
		// A waiting collection keeps new archives out.
		for archive.TryRLock() {
			archive.RUnlock()
			select {
			case got := <-done:
				t.Fatalf("collection did not wait for the archive: removed %d, %v", got.removed, got.err)
			case <-t.Context().Done():
				t.Fatal("collection never asked for its turn")
			default:
				runtime.Gosched()
			}
		}
		if !store.HasObject(head) {
			t.Fatal("an object went while the archive read the store")
		}
	}()
	got := <-done
	testutil.FailErr(t, "collect after the archive", got.err)
	if got.removed == 0 || store.HasObject(head) {
		t.Fatalf("unleased objects stayed after the archive: removed %d", got.removed)
	}
}
