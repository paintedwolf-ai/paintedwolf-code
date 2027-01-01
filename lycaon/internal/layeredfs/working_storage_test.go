//go:build darwin || linux

package layeredfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Storage is lost only when its place is there and it is not. A view whose storage is out of reach keeps
// what it holds until the storage is back.
func TestOnlyStorageGoneFromItsPlaceIsLost(t *testing.T) {
	t.Parallel()
	qp := QualifiedPath{RootID: "primary", Rel: "a.txt"}
	edited := func(t *testing.T) (*Core, string) {
		core, _, backing := newSingleRootTestCore(t)
		_, err := core.WriteFile(qp, []byte("one\n"), 0o644)
		testutil.FailErr(t, "write", err)
		if !core.ParkBacking() {
			t.Fatal("an idle view did not park")
		}
		return core, backing
	}

	t.Run("lost", func(t *testing.T) {
		t.Parallel()
		core, backing := edited(t)
		testutil.FailErr(t, "lose the storage", os.RemoveAll(backing))
		if _, err := core.ReadFile(qp); !errors.Is(err, ErrWorkingStorageLost) {
			t.Fatalf("read without storage = %v", err)
		}
		testutil.FailErr(t, "release", core.ReleaseView())
	})
	t.Run("out of reach", func(t *testing.T) {
		t.Parallel()
		core, backing := edited(t)
		volume := filepath.Dir(backing)
		testutil.FailErr(t, "take the volume away", os.Rename(volume, volume+".away"))
		if err := core.ReleaseView(); !errors.Is(err, ErrBackingUnavailable) {
			t.Fatalf("release without the volume = %v", err)
		}
		testutil.FailErr(t, "use its place", os.Mkdir(volume, 0o700))
		if err := core.ReleaseView(); !errors.Is(err, ErrBackingUnavailable) {
			t.Fatalf("release with another folder in its place = %v", err)
		}
		testutil.FailErr(t, "clear its place", os.Remove(volume))
		testutil.FailErr(t, "bring the volume back", os.Rename(volume+".away", volume))
		testutil.FailErr(t, "release", core.ReleaseView())
		kept, err := ReadWorkingChanges(backing)
		if err != nil || len(kept.Changes) != 1 || kept.Changes[0].Path != qp {
			t.Fatalf("kept %+v, %v", kept, err)
		}
	})
}

// A view writes its records again when only their folder is gone, and keeps recording after that.
func TestRecordsThatAreGoneAreWrittenAgain(t *testing.T) {
	t.Parallel()
	core, _, backing := newSingleRootTestCore(t)
	write := func(rel string) {
		_, err := core.WriteFile(QualifiedPath{RootID: "primary", Rel: rel}, []byte(rel), 0o644)
		testutil.FailErr(t, "write "+rel, err)
	}
	write("before.txt")
	testutil.FailErr(t, "lose the records", os.RemoveAll(filepath.Join(backing, "journal")))
	token, err := core.BeginCheckpointBarrier(t.Context())
	testutil.FailErr(t, "hold the view", err)
	testutil.FailErr(t, "let the view go", core.EndCheckpointBarrier(token))
	write("after.txt")

	kept, err := ReadWorkingChanges(backing)
	testutil.FailErr(t, "read the storage", err)
	var names []string
	for _, change := range kept.Changes {
		names = append(names, change.Path.Rel)
	}
	if len(names) != 2 || names[0] != "after.txt" || names[1] != "before.txt" {
		t.Fatalf("recorded changes %q", names)
	}
}
