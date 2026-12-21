package persistence

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

type orderedTrackedResource struct {
	name    string
	order   int
	cleanup func(context.Context) error
}

type recordingResources struct {
	tracked  []orderedTrackedResource
	executed []string
}

func (r *recordingResources) Track(name string, order int, cleanup func(context.Context) error) {
	r.tracked = append(r.tracked, orderedTrackedResource{name: name, order: order, cleanup: cleanup})
}

func (r *recordingResources) SetDB(database *db.Store) {
	r.Track("database", 130, database.Shutdown)
}

func (r *recordingResources) release(t *testing.T) {
	t.Helper()
	slices.SortStableFunc(r.tracked, func(a, b orderedTrackedResource) int { return a.order - b.order })
	for _, resource := range r.tracked {
		testutil.FailErr(t, "release "+resource.name, resource.cleanup(context.Background()))
		r.executed = append(r.executed, resource.name)
	}
}

func TestRuntimeTeardownReleasesStorageCursorsBeforeInstanceLockAndReopens(t *testing.T) {
	ctx := t.Context()
	storeDir := t.TempDir()
	dbPath := filepath.Join(storeDir, "store.db")

	openExerciseAndClose := func(iteration int) {
		rt := &Runtime{}
		resources := &recordingResources{}
		testutil.FailErr(t, "open runtime", rt.Open(ctx, dbPath, nil, slog.Default(), resources))

		// Populate >128 blobs in tool-output so blobstore retains a multi-batch prune cursor.
		blobs := blobstore.Store{Root: rt.Directory, Dir: "tool-output", StagedTTL: time.Hour}
		for i := range 130 {
			name := fmt.Sprintf("iter-%d-blob-%03d.txt", iteration, i)
			_, err := blobs.PutContext(ctx, name, bytes.NewReader([]byte(name)), bytebound.Materialization(1024))
			testutil.FailErr(t, "put blob", err)
		}

		// Write beneath projects/p1/model-content/ab so fseffect caches the shard parent directory.
		projRoot := filepath.Join(rt.Directory, "projects", "p1")
		testutil.FailErr(t, "mkdir project", os.MkdirAll(projRoot, 0o755))
		f, err := fseffect.OpenWrite(fseffect.Location{Root: projRoot, Rel: fmt.Sprintf("model-content/ab/obj-%d", iteration)}, false, 0o600)
		testutil.FailErr(t, "open write under project", err)
		_, err = f.Write([]byte("payload"))
		testutil.FailErr(t, "write payload", err)
		testutil.FailErr(t, "close payload", f.Close())

		resources.release(t)

		indexOf := func(name string) int {
			idx := slices.Index(resources.executed, name)
			if idx < 0 {
				t.Fatalf("missing executed cleanup %q in %v", name, resources.executed)
			}
			return idx
		}
		dbIdx := indexOf("database")
		blobIdx := indexOf("blobstore-cursors")
		fsIdx := indexOf("fseffect-parent-cache")
		lockIdx := indexOf("instance-lock")
		if !(dbIdx < blobIdx && blobIdx < fsIdx && fsIdx < lockIdx) {
			t.Fatalf("unexpected teardown execution order: %v", resources.executed)
		}
	}

	// Exercise real open -> cursor/cache retention -> teardown -> reopen twice.
	openExerciseAndClose(1)
	openExerciseAndClose(2)
}
