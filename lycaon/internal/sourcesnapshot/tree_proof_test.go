//go:build linux || darwin

package sourcesnapshot

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// hiddenEdits change a tree without changing any file's size or modification
// time at the place where it was.
var hiddenEdits = map[string]func(t *testing.T, root, outside string){
	"edit": func(t *testing.T, root, _ string) {
		rewriteKeepingTime(t, filepath.Join(root, "a", "one.go"), "package one // v2\n")
	},
	"edit through an open file": func(t *testing.T, root, _ string) {
		path := filepath.Join(root, "a", "one.go")
		info, err := os.Stat(path)
		testutil.FailErr(t, "read time", err)
		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		testutil.FailErr(t, "open", err)
		_, err = file.WriteAt([]byte("PACKAGE"), 0)
		testutil.FailErr(t, "write", err)
		testutil.FailErr(t, "close", file.Close())
		testutil.FailErr(t, "restore time", os.Chtimes(path, info.ModTime(), info.ModTime()))
	},
	"edit through another name": func(t *testing.T, root, outside string) {
		alias := filepath.Join(outside, "alias")
		testutil.FailErr(t, "link", os.Link(filepath.Join(root, "a", "one.go"), alias))
		rewriteKeepingTime(t, alias, "package one // v2\n")
	},
	"replace": func(t *testing.T, root, outside string) {
		path, next := filepath.Join(root, "a", "one.go"), filepath.Join(outside, "next")
		info, err := os.Stat(path)
		testutil.FailErr(t, "read time", err)
		testutil.FailErr(t, "write replacement", os.WriteFile(next, []byte("package one // v2\n"), 0o644))
		testutil.FailErr(t, "set time", os.Chtimes(next, info.ModTime(), info.ModTime()))
		testutil.FailErr(t, "replace", os.Rename(next, path))
	},
	"swap files": func(t *testing.T, root, _ string) {
		swapPaths(t, filepath.Join(root, "a", "one.go"), filepath.Join(root, "a", "two.go"))
	},
	"swap files of two folders": func(t *testing.T, root, _ string) {
		swapPaths(t, filepath.Join(root, "a", "one.go"), filepath.Join(root, "b", "one.go"))
	},
	"swap folders": func(t *testing.T, root, _ string) {
		swapPaths(t, filepath.Join(root, "a"), filepath.Join(root, "b"))
	},
	"swap the root": func(t *testing.T, root, outside string) {
		other := filepath.Join(outside, "other")
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Join(other, "a"), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(other, "a", "one.go"), []byte("package one // v2\n"), 0o644))
		swapPaths(t, root, other)
	},
	"ignore rule": func(t *testing.T, root, _ string) {
		rewriteKeepingTime(t, filepath.Join(root, "b", ".gitignore"), "one.go\n.gitignore\n")
	},
	"add": func(t *testing.T, root, _ string) {
		testutil.FailErr(t, "add", os.WriteFile(filepath.Join(root, "b", "new.go"), nil, 0o644))
	},
	"remove": func(t *testing.T, root, _ string) {
		testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, "b", "two.go")))
	},
}

func rewriteKeepingTime(t *testing.T, path, content string) {
	t.Helper()
	info, err := os.Stat(path)
	testutil.FailErr(t, "read time", err)
	if info.Size() != int64(len(content)) {
		t.Fatalf("%s has %d bytes, its edit %d", path, info.Size(), len(content))
	}
	testutil.FailErr(t, "rewrite", os.WriteFile(path, []byte(content), 0o644))
	testutil.FailErr(t, "restore time", os.Chtimes(path, info.ModTime(), info.ModTime()))
}

func surveyedTree(t *testing.T) (root, outside string) {
	t.Helper()
	parent := t.TempDir()
	root, outside = filepath.Join(parent, "root"), filepath.Join(parent, "outside")
	testutil.FailErr(t, "create folder", os.MkdirAll(outside, 0o755))
	for name, content := range map[string]string{
		"a/one.go": "package one // v1\n", "a/two.go": "package two // v1\n",
		"b/one.go": "package six // v1\n", "b/two.go": "package ten // v1\n",
		"b/.gitignore": "six.go\n.gitignore\n",
	} {
		writeSource(t, root, name, content)
	}
	return root, outside
}

