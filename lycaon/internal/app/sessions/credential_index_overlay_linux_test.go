package sessions

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Inotify is nonrecursive. A recovery-only container must be covered before
// the first ordinary sibling appears, even when a populated tree moves in.
func TestCredentialOverlayNativeSiblingLifecycle(t *testing.T) {
	for _, tc := range []struct{ name, parent, moved string }{
		{"baseline", "", ""},
		{"new-container", "", ".paintedwolf"},
		{"moved-tree", "new", "new"},
		{"under-boundary", "nested", "nested/.paintedwolf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repochangetest.Acquire(t)
			files := credentialFilesFixture(t)
			root := attachCredentialRoot(t, files)
			overlay := filepath.Join(root, tc.parent, ".paintedwolf")
			incoming := t.TempDir()
			if tc.name == "under-boundary" {
				testutil.FailErr(t, "create nested checkout", os.MkdirAll(filepath.Join(root, tc.parent, ".git"), 0o700))
			}
			initial := overlay
			if tc.moved != "" {
				initial = filepath.Join(incoming, tc.parent, ".paintedwolf")
			}
			recovery := filepath.Join(initial, "recovery")
			testutil.FailErr(t, "prepare private tree", os.MkdirAll(recovery, 0o700))
			testutil.FailErr(t, "prepare private candidate", os.WriteFile(filepath.Join(recovery, ".env"), []byte("TOKEN=private-overlay-3111\n"), 0o600))
			barrier := filepath.Join(root, "barrier.txt")
			testutil.FailErr(t, "prepare native stream barrier", os.WriteFile(barrier, nil, 0o600))
			files.startCredentialIndex()
			t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
			testutil.FailErr(t, "await baseline", awaitCredentials(t.Context(), files))
			testutil.WaitFor(t, "complete native coverage", func() bool { return repochange.CredentialCoverage(root).Complete })
			if tc.moved == "" && repochange.Coverage(root).Watched != 2 {
				t.Fatal("expected watches on root and overlay container only")
			}

			rel := filepath.ToSlash(filepath.Join(tc.parent, ".paintedwolf", ".env"))
			var events atomic.Int64
			var passed atomic.Bool
			observe := func(_ context.Context, ev repochange.Event) {
				if !slices.Contains(ev.Sources(), repochange.SourceWatcher) || !sameCredentialRootDir(ev.ProjectDir, root) {
					return
				}
				for _, change := range ev.Changes {
					switch change.Path {
					case "barrier.txt":
						passed.Store(true)
					case rel:
						events.Add(1)
					}
				}
			}
			t.Cleanup(repochange.RegisterObserver(observe))
			t.Cleanup(repochange.RegisterCredentialObserver(observe))
			if tc.moved != "" {
				testutil.FailErr(t, "move recovery-only tree into watch", os.Rename(filepath.Join(incoming, tc.moved), filepath.Join(root, tc.moved)))
				// The next event from the same inotify queue proves adoption
				// returned before installing the first ordinary sibling.
				testutil.FailErr(t, "advance native stream", os.WriteFile(barrier, []byte("ready"), 0o600))
				testutil.WaitFor(t, "native event after move", passed.Load)
			}
			candidate := filepath.Join(incoming, "candidate")
			testutil.FailErr(t, "prepare ordinary candidate", os.WriteFile(candidate, []byte("TOKEN=ordinary-overlay-4111\n"), 0o600))
			live := filepath.Join(overlay, ".env")
			for _, add := range []bool{true, false} {
				from, to := candidate, live
				if !add {
					from, to = to, from
				}
				before := events.Load()
				testutil.FailErr(t, "move ordinary sibling", os.Rename(from, to))
				testutil.WaitFor(t, "native event naming ordinary sibling", func() bool { return events.Load() > before })
				testutil.FailErr(t, "reconcile sibling", awaitCredentials(t.Context(), files))
				active := activeCredentialSecrets(files, "proj-1")
				if active["private-overlay-3111"] || active["ordinary-overlay-4111"] != add {
					t.Fatalf("wrong private exclusion or ordinary sibling state after add=%v", add)
				}
			}
		})
	}
}
