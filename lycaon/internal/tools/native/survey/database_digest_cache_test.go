//go:build darwin || linux

package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"golang.org/x/sys/unix"
)

func newCachedCommandView(t *testing.T, root string, digests *workspace.DigestCache, opened *[]string) *DatabaseView {
	t.Helper()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	v.Digests = digests
	baseCapture := v.Capture
	v.Capture = func(ctx context.Context, path string) (string, func(), error) {
		*opened = append(*opened, filepath.Base(path))
		return baseCapture(ctx, path)
	}
	t.Cleanup(v.Close)
	return v
}

func settleDigestCache(t *testing.T, root string, digests *workspace.DigestCache, names ...string) []graph.File {
	t.Helper()
	var files []graph.File
	testutil.WaitFor(t, "files settle for digest cache", func() bool {
		var opened []string
		v := newCachedCommandView(t, root, digests, &opened)
		got, err := v.Files(t.Context())
		testutil.FailErr(t, "Files", err)
		files = got
		for _, name := range names {
			entry, ok := digests.Get("r1", filepath.Join(root, filepath.FromSlash(name)))
			if !ok || !entry.Settled {
				return false
			}
		}
		return true
	})
	return files
}

func newTestDigestCache(t *testing.T) *workspace.DigestCache {
	t.Helper()
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 16 << 20, State: 16 << 20})
	testutil.FailErr(t, "memory", err)
	cache := workspace.NewDigestCache(projectpaths.DatabaseBudget{Memory: mem})
	t.Cleanup(func() {
		cache.Close()
		if usage := mem.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
			t.Errorf("digest cache leaked memory: %+v", usage)
		}
	})
	return cache
}

func digestByPath(files []graph.File) map[string]string {
	out := make(map[string]string, len(files))
	for _, f := range files {
		out[f.Path] = f.Digest
	}
	return out
}

