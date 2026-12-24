package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInotifyRoutesSurviveAliasRemoval(t *testing.T) {
	dir := t.TempDir()
	handle, err := os.Open(dir)
	testutil.FailErr(t, "open directory", err)
	defer handle.Close()
	stream, err := newBackendStream()
	testutil.FailErr(t, "open stream", err)
	defer stream.Close()
	paths := []string{dir, filepath.Join(t.TempDir(), "alias")}
	routes := map[string]uint64{}
	for _, path := range paths {
		id, err := stream.(*inotifyStream).AddAt(path, handle)
		testutil.FailErr(t, "add route", err)
		if !stream.Has(path) || id == 0 || routes[dir] == id {
			t.Fatalf("invalid route %s id=%d, existing=%v", path, id, routes)
		}
		routes[path] = id
	}
	for _, path := range paths {
		child := filepath.Base(path)
		testutil.FailErr(t, "create child", os.Mkdir(filepath.Join(dir, child), 0o700))
		want := map[string]uint64{}
		for parent, id := range routes {
			want[filepath.Join(parent, child)] = id
		}
		for len(want) != 0 {
			ev := testutil.Receive(t, "child creation", stream.Events())
			if ev.regID == 0 || want[ev.event.Name] != ev.regID {
				t.Fatalf("event %+v outside live routes %v", ev, want)
			}
			delete(want, ev.event.Name)
		}
		testutil.FailErr(t, "remove route", stream.Remove(path))
		delete(routes, path)
		if stream.Has(path) || len(stream.WatchList()) != len(routes) {
			t.Fatalf("remaining routes %v, want %v", stream.WatchList(), routes)
		}
	}
}
