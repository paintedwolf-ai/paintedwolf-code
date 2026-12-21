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
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/testutil"
)

type registryLifetime struct {
	registry *resourcelifecycle.Registry
	scope    resourcelifecycle.Scope
}

func (l *registryLifetime) Track(name string, order int, cleanup func(context.Context) error) {
	_ = l.registry.Track(l.scope, name, order, func(ctx context.Context, _ resourcelifecycle.Scope) error {
		return cleanup(ctx)
	})
}

func (l *registryLifetime) SetDB(database *db.Store) {
	l.Track("database", 130, database.Shutdown)
}

func TestRuntimeTeardownReleasesNativeHandlesAcrossReopenAndDistinctStores(t *testing.T) {
	ctx := t.Context()
	// Warm runtime baseline before measuring native handle delta.
	exerciseStore := func(storeDir string, iteration int) {
		dbPath := filepath.Join(storeDir, "store.db")
		reg := resourcelifecycle.NewRegistry()
		lifetime := &registryLifetime{registry: reg, scope: resourcelifecycle.DeviceScope()}
		rt := &Runtime{}
		testutil.FailErr(t, "open runtime", rt.Open(ctx, dbPath, nil, slog.Default(), lifetime))

		tracked := reg.Tracked(lifetime.scope)
		indexOf := func(name string) int {
			idx := slices.Index(tracked, name)
			if idx < 0 {
				t.Fatalf("missing tracked cleanup %q in %v", name, tracked)
			}
			return idx
		}
		if !(indexOf("database") < indexOf("blobstore-cursors") &&
			indexOf("blobstore-cursors") < indexOf("fseffect-parent-cache") &&
			indexOf("fseffect-parent-cache") < indexOf("instance-lock")) {
			t.Fatalf("unexpected tracked cleanup order: %v", tracked)
		}

		blobs := blobstore.Store{Root: rt.Directory, Dir: "tool-output", StagedTTL: time.Hour}
		_, err := blobs.PutContext(ctx, fmt.Sprintf("stream-%d.txt", iteration), bytes.NewReader([]byte("tool output")), bytebound.Materialization(1024))
		testutil.FailErr(t, "put tool-output blob", err)

		projRoot := filepath.Join(rt.Directory, "projects", "00000000-0000-4000-8000-000000000001")
		testutil.FailErr(t, "mkdir project root", os.MkdirAll(projRoot, 0o755))
		f, err := fseffect.OpenWrite(fseffect.Location{
			Root: projRoot,
			Rel:  fmt.Sprintf("model-content/%02x/obj-%d", iteration%256, iteration),
		}, false, 0o600)
		testutil.FailErr(t, "open write under project", err)
		_, err = f.Write([]byte("model content payload"))
		testutil.FailErr(t, "write payload", err)
		testutil.FailErr(t, "close payload", f.Close())

		testutil.FailErr(t, "dispose runtime resources", reg.Dispose(ctx, lifetime.scope))
	}

	// Prime one-time runtime initialization (DB/web-index/lock) without populating
	// fseffect's parent cache so a no-op teardown callback would show +1 handle.
	primeReg := resourcelifecycle.NewRegistry()
	primeLifetime := &registryLifetime{registry: primeReg, scope: resourcelifecycle.DeviceScope()}
	primeRT := &Runtime{}
	testutil.FailErr(t, "open prime runtime", primeRT.Open(ctx, filepath.Join(t.TempDir(), "store.db"), nil, slog.Default(), primeLifetime))
	testutil.FailErr(t, "dispose prime runtime", primeReg.Dispose(ctx, primeLifetime.scope))

	before := descriptors.ObserveNative()
	if !before.Available {
		t.Skip("native handle observation unavailable on this host")
	}

	// Reopen the same store repeatedly and also cycle distinct store roots.
	reopenDir := t.TempDir()
	for i := 1; i <= 3; i++ {
		exerciseStore(reopenDir, i)
	}
	for i := 4; i <= 6; i++ {
		exerciseStore(t.TempDir(), i)
	}

	after := descriptors.ObserveNative()
	if !after.Available {
		t.Fatal("native handle observation became unavailable")
	}
	if after.Count > before.Count {
		t.Fatalf("native handles leaked across runtime teardown/reopen: before=%d after=%d", before.Count, after.Count)
	}
}