// One survey of a tree at rest is enough where no watcher vouches for it. An edit
// during the survey either brings a second one, which has it, or came after the
// survey was done with the place, and then the capture is the tree before it. The
// next capture has it in any case.
func TestOneSurveyProvesATreeAtRestAndNoOther(t *testing.T) {
	type moment string
	const before, first, late moment = "before the capture", "as the survey begins", "after the last folder but the root"
	for name, edit := range hiddenEdits {
		for _, when := range []moment{before, first, late} {
			t.Run(name+" "+string(when), func(t *testing.T) {
				store := openSnapshotStore(t)
				controlWatcher(store, func(string) repochange.SettleStatus { return repochange.SettleUnproven })
				root, outside := surveyedTree(t)
				capture := func() Snapshot {
					snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
					testutil.FailErr(t, "capture", err)
					if snap.Quality != CaptureExact {
						t.Fatalf("quality = %q", snap.Quality)
					}
					return snap
				}
				repochangetest.Settle(t, root)
				start := entryPaths(t, store, capture())
				once := sync.OnceFunc(func() { edit(t, root, outside) })
				if when == before {
					once()
					repochangetest.Settle(t, root)
				}
				surveys := 0
				store.onSurvey = func(string) {
					if surveys++; when == first {
						once()
					}
				}
				store.onFolder = func(rel string) {
					if when == late && rel != "." {
						once()
					}
				}
				got := entryPaths(t, store, capture())
				if when == before && surveys != 1 || when == first && surveys == 1 {
					t.Errorf("%d surveys", surveys)
				}
				store.onSurvey, store.onFolder = nil, nil
				fresh := openSnapshotStore(t)
				want, err := fresh.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Verify: VerifyReread})
				testutil.FailErr(t, "read the tree afresh", err)
				now := entryPaths(t, fresh, want)
				if when == late && surveys == 1 {
					if !maps.Equal(got, start) {
						t.Errorf("capture = %v, want the tree as the survey began, %v", got, start)
					}
				} else if !maps.Equal(got, now) {
					t.Errorf("capture = %v, want what is on disk, %v", got, now)
				}
				if next := entryPaths(t, store, capture()); !maps.Equal(next, now) {
					t.Errorf("next capture = %v, want what is on disk, %v", next, now)
				}
			})
		}
	}
}

// asked is a context that reports when its caller waits for shared work.
type asked struct {
	context.Context
	waiting func()
}

func (a asked) Done() <-chan struct{} {
	a.waiting()
	return a.Context.Done()
}

// Everybody who asks while one capture reads shares the next one, which begins
// after they asked.
func TestCallersDuringACaptureShareTheNext(t *testing.T) {
	for _, status := range []repochange.SettleStatus{repochange.SettleQuiet, repochange.SettleUnproven, repochange.SettleUnwatched} {
		store := openSnapshotStore(t)
		controlWatcher(store, func(string) repochange.SettleStatus { return status })
		root, _ := surveyedTree(t)
		reading, release := make(chan struct{}), make(chan struct{})
		surveys := 0
		hold := sync.OnceFunc(func() { close(reading); <-release })
		store.onSurvey = func(string) { surveys++; hold() }
		request := func(verify Verify) Request { return Request{Roots: []Root{{Path: root}}, Verify: verify} }
		firstDone := make(chan error, 1)
		go func() {
			_, err := store.Ensure(t.Context(), request(VerifyContent))
			firstDone <- err
		}()
		testutil.AwaitClosed(t, "the first capture reads", reading)
		writeSource(t, root, "a/one.go", "package one // later\n")

		verifies := []Verify{VerifyContent, VerifyContent, VerifyContent}
		if status == repochange.SettleUnproven {
			// There both read the same.
			verifies = append(verifies, VerifyStat, VerifyStat)
		}
		type outcome struct {
			snap Snapshot
			err  error
		}
		results := make(chan outcome, len(verifies))
		for _, verify := range verifies {
			waits := make(chan struct{})
			ctx := asked{t.Context(), sync.OnceFunc(func() { close(waits) })}
			go func() {
				snap, err := store.Ensure(ctx, request(verify))
				results <- outcome{snap, err}
			}()
			testutil.AwaitClosed(t, "the caller waits", waits)
		}
		repochangetest.Settle(t, root)
		// The first capture began before the edit and needs a second survey.
		close(release)
		testutil.FailErr(t, "first capture", testutil.Receive(t, "first capture", firstDone))
		for range verifies {
			got := testutil.Receive(t, "shared capture", results)
			testutil.FailErr(t, "shared capture", got.err)
			if entry := lookupEntry(t, store, got.snap, "a/one.go"); entry.Size != int64(len("package one // later\n")) {
				t.Errorf("status %v: a caller got a capture from before it asked", status)
			}
		}
		first := 2
		if status == repochange.SettleQuiet {
			first = 1
		}
		if surveys != first+1 {
			t.Errorf("status %v: %d surveys for %d callers, want %d", status, surveys, 1+len(verifies), first+1)
		}
	}
}
