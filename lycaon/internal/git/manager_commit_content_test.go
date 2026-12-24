package git

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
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

// Chosen files cannot conclude a merge or a picked commit: its other files
// would be missing from a commit that claims them.
func TestChosenFilesDoNotConcludeAnotherChange(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"merge", "cherry-pick"} {
		for _, opts := range []GitCommitOpts{{}, {StagedOnly: true}} {
			t.Run(fmt.Sprintf("%s, staged only %t", command, opts.StagedOnly), func(t *testing.T) {
				t.Parallel()
				dir := conflictFixture(t, command)
				testutil.FailErr(t, "resolve", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("both\n"), 0o644))
				gittest.Run(t, dir, "add", "--", "shared.txt")
				before := gittest.Run(t, dir, "rev-parse", "HEAD") + gittest.Run(t, dir, "ls-files", "--stage")
				opts.Message, opts.Paths = "chosen", []string{"shared.txt"}
				_, err := NewManager().Commit(t.Context(), dir, opts)
				var refused *OperationError
				if !errors.As(err, &refused) {
					t.Fatalf("commit one file of an open %s = %v, want a refusal", command, err)
				}
				if after := gittest.Run(t, dir, "rev-parse", "HEAD") + gittest.Run(t, dir, "ls-files", "--stage"); after != before {
					t.Fatalf("the refused commit changed the repository:\n%s\nwant\n%s", after, before)
				}
				opts.Paths = nil
				_, err = NewManager().Commit(t.Context(), dir, opts)
				testutil.FailErr(t, "conclude with every file", err)
				if got := committedFiles(t, dir, "HEAD"); got["theirs.txt"] != "theirs\n" || got["shared.txt"] != "both\n" {
					t.Fatalf("concluded with %q", got)
				}
			})
		}
	}
}

// conflictFixture stops command on a conflict in shared.txt; theirs.txt came
// along without one.
func conflictFixture(t *testing.T, command string) string {
	t.Helper()
	dir := CloneFixtureRepo(t, "commit-conflict", func(dir string) {
		gittest.Init(t, dir)
		commit := func(message string, files map[string]string) {
			for path, content := range files {
				testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644))
			}
			gittest.CommitAll(t, dir, message)
		}
		commit("base", map[string]string{"shared.txt": "base\n"})
		gittest.Run(t, dir, "branch", "-M", "main")
		gittest.Run(t, dir, "checkout", "-b", "theirs")
		commit("theirs", map[string]string{"shared.txt": "theirs\n", "theirs.txt": "theirs\n"})
		gittest.Run(t, dir, "checkout", "main")
		commit("ours", map[string]string{"shared.txt": "ours\n"})
	})
	out, code, err := gitexec.Run(t.Context(), dir, []string{command, "theirs"}, hermeticOpts(0))
	if err != nil || code == 0 {
		t.Fatalf("%s did not conflict: %v: %s", command, err, out)
	}
	return dir
}
