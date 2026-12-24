package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNavigationExactHiddenPathSurvivesOrdinaryEdits(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "hidden folder", os.Mkdir(filepath.Join(root, ".hidden"), 0700))
	name := filepath.Join(root, ".hidden", "ignored.txt")
	testutil.FailErr(t, "hidden file", os.WriteFile(name, []byte("first"), 0600))
	p := &Project{ID: "p", Roots: []Root{{ID: "r", Path: root}}}
	ref := api.NavigationReference{Mention: ".hidden/ignored.txt", Path: ".hidden/ignored.txt", ProjectID: "p", RootID: "r", Explicit: true, Status: api.NavigationPending}
	out, err := ResolveNavigation(t.Context(), p, ref)
	testutil.FailErr(t, "resolve link", err)
	if out.Status != api.NavigationResolved {
		t.Fatalf("explicit: %+v", out)
	}
	testutil.FailErr(t, "edit target", os.WriteFile(name, []byte("different bytes"), 0600))
	changed, err := ResolveNavigation(t.Context(), p, out)
	testutil.FailErr(t, "resolve link", err)
	if changed.Status != api.NavigationResolved || len(changed.Candidates) != 0 {
		t.Fatalf("changed binding: %+v", changed)
	}
	testutil.FailErr(t, "delete target", os.Remove(name))
	missing, err := ResolveNavigation(t.Context(), p, changed)
	testutil.FailErr(t, "resolve link", err)
	if missing.Status != api.NavigationMissing || missing.Path != out.Path || len(missing.Candidates) != 0 {
		t.Fatalf("deleted binding: %+v", missing)
	}
	p.Roots = []Root{{ID: "replacement", Path: root}}
	unavailable, err := ResolveNavigation(t.Context(), p, out)
	testutil.FailErr(t, "resolve link", err)
	if unavailable.Status != api.NavigationUnavailable || unavailable.RootID != "r" {
		t.Fatalf("detached root=%+v", unavailable)
	}
}

func TestNavigationWithoutAnAnswerKeepsItsReference(t *testing.T) {
	ref := api.NavigationReference{Mention: "a.go", ProjectID: "p", RootID: "r", Path: "a.go", Status: api.NavigationResolved, Candidates: []api.NavigationTarget{}}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := ResolveNavigation(ended, &Project{ID: "p"}, ref)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, ref) {
		t.Fatalf("ended request = %+v, %v", got, err)
	}
	failed := &os.PathError{Op: "stat", Path: "a.go", Err: syscall.EIO}
	if status, err := NavigationRefusal(failed); !errors.Is(err, syscall.EIO) || status != "" {
		t.Fatalf("failed read = %q, %v, want no answer", status, err)
	}
}

func BenchmarkNavigationExactRepository(b *testing.B) {
	root := navigationBenchmarkRepository(b)
	config := b.TempDir()
	b.Setenv("LYCAON_CONFIG_DIR", config)
	p := &Project{ID: "p", Roots: []Root{{ID: "r", Path: root, IsPrimary: true}}}
	var refs []api.NavigationReference
	for _, name := range []string{"packages/pkg-0000/file-000.txt", "packages/pkg-0999/file-099.txt", ".git/HEAD", "README.md"} {
		refs = append(refs, api.NavigationReference{ProjectID: "p", RootID: "r", Path: name})
	}
	resolveAll := func() {
		for _, ref := range refs {
			resolved, err := ResolveNavigation(b.Context(), p, ref)
			if err != nil || resolved.Status != api.NavigationResolved {
				b.Fatalf("destination unavailable: %+v, %v", resolved, err)
			}
		}
	}
	resolveAll()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		resolveAll()
	}
	b.StopTimer()
	files, err := os.ReadDir(config)
	testutil.FailErr(b, "inspect navigation cache directory", err)
	if len(files) != 0 {
		b.Fatal("exact navigation created repository discovery state")
	}
}

func navigationBenchmarkRepository(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	payload := filepath.Join(root, "README.md")
	testutil.FailErr(b, "write navigation fixture payload", os.WriteFile(payload, []byte("fixture\n"), 0600))
	testutil.FailErr(b, "create hidden navigation folder", os.Mkdir(filepath.Join(root, ".git"), 0700))
	testutil.FailErr(b, "write hidden navigation target", os.Link(payload, filepath.Join(root, ".git", "HEAD")))
	for directory := range 1000 {
		folder := filepath.Join(root, "packages", fmt.Sprintf("pkg-%04d", directory))
		testutil.FailErr(b, "create navigation fixture folder", os.MkdirAll(folder, 0700))
		// One inode per folder stays under ext4's 65,000-link ceiling.
		first := filepath.Join(folder, "file-000.txt")
		testutil.FailErr(b, "write navigation fixture folder payload", os.WriteFile(first, []byte("fixture\n"), 0600))
		for file := 1; file < 100; file++ {
			testutil.FailErr(b, "create navigation fixture file", os.Link(first, filepath.Join(folder, fmt.Sprintf("file-%03d.txt", file))))
		}
	}
	return root
}
