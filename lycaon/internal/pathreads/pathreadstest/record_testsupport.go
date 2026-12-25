// Package pathreadstest checks that a command's record of what it read
// recognizes every change that alters its result.
package pathreadstest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathreads"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Files is the tree a command runs in.
func Files() map[string]string {
	return map[string]string{
		"docs/a.txt": "alpha\nneedle\n", "docs/b.txt": "beta\n", "docs/sub/c.txt": "gamma\n", "docs/sub/d.txt": "delta\n",
		"other/a.txt": "alpha\n", "other/b.txt": "beta\n", "empty/": "", ".gitignore": "*.log\n",
	}
}

type change struct {
	name string
	// written has new content; replaced was created, deleted or renamed.
	written, replaced []string
	apply             func(root string) error
}

func changes() []change {
	at := func(root, path string) string { return filepath.Join(root, filepath.FromSlash(path)) }
	write := func(path, content string) func(string) error {
		return func(root string) error { return os.WriteFile(at(root, path), []byte(content), 0o644) }
	}
	return []change{
		{"write a named file", []string{"docs/a.txt"}, nil, write("docs/a.txt", "changed needle needle\n")},
		{"write a file that did not match", []string{"docs/b.txt"}, nil, write("docs/b.txt", "needle\nmore\n")},
		{"write a file below", []string{"docs/sub/c.txt"}, nil, write("docs/sub/c.txt", "needle\n")},
		{"make a file executable", []string{"docs/a.txt"}, nil, func(root string) error { return os.Chmod(at(root, "docs/a.txt"), 0o755) }},
		{"create beside", nil, []string{"docs/new.txt"}, write("docs/new.txt", "needle\n")},
		{"create below", nil, []string{"docs/sub/new.txt"}, write("docs/sub/new.txt", "needle\n")},
		{"create a missing file", nil, []string{"missing.txt"}, write("missing.txt", "needle\n")},
		{"delete a file", nil, []string{"docs/a.txt"}, func(root string) error { return os.Remove(at(root, "docs/a.txt")) }},
		{"rename a folder", nil, []string{"docs/sub", "docs/moved"}, func(root string) error { return os.Rename(at(root, "docs/sub"), at(root, "docs/moved")) }},
		{"rename the top folder", nil, []string{"docs", "moved"}, func(root string) error { return os.Rename(at(root, "docs"), at(root, "moved")) }},
		{"write an ignore file", []string{".gitignore"}, nil, write(".gitignore", "other/\n")},
		{"create an ignore file below", nil, []string{"docs/.gitignore"}, write("docs/.gitignore", "b.txt\nsub/\n")},
		{"create an ignore file of the other name", nil, []string{".ignore"}, write(".ignore", "docs/\n")},
		{"write behind a link", []string{"other/a.txt"}, nil, write("other/a.txt", "needle behind\n")},
		{"point a link elsewhere", nil, []string{"link.txt"}, func(root string) error {
			if err := os.Remove(at(root, "link.txt")); err != nil {
				return err
			}
			return os.Symlink("other/b.txt", at(root, "link.txt"))
		}},
	}
}

// Link is a link in the tree of Files to another file.
const Link = "link.txt"

// passClockTick returns once the file system gives a later time than the ones
// it gave so far, because two changes in one tick have the same time.
func passClockTick(t *testing.T) {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe")
	testutil.FailErr(t, "create probe", os.WriteFile(probe, nil, 0o600))
	at := func() int64 {
		info, err := os.Lstat(probe)
		testutil.FailErr(t, "read probe", err)
		return fspath.ObserveFile(info).Changed
	}
	for first := at(); at() == first; {
		testutil.FailErr(t, "touch probe", os.Chmod(probe, 0o600))
	}
}

// Check runs one command before and after each change, each time in a fresh
// tree. start seeds Files and returns the root with a function that runs the
// command there and renders its whole result.
func Check(t *testing.T, start func(t *testing.T) (root string, run func(context.Context) string)) {
	t.Helper()
	altered := 0
	for _, change := range changes() {
		root, run := start(t)
		root, err := filepath.EvalSymlinks(root)
		testutil.FailErr(t, "resolve the root", err)
		testutil.FailErr(t, "link into another folder", os.Symlink("other/a.txt", filepath.Join(root, Link)))
		var reads pathreads.Set
		before := run(pathreads.WithObserver(t.Context(), reads.Add))
		if reads.Overtaken() {
			t.Errorf("%s: a read-only run counts as a change to what it read", change.name)
		}
		passClockTick(t)
		testutil.FailErr(t, change.name, change.apply(root))
		if after := run(t.Context()); after == before {
			continue
		}
		altered++
		recognized := false
		for _, path := range change.written {
			recognized = recognized || reads.Written(filepath.Join(root, filepath.FromSlash(path)))
		}
		for _, path := range change.replaced {
			recognized = recognized || reads.Replaced(filepath.Join(root, filepath.FromSlash(path)))
		}
		if !recognized {
			t.Errorf("%s alters the result, and the record does not know it", change.name)
		}
		if !reads.Overtaken() {
			t.Errorf("%s alters the result, and no stamp of what was read shows it", change.name)
		}
		if !reads.Complete() {
			t.Errorf("%s: the record is not complete", change.name)
		}
	}
	if altered == 0 {
		t.Error("no change alters the result, so the command shows nothing")
	}
}
