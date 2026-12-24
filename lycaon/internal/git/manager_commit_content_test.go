package git

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// absent marks a file that HEAD, the index or the disk does not hold.
const absent = "(absent)"

// Every way a file can differ between HEAD, the index and the disk.
var commitContents = []struct{ path, head, staged, disk string }{
	{"unchanged.txt", "head\n", "head\n", "head\n"},
	{"staged.txt", "head\n", "staged\n", "staged\n"},
	{"staged-then-edited.txt", "head\n", "staged\n", "disk\n"},
	{"edited.txt", "head\n", "head\n", "disk\n"},
	{"added-then-edited.txt", absent, "staged\n", "disk\n"},
	{"untracked.txt", absent, absent, "disk\n"},
	{"marked-for-adding.txt", absent, absent, "disk\n"},
	{"staged-then-deleted.txt", "head\n", "staged\n", absent},
	{"deleted.txt", "head\n", "head\n", absent},
	{"removal-staged.txt", "head\n", absent, absent},
	{"removal-staged-file-kept.txt", "head\n", absent, "disk\n"},
}

func commitContentFixture(t *testing.T) string {
	t.Helper()
	return CloneFixtureRepo(t, "commit-contents", func(dir string) {
		gittest.Init(t, dir)
		write := func(path, content string) {
			file := filepath.Join(dir, path)
			if content == absent {
				if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
					testutil.FailErr(t, "remove "+path, err)
				}
				return
			}
			testutil.FailErr(t, "write "+path, os.WriteFile(file, []byte(content), 0o644))
		}
		for _, file := range commitContents {
			write(file.path, file.head)
		}
		gittest.CommitAll(t, dir, "base")
		for _, file := range commitContents {
			write(file.path, file.staged)
		}
		gittest.Run(t, dir, "add", "--all")
		for _, file := range commitContents {
			write(file.path, file.disk)
		}
		gittest.Run(t, dir, "add", "--intent-to-add", "--", "marked-for-adding.txt")
	})
}

// committedFiles reads every file of a tree-ish.
func committedFiles(t *testing.T, dir, tree string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, path := range strings.Fields(gittest.Run(t, dir, "ls-tree", "-r", "--name-only", tree)) {
		files[path] = gittest.Run(t, dir, "show", tree+":"+path)
	}
	return files
}

// A commit takes each chosen file from the one place its options name, leaves
// every other file as HEAD has it, and leaves other staged work staged.
func TestCommitTakesEachChosenFileFromTheNamedPlace(t *testing.T) {
	t.Parallel()
	all := make([]string, 0, len(commitContents))
	selections := map[string][]string{"no paths": nil}
	for _, file := range commitContents {
		all = append(all, file.path)
		selections[file.path] = []string{file.path}
	}
	selections["all but the unknown files"] = slices.DeleteFunc(slices.Clone(all), func(path string) bool {
		return path == "untracked.txt" || path == "marked-for-adding.txt"
	})
	for name, paths := range selections {
		for _, opts := range []GitCommitOpts{{}, {Amend: true}, {StagedOnly: true}, {StagedOnly: true, Amend: true}} {
			opts.Message, opts.Paths = "chosen", paths
			label := name
			if opts.StagedOnly {
				label += ", staged only"
			}
			if opts.Amend {
				label += ", amend"
			}
			t.Run(label, func(t *testing.T) {
				t.Parallel()
				checkCommitContent(t, opts)
			})
		}
	}
}

func checkCommitContent(t *testing.T, opts GitCommitOpts) {
	t.Helper()
	dir := commitContentFixture(t)
	index := gittest.Run(t, dir, "ls-files", "--stage")
	head := committedFiles(t, dir, "HEAD")
	want := map[string]string{}
	unknown := false
	for _, file := range commitContents {
		chosen := slices.Contains(opts.Paths, file.path)
		content := file.head
		switch {
		case !chosen && len(opts.Paths) > 0:
		case opts.StagedOnly:
			content = file.staged
			unknown = unknown || chosen && file.head == absent && file.staged == absent
		case chosen && file.head != absent && file.staged == absent:
			content = absent
		case chosen || !opts.Amend:
			content = file.disk
		}
		if content != absent {
			want[file.path] = content
		}
	}
	before := gittest.Run(t, dir, "rev-parse", "HEAD")
	_, err := NewManager().Commit(t.Context(), dir, opts)
	if unknown || !opts.Amend && maps.Equal(want, head) {
		if err == nil || gittest.Run(t, dir, "rev-parse", "HEAD") != before {
			t.Fatalf("a commit without a change to take: %v", err)
		}
		if got := gittest.Run(t, dir, "ls-files", "--stage"); got != index {
			t.Fatalf("a refused commit changed the index:\n%s\nwant\n%s", got, index)
		}
		return
	}
	testutil.FailErr(t, "commit", err)
	if got := committedFiles(t, dir, "HEAD"); !maps.Equal(got, want) {
		t.Fatalf("committed %q, want %q", got, want)
	}
	if opts.StagedOnly {
		if got := gittest.Run(t, dir, "ls-files", "--stage"); got != index {
			t.Fatalf("committing staged work changed the index:\n%s\nwant\n%s", got, index)
		}
		return
	}
	for _, file := range commitContents {
		if slices.Contains(opts.Paths, file.path) {
			if got := gittest.Run(t, dir, "diff", "--cached", "--name-only", "--", file.path); got != "" {
				t.Fatalf("%s is still staged after its commit", file.path)
			}
		} else if len(opts.Paths) > 0 && file.staged != file.head {
			if got := gittest.Run(t, dir, "diff", "--cached", "--name-only", "--", file.path); got == "" {
				t.Fatalf("%s is no longer staged after another file's commit", file.path)
			}
		}
	}
}
