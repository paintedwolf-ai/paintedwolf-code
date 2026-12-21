//go:build darwin && cgo

package repochange

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

// FSEvents exists only on macOS; platform_watcher_fsnotify_test.go tests the
// Linux watcher.
func TestFSEventsWatcherIsRecursiveWithoutPerFileDescriptors(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "src", "generated")
	testutil.FailErr(t, "mkdir fixture", os.MkdirAll(nested, 0o755))
	for i := range 1000 {
		name := filepath.Join(nested, time.Unix(int64(i), 0).Format("150405.000000000"))
		testutil.FailErr(t, "write fixture", os.WriteFile(name, []byte("fixture"), 0o644))
	}
	before := resourceguard.DescriptorCount(t)
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))
	testutil.FailErr(t, "add nested", w.Add(nested))
	after := resourceguard.DescriptorCount(t)
	// O(1) descriptors for the recursive root stream + private same-volume sentinel dir (vs 1,000 files).
	if delta := after - before; delta > 32 {
		t.Fatalf("FSEvents opened %d descriptors for a 1,000-file tree", delta)
	}

	target := filepath.Join(nested, "fresh.go")
	testutil.FailErr(t, "write nested file", os.WriteFile(target, []byte("package fresh"), 0o644))
	wantWatcherEvent(t, w, target)
}

func TestFSEventsWatcherExtendsToExternalGitMetadata(t *testing.T) {
	root := t.TempDir()
	common := t.TempDir()
	refs := filepath.Join(common, "refs", "heads")
	testutil.FailErr(t, "mkdir refs", os.MkdirAll(refs, 0o755))
	testutil.FailErr(t, "seed external ref", os.WriteFile(filepath.Join(refs, "main"), []byte("cafebabe\n"), 0o644))
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	t.Cleanup(func() { _ = w.Close() })
	testutil.FailErr(t, "add root", w.Add(root))
	testutil.FailErr(t, "add external refs", w.Add(refs))

	// The ref is created after registration, so any event for it is a post-registration event.
	target := filepath.Join(refs, "topic")
	testutil.FailErr(t, "write external ref", os.WriteFile(target, []byte("deadbeef\n"), 0o644))
	wantWatcherEvent(t, w, target)
}

func TestFSEventsWatcherCloseDoesNotDependOnConsumerDrain(t *testing.T) {
	root := t.TempDir()
	w, err := newPlatformWatcher(root)
	testutil.FailErr(t, "new watcher", err)
	testutil.FailErr(t, "add root", w.Add(root))
	for i := range fseventsQueueLimit + 512 {
		name := filepath.Join(root, time.Unix(int64(i), 0).Format("150405.000000000"))
		testutil.FailErr(t, "write burst", os.WriteFile(name, []byte("x"), 0o644))
	}
	stream := w.(*fseventsPlatformWatcher)
	testutil.WaitFor(t, "the burst waits behind the undrained consumer", func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return len(stream.queue) > 0 || stream.collapsed
	})
	closed := make(chan struct{})
	go func() {
		_ = w.Close()
		close(closed)
	}()
	testutil.AwaitClosed(t, "Close returns with the consumer undrained", closed)
}

func TestFSEventsResyncFlagsDeliverWholeTreeResyncThroughWatcher(t *testing.T) {
	root := t.TempDir()
	resolved, err := resolveWatchPath(root)
	testutil.FailErr(t, "resolve root", err)

	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)
	reg.Ensure(t.Context(), root)
	if status := reg.SettleStatus(t.Context(), root, 5*time.Second); status != SettleQuiet {
		t.Fatalf("initial settle = %v, want %v", status, SettleQuiet)
	}

	key, err := filepath.Abs(root)
	testutil.FailErr(t, "abs root", err)
	reg.mu.Lock()
	ww := reg.byDir[key]
	reg.mu.Unlock()
	if ww == nil {
		t.Fatal("watcher not registered for root")
	}
	fw, ok := ww.watcher.(*fseventsPlatformWatcher)
	if !ok {
		t.Fatalf("platform watcher type = %T, want *fseventsPlatformWatcher", ww.watcher)
	}
	fw.mu.Lock()
	streamEvents := fw.pumps[0].stream.Events
	fw.mu.Unlock()

	var (
		mu       sync.Mutex
		observed []Event
	)
	unbind := RegisterObserver(func(_ context.Context, ev Event) {
		if canonicalDir(ev.ProjectDir) != canonicalDir(root) || ev.Kind != WorktreeChanged {
			return
		}
		mu.Lock()
		observed = append(observed, ev)
		mu.Unlock()
	})
	defer unbind()

	cases := []struct {
		name string
		flag fsevents.EventFlags
	}{
		{name: "MustScanSubDirs", flag: fsevents.MustScanSubDirs},
		{name: "KernelDropped", flag: fsevents.KernelDropped},
		{name: "UserDropped", flag: fsevents.UserDropped},
		{name: "EventIDsWrapped", flag: fsevents.EventIDsWrapped},
		{name: "RootChanged", flag: fsevents.RootChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			observed = observed[:0]
			mu.Unlock()

			streamEvents <- []fsevents.Event{{
				Path:  filepath.Join(resolved, "watched"),
				Flags: tc.flag,
			}}
			if status := reg.SettleStatus(t.Context(), root, 5*time.Second); status != SettleQuiet {
				t.Fatalf("settle after %s = %v, want %v", tc.name, status, SettleQuiet)
			}

			mu.Lock()
			got := slices.Clone(observed)
			mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("observed %d WorktreeChanged events for %s, want 1: %+v", len(got), tc.name, got)
			}
			ev := got[0]
			if !slices.Equal(ev.Paths, []string{"."}) {
				t.Fatalf("paths for %s = %v, want [.]", tc.name, ev.Paths)
			}
			if len(ev.Changes) != 1 || ev.Changes[0] != (WorktreeChange{Path: ".", Kind: WorktreeChangeResync}) {
				t.Fatalf("changes for %s = %+v, want [{Path:. Kind:WorktreeChangeResync}]", tc.name, ev.Changes)
			}
			if !StructuralPaths(ev).Full {
				t.Fatalf("StructuralPaths(%s).Full = false, want true", tc.name)
			}
		})
	}
}

func wantWatcherEvent(t *testing.T, w platformWatcher, target string) {
	t.Helper()
	var seen []fsnotify.Event
	for {
		select {
		case event := <-w.EventChannel():
			seen = append(seen, event)
			if event.Name == target && event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) != 0 {
				return
			}
		case <-t.Context().Done():
			t.Fatalf("no event for %q; received %+v", target, seen)
		}
	}
}