func TestDatabaseViewDigestCacheSkipsOpensWhenUnchangedAndRereadsEveryChange(t *testing.T) {
	t.Parallel()

	t.Run("second command without change opens zero files", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write a", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\nfunc A() {}\n"), 0o600))
		testutil.FailErr(t, "write b", os.WriteFile(filepath.Join(root, "b.go"), []byte("package p\nfunc B() {}\n"), 0o600))
		digests := newTestDigestCache(t)

		first := settleDigestCache(t, root, digests, "a.go", "b.go")

		var opened []string
		v2 := newCachedCommandView(t, root, digests, &opened)
		second, err := v2.Files(t.Context())
		testutil.FailErr(t, "second Files", err)
		if len(opened) != 0 {
			t.Fatalf("second command opened %v for hashing, want 0", opened)
		}
		if len(second) != len(first) {
			t.Fatalf("second files = %v, want %v", second, first)
		}
	})

	t.Run("changed content with size and mtime restored rereads", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "a.go")
		v1 := "package p\nfunc A() {}\n"
		v2 := "package p\nfunc B() {}\n"
		testutil.FailErr(t, "write v1", os.WriteFile(target, []byte(v1), 0o600))
		digests := newTestDigestCache(t)

		settleDigestCache(t, root, digests, "a.go")

		info, err := os.Stat(target)
		testutil.FailErr(t, "stat", err)
		testutil.FailErr(t, "write v2", os.WriteFile(target, []byte(v2), 0o600))
		testutil.FailErr(t, "chtimes", os.Chtimes(target, info.ModTime(), info.ModTime()))

		var opened []string
		view := newCachedCommandView(t, root, digests, &opened)
		files, err := view.Files(t.Context())
		testutil.FailErr(t, "Files after same-size/mtime edit", err)
		if len(opened) == 0 {
			t.Fatal("expected file to be reread after same-size/mtime edit")
		}
		if got := digestByPath(files)["a.go"]; got != textfile.StringSHA256(v2) {
			t.Fatalf("digest = %q, want %q", got, textfile.StringSHA256(v2))
		}
	})

	t.Run("file replaced by another rereads", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "a.go")
		v1 := "package p\nfunc A() {}\n"
		v2 := "package p\nfunc Z() {}\n"
		testutil.FailErr(t, "write v1", os.WriteFile(target, []byte(v1), 0o600))
		digests := newTestDigestCache(t)

		settleDigestCache(t, root, digests, "a.go")

		tmp := filepath.Join(t.TempDir(), "replacement.go")
		testutil.FailErr(t, "write replacement", os.WriteFile(tmp, []byte(v2), 0o600))
		testutil.FailErr(t, "rename over target", os.Rename(tmp, target))

		var opened []string
		view := newCachedCommandView(t, root, digests, &opened)
		files, err := view.Files(t.Context())
		testutil.FailErr(t, "Files after replace", err)
		if len(opened) == 0 {
			t.Fatal("expected replaced file to be reread")
		}
		if got := digestByPath(files)["a.go"]; got != textfile.StringSHA256(v2) {
			t.Fatalf("digest = %q, want %q", got, textfile.StringSHA256(v2))
		}
	})

	t.Run("two files exchanged reread", func(t *testing.T) {
		root := t.TempDir()
		aPath := filepath.Join(root, "a.go")
		bPath := filepath.Join(root, "b.go")
		aText := "package p\nfunc A() {}\n"
		bText := "package p\nfunc B() {}\n"
		testutil.FailErr(t, "write a", os.WriteFile(aPath, []byte(aText), 0o600))
		testutil.FailErr(t, "write b", os.WriteFile(bPath, []byte(bText), 0o600))
		digests := newTestDigestCache(t)

		settleDigestCache(t, root, digests, "a.go", "b.go")

		tmp := filepath.Join(t.TempDir(), "swap.go")
		testutil.FailErr(t, "a->tmp", os.Rename(aPath, tmp))
		testutil.FailErr(t, "b->a", os.Rename(bPath, aPath))
		testutil.FailErr(t, "tmp->b", os.Rename(tmp, bPath))

		var opened []string
		view := newCachedCommandView(t, root, digests, &opened)
		files, err := view.Files(t.Context())
		testutil.FailErr(t, "Files after swap", err)
		if len(opened) < 2 {
			t.Fatalf("opened = %v, want both swapped files reread", opened)
		}
		got := digestByPath(files)
		if got["a.go"] != textfile.StringSHA256(bText) || got["b.go"] != textfile.StringSHA256(aText) {
			t.Fatalf("swapped digests = %v, want a=%s b=%s", got, textfile.StringSHA256(bText), textfile.StringSHA256(aText))
		}
	})

	t.Run("write during read is not kept and next command rereads", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "a.go")
		v1 := "package p\nfunc A() {}\n"
		testutil.FailErr(t, "write v1", os.WriteFile(target, []byte(v1), 0o600))
		digests := newTestDigestCache(t)

		// Capture reports an unstable proof (obsBefore != obsAfter during read).
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v1View, _, _ := scopedSource(t, root, tc)
		defer v1View.Close()
		v1View.Digests = digests
		baseCapture := v1View.Capture
		v1View.Capture = func(ctx context.Context, path string) (string, func(), error) {
			outer := fspath.DiskReadObserverFromContext(ctx)
			innerCtx := fspath.WithDiskReadObserver(ctx, func(p fspath.DiskReadProof) {
				if outer != nil {
					p.Stable = false
					p.Settled = false
					outer(p)
				}
			})
			return baseCapture(innerCtx, path)
		}
		_, err := v1View.Files(t.Context())
		testutil.FailErr(t, "Files with unstable proof", err)
		if _, ok := digests.Get("r1", target); ok {
			t.Fatal("expected unstable read not to be kept in DigestCache")
		}

		var opened []string
		v2View := newCachedCommandView(t, root, digests, &opened)
		_, err = v2View.Files(t.Context())
		testutil.FailErr(t, "second Files", err)
		if len(opened) == 0 {
			t.Fatal("expected next command to reread file whose earlier read was unstable")
		}
	})

	t.Run("write through mapping after settle rereads", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "a.go")
		initial := "package p\nfunc A() {}\n"
		testutil.FailErr(t, "write initial", os.WriteFile(target, []byte(initial), 0o600))
		digests := newTestDigestCache(t)

		files1 := settleDigestCache(t, root, digests, "a.go")
		if got := digestByPath(files1)["a.go"]; got != textfile.StringSHA256(initial) {
			t.Fatalf("settled digest = %q, want %q", got, textfile.StringSHA256(initial))
		}

		file, err := os.OpenFile(target, os.O_RDWR, 0)
		testutil.FailErr(t, "open rw", err)
		mapped, err := unix.Mmap(int(file.Fd()), 0, len(initial), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		testutil.FailErr(t, "mmap", errors.Join(err, file.Close()))

		idx := len("package p\nfunc ")
		mapped[idx] = 'Y'
		testutil.FailErr(t, "munmap", unix.Munmap(mapped))

		var opened2 []string
		v2 := newCachedCommandView(t, root, digests, &opened2)
		files2, err := v2.Files(t.Context())
		testutil.FailErr(t, "second Files after mmap write", err)
		if len(opened2) == 0 {
			t.Fatal("expected file written through mapping to be reread")
		}
		want2 := "package p\nfunc Y() {}\n"
		if got := digestByPath(files2)["a.go"]; got != textfile.StringSHA256(want2) {
			t.Fatalf("second digest = %q, want %q", got, textfile.StringSHA256(want2))
		}
	})

	t.Run("write through earlier mapping rereads", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "a.go")
		initial := "package p\nfunc A() {}\n"
		testutil.FailErr(t, "write initial", os.WriteFile(target, []byte(initial), 0o600))
		digests := newTestDigestCache(t)

		file, err := os.OpenFile(target, os.O_RDWR, 0)
		testutil.FailErr(t, "open rw", err)
		mapped, err := unix.Mmap(int(file.Fd()), 0, len(initial), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		testutil.FailErr(t, "mmap", errors.Join(err, file.Close()))

		idx := len("package p\nfunc ")
		mapped[idx] = 'X'

		var opened1 []string
		v1 := newCachedCommandView(t, root, digests, &opened1)
		files1, err := v1.Files(t.Context())
		testutil.FailErr(t, "first Files under mmap", err)
		want1 := "package p\nfunc X() {}\n"
		if got := digestByPath(files1)["a.go"]; got != textfile.StringSHA256(want1) {
			t.Fatalf("first digest = %q, want %q", got, textfile.StringSHA256(want1))
		}

		mapped[idx] = 'Y'
		testutil.FailErr(t, "munmap", unix.Munmap(mapped))

		var opened2 []string
		v2 := newCachedCommandView(t, root, digests, &opened2)
		files2, err := v2.Files(t.Context())
		testutil.FailErr(t, "second Files after earlier mmap write", err)
		if len(opened2) == 0 {
			t.Fatal("expected file written through earlier mapping to be reread")
		}
		want2 := "package p\nfunc Y() {}\n"
		if got := digestByPath(files2)["a.go"]; got != textfile.StringSHA256(want2) {
			t.Fatalf("second digest = %q, want %q", got, textfile.StringSHA256(want2))
		}
	})

	t.Run("unsettled filesystem rereads", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "a.go")
		text := "package p\nfunc A() {}\n"
		testutil.FailErr(t, "write", os.WriteFile(target, []byte(text), 0o600))
		digests := newTestDigestCache(t)

		info, err := os.Lstat(target)
		testutil.FailErr(t, "lstat", err)
		obs := fspath.ObserveFile(info)
		// Record an exact matching observation with Settled=false (non-settling filesystem).
		digests.Put(t.Context(), "r1", target, workspace.FileDigest{
			Observation: obs,
			Settled:     false,
			Digest:      textfile.StringSHA256(text),
			Lang:        "go",
			Size:        int64(len(text)),
		})

		var opened []string
		v := newCachedCommandView(t, root, digests, &opened)
		// Wrap capture so the read also reports Settled=false (non-settling filesystem).
		baseCapture := v.Capture
		v.Capture = func(ctx context.Context, path string) (string, func(), error) {
			// Replace observer with one that forces Settled=false.
			return baseCapture(fspath.WithDiskReadObserver(ctx, func(fspath.DiskReadProof) {}), path)
		}
		_, err = v.Files(t.Context())
		testutil.FailErr(t, "Files on unsettled fs", err)
		if len(opened) == 0 {
			t.Fatal("expected file on non-settling filesystem to be reread")
		}
	})
}
