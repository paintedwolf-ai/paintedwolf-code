package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceblob"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestRestoreReviewBoundsCombinedText(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gittest.Init(t, dir)
	body := strings.Repeat("x", sourceblob.MaxRevisionContentBytes/2+1)
	for _, path := range []string{"a.txt", "b.txt"} {
		testutil.FailErr(t, "seed committed file", os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644))
	}
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-m", "Seed files")
	for _, path := range []string{"a.txt", "b.txt"} {
		testutil.FailErr(t, "seed current file", os.WriteFile(filepath.Join(dir, path), []byte("local"), 0o644))
	}
	declined := errors.New("review only")
	_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"."}, Review: func(_ context.Context, files []RestoreFile) error {
		if len(files) != 2 {
			t.Fatalf("review omitted a file: %d", len(files))
		}
		retained, omitted := 0, 0
		for _, file := range files {
			retained += len(file.Before.Bytes) + len(file.After.Bytes)
			if len(file.After.Bytes) == 0 {
				omitted++
			}
			if file.Before.Size != 5 || file.After.Size != int64(len(body)) || file.Before.SHA256 == "" || file.After.SHA256 == "" {
				t.Fatalf("review lost file identity: %s", file.Path)
			}
		}
		if retained > sourceblob.MaxRevisionContentBytes || omitted != 1 {
			t.Fatalf("unbounded review: %d retained bytes, %d omitted previews", retained, omitted)
		}
		return declined
	}})
	if !errors.Is(err, declined) {
		t.Fatalf("restore did not retain review outcome: %v", err)
	}
}

func TestRestoreReviewExpandsDirectoryAndFreezesSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "create policy folder", os.Mkdir(filepath.Join(dir, "pkg"), 0o755))
	path := filepath.Join(dir, "pkg", "AGENTS.md")
	testutil.FailErr(t, "write source instructions", os.WriteFile(path, []byte("committed\n"), 0o644))
	gittest.Run(t, dir, "add", "pkg/AGENTS.md")
	gittest.Run(t, dir, "commit", "-m", "Seed instructions")
	testutil.FailErr(t, "write pending changes", os.WriteFile(path, []byte("working\n"), 0o644))
	reviewed := false
	_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"pkg"}, Review: func(_ context.Context, files []RestoreFile) error {
		reviewed = true
		if len(files) != 1 || files[0].Path != "pkg/AGENTS.md" || string(files[0].Before.Bytes) != "working\n" || string(files[0].After.Bytes) != "committed\n" {
			t.Fatalf("restore preview = %+v", files)
		}
		current, err := os.ReadFile(path)
		testutil.FailErr(t, "read while pending", err)
		if string(current) != "working\n" {
			t.Fatal("restore wrote before review")
		}
		return nil
	}})
	testutil.FailErr(t, "restore approved source", err)
	if !reviewed {
		t.Fatal("restore bypassed review")
	}
	current, err := os.ReadFile(path)
	testutil.FailErr(t, "read restored file", err)
	if string(current) != "committed\n" {
		t.Fatalf("restored content = %q", current)
	}
}

func TestRestoreReviewShowsReplacedFolderLink(t *testing.T) {
	t.Parallel()
	for _, target := range []string{".git", "other", "missing"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gittest.Init(t, dir)
			docs := filepath.Join(dir, "docs")
			testutil.FailErr(t, "create folder", os.Mkdir(docs, 0o755))
			for _, name := range []string{"config", "guide"} {
				testutil.FailErr(t, "write committed file", os.WriteFile(filepath.Join(docs, name), []byte("committed\n"), 0o644))
			}
			gittest.Run(t, dir, "add", ".")
			gittest.Run(t, dir, "commit", "-m", "Seed docs")
			testutil.FailErr(t, "remove folder", os.RemoveAll(docs))
			behind := filepath.Join(dir, target, "config")
			if target == "other" {
				testutil.FailErr(t, "create link target", os.Mkdir(filepath.Join(dir, target), 0o755))
				testutil.FailErr(t, "write file behind link", os.WriteFile(behind, []byte("private\n"), 0o644))
			}
			want, wantErr := os.ReadFile(behind)
			if missing := target == "missing"; missing != errors.Is(wantErr, os.ErrNotExist) {
				t.Fatalf("read file behind link: %v", wantErr)
			}
			testutil.FailErr(t, "replace folder with link", os.Symlink(target, docs))

			var reviewed []RestoreFile
			_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"docs/config", "docs/guide"}, Review: func(_ context.Context, files []RestoreFile) error {
				reviewed = files
				return nil
			}})
			testutil.FailErr(t, "restore reviewed files", err)
			if len(reviewed) != 3 {
				t.Fatalf("review = %+v, want the link and both files", reviewed)
			}
			link := reviewed[0]
			if link.Path != "docs" || link.Before.Mode&os.ModeSymlink == 0 || string(link.Before.Bytes) != target || link.After.Exists {
				t.Fatalf("replaced link = %+v", link)
			}
			for i, path := range []string{"docs/config", "docs/guide"} {
				file := reviewed[i+1]
				if file.Path != path || file.Before.Exists || len(file.Before.Bytes) != 0 || string(file.After.Bytes) != "committed\n" {
					t.Fatalf("file below replaced link = %+v", file)
				}
			}
			info, err := os.Lstat(docs)
			testutil.FailErr(t, "inspect restored folder", err)
			if !info.IsDir() {
				t.Fatalf("restored folder mode = %v", info.Mode())
			}
			got, err := os.ReadFile(behind)
			if string(got) != string(want) || (err == nil) != (wantErr == nil) {
				t.Fatalf("restore changed the file behind the link: %q, %v", got, err)
			}
		})
	}
}

func TestRestoreReviewRejectsAndPreservesConcurrentEdits(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "rejected", true: "concurrent edit"}[race], func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gittest.Init(t, dir)
			path := filepath.Join(dir, "AGENTS.md")
			testutil.FailErr(t, "seed instructions", os.WriteFile(path, []byte("source\n"), 0o644))
			gittest.Run(t, dir, "add", "AGENTS.md")
			gittest.Run(t, dir, "commit", "-m", "Seed instructions")
			testutil.FailErr(t, "write changes", os.WriteFile(path, []byte("working\n"), 0o644))
			want := "working\n"
			_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"AGENTS.md"}, Review: func(context.Context, []RestoreFile) error {
				if !race {
					return errors.New("declined")
				}
				want = "human edit\n"
				return os.WriteFile(path, []byte(want), 0o644)
			}})
			if err == nil {
				t.Fatal("restore ignored rejection or stale base")
			}
			current, err := os.ReadFile(path)
			testutil.FailErr(t, "read surviving bytes", err)
			if string(current) != want {
				t.Fatalf("restored over unapproved bytes: %q", current)
			}
		})
	}
}

func TestRestoreRefusesFolderLinkMadeDuringReview(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gittest.Init(t, dir)
	docs := filepath.Join(dir, "docs")
	testutil.FailErr(t, "create folder", os.Mkdir(docs, 0o755))
	testutil.FailErr(t, "write committed file", os.WriteFile(filepath.Join(docs, "guide"), []byte("committed\n"), 0o644))
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-m", "Seed docs")
	testutil.FailErr(t, "remove folder", os.RemoveAll(docs))
	testutil.FailErr(t, "create link target", os.Mkdir(filepath.Join(dir, "other"), 0o755))

	_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"docs/guide"}, Review: func(context.Context, []RestoreFile) error {
		return os.Symlink("other", docs)
	}})
	var refused *OperationError
	if !errors.As(err, &refused) || refused.Reason != RefusedRepositoryChanged {
		t.Fatalf("restore over a link made during the review = %v", err)
	}
	target, err := os.Readlink(docs)
	testutil.FailErr(t, "read surviving link", err)
	if target != "other" {
		t.Fatalf("surviving link = %q", target)
	}
}

func TestRestoreIndexPreviewUsesStoredBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "configure checkout conversion", os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.md text eol=crlf\n"), 0o644))
	path := filepath.Join(dir, "AGENTS.md")
	testutil.FailErr(t, "write committed instructions", os.WriteFile(path, []byte("committed\n"), 0o644))
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-m", "Seed instructions")
	testutil.FailErr(t, "write staged instructions", os.WriteFile(path, []byte("staged\r\n"), 0o644))
	gittest.Run(t, dir, "add", "AGENTS.md")
	reviewed := false
	_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"AGENTS.md"}, Staged: true, Review: func(_ context.Context, files []RestoreFile) error {
		reviewed = true
		if len(files) != 1 || !files[0].IndexOnly || string(files[0].Before.Bytes) != "staged\n" || string(files[0].After.Bytes) != "committed\n" {
			t.Fatalf("index preview used checkout bytes: %+v", files)
		}
		return nil
	}})
	testutil.FailErr(t, "restore reviewed index", err)
	current, err := os.ReadFile(path)
	testutil.FailErr(t, "read untouched worktree", err)
	if !reviewed || string(current) != "staged\r\n" {
		t.Fatal("index restore changed worktree instructions or skipped review")
	}
}

// The review shows exactly what the approved restore then leaves at each path,
// wherever Git finds the attributes that convert it.
func TestRestoreReviewShowsWhatTheRestoreWrites(t *testing.T) {
	t.Parallel()
	const converts = "*.txt text eol=crlf\n*.id ident\n*.wide text working-tree-encoding=UTF-16LE\n"
	for name, tc := range map[string]struct {
		// stored and onDisk are attributes files, committed and then on disk.
		stored, onDisk map[string]string
		config         []string
	}{
		"no attributes":               {},
		"on disk":                     {stored: map[string]string{".gitattributes": converts}, onDisk: map[string]string{".gitattributes": converts}},
		"only stored":                 {stored: map[string]string{".gitattributes": converts}},
		"changed on disk":             {stored: map[string]string{".gitattributes": converts}, onDisk: map[string]string{".gitattributes": "*.txt -text\n"}},
		"only on disk":                {onDisk: map[string]string{"sub/.gitattributes": converts}},
		"stored above, on disk below": {stored: map[string]string{".gitattributes": converts}, onDisk: map[string]string{"sub/.gitattributes": "*.txt -text\n"}},
		"converted by setting":        {config: []string{"core.autocrlf", "true"}},
		"links as files":              {config: []string{"core.symlinks", "false"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gittest.Init(t, dir)
			put := func(name, text string, mode os.FileMode) {
				path := filepath.Join(dir, name)
				testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Dir(path), 0o755))
				testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(text), mode))
			}
			var names []string
			for _, folder := range []string{"", "sub"} {
				for _, file := range []string{"a.txt", "b.id", "c.wide", "run.sh"} {
					names = append(names, filepath.Join(folder, file))
					put(names[len(names)-1], "one\n$Id$\n", map[bool]os.FileMode{true: 0o755, false: 0o644}[file == "run.sh"])
				}
				names = append(names, filepath.Join(folder, "link.txt"))
				testutil.FailErr(t, "link", os.Symlink("a.txt", filepath.Join(dir, names[len(names)-1])))
			}
			gittest.Run(t, dir, "add", ".")
			for file, text := range tc.stored {
				put(file, text, 0o644)
				gittest.Run(t, dir, "add", file)
			}
			gittest.Run(t, dir, "commit", "-m", "Seed files")
			for file := range tc.stored {
				testutil.FailErr(t, "remove the attributes", os.Remove(filepath.Join(dir, file)))
			}
			for file, text := range tc.onDisk {
				put(file, text, 0o644)
			}
			if tc.config != nil {
				gittest.Run(t, dir, append([]string{"config"}, tc.config...)...)
			}
			for _, file := range names {
				testutil.FailErr(t, "remove "+file, os.Remove(filepath.Join(dir, file)))
			}
			shown := map[string]RestoreContent{}
			_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: names, Review: func(_ context.Context, files []RestoreFile) error {
				for _, file := range files {
					shown[file.Path] = file.After
				}
				return nil
			}})
			testutil.FailErr(t, "restore", err)
			for _, file := range names {
				written, err := readRestoreContent(filepath.Join(dir, file))
				testutil.FailErr(t, "read "+file, err)
				if got := shown[file]; !got.Exists || got.Mode != written.Mode || got.Size != written.Size || got.SHA256 != written.SHA256 || string(got.Bytes) != string(written.Bytes) {
					t.Errorf("%s: shown %v %q, written %v %q", file, got.Mode, got.Bytes, written.Mode, written.Bytes)
				}
			}
		})
	}
}

// Permission bits beyond the executable bit follow the umask, so a file Git
// rewrites with 0664 instead of 0644 is not a change.
func TestRestoreContentRecordsGitModes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, perm := range map[string]os.FileMode{"plain": 0o664, "script": 0o775} {
		path := filepath.Join(dir, name)
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(name), 0o600))
		testutil.FailErr(t, "chmod "+name, os.Chmod(path, perm))
	}
	testutil.FailErr(t, "link", os.Symlink("plain", filepath.Join(dir, "link")))
	for name, want := range map[string]os.FileMode{"plain": 0o644, "script": 0o755, "link": os.ModeSymlink | 0o777} {
		content, err := readRestoreContent(filepath.Join(dir, name))
		testutil.FailErr(t, "read "+name, err)
		if content.Mode != want {
			t.Errorf("%s mode = %v, want %v", name, content.Mode, want)
		}
	}
}

func TestRestoreFolderRefusalsAndValidation(t *testing.T) {
	t.Parallel()

	seedFileReplacedByFolder := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		gittest.Init(t, dir)
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "place"), []byte("a file\n"), 0o644))
		gittest.Run(t, dir, "add", "place")
		gittest.Run(t, dir, "commit", "-m", "with file")
		gittest.Run(t, dir, "tag", "old")
		testutil.FailErr(t, "remove file", os.Remove(filepath.Join(dir, "place")))
		return dir
	}

	t.Run("checkFolders counts tracked and untracked files together", func(t *testing.T) {
		t.Parallel()
		dir := seedFileReplacedByFolder(t)
		testutil.FailErr(t, "mkdir place", os.MkdirAll(filepath.Join(dir, "place"), 0o755))
		// Stage more than DefaultGitRestoreMaxPaths tracked files inside place so checkFolders triggers.
		tracked := DefaultGitRestoreMaxPaths + 1
		for i := range tracked {
			name := filepath.Join(dir, "place", fmt.Sprintf("tracked-%02d.txt", i))
			testutil.FailErr(t, "write tracked", os.WriteFile(name, []byte("tracked\n"), 0o644))
		}
		gittest.Run(t, dir, "rm", "-q", "--cached", "place")
		gittest.Run(t, dir, "add", "place")
		// Add untracked and ignored files that Git would also delete.
		testutil.FailErr(t, "mkdir git info", os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o755))
		testutil.FailErr(t, "exclude", os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("ignored-*.txt\n"), 0o644))
		extra := 4
		for i := range 2 {
			testutil.FailErr(t, "write untracked", os.WriteFile(filepath.Join(dir, "place", fmt.Sprintf("untracked-%d.txt", i)), []byte("u\n"), 0o644))
			testutil.FailErr(t, "write ignored", os.WriteFile(filepath.Join(dir, "place", fmt.Sprintf("ignored-%d.txt", i)), []byte("i\n"), 0o644))
		}

		_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{
			Source:   "old",
			Worktree: true,
			Paths:    []string{"place"},
		})
		var opErr *OperationError
		if !errors.As(err, &opErr) || opErr.Reason != RefusedFolderHoldsManyFiles {
			t.Fatalf("err = %v, want RefusedFolderHoldsManyFiles", err)
		}
		if want := tracked + extra; opErr.Files != want {
			t.Fatalf("Files = %d, want %d (tracked=%d + extra=%d)", opErr.Files, want, tracked, extra)
		}
	})

	t.Run("folder_holds_repository distinguishes directory, linked worktree, and plain file", func(t *testing.T) {
		t.Parallel()
		origin := t.TempDir()
		gittest.Init(t, origin)
		testutil.FailErr(t, "seed origin", os.WriteFile(filepath.Join(origin, "seed.txt"), []byte("seed\n"), 0o644))
		gittest.Run(t, origin, "add", "seed.txt")
		gittest.Run(t, origin, "commit", "-m", "seed")

		for _, tc := range []struct {
			name  string
			kind  NestedGitKind
			setup func(t *testing.T, dir string)
		}{
			{
				name: "directory",
				kind: NestedGitDirectory,
				setup: func(t *testing.T, dir string) {
					gittest.Run(t, dir, "init", "-q", "place/inner")
				},
			},
			{
				name: "linked worktree",
				kind: NestedGitLink,
				setup: func(t *testing.T, dir string) {
					gittest.Run(t, origin, "worktree", "add", "-q", "--detach", filepath.Join(dir, "place", "inner"))
				},
			},
			{
				name: "plain file",
				kind: NestedGitEntry,
				setup: func(t *testing.T, dir string) {
					inner := filepath.Join(dir, "place", "inner")
					testutil.FailErr(t, "mkdir inner", os.MkdirAll(inner, 0o755))
					testutil.FailErr(t, "write plain .git", os.WriteFile(filepath.Join(inner, ".git"), []byte("plain text\n"), 0o644))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := seedFileReplacedByFolder(t)
				tc.setup(t, dir)
				_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: []string{"place"}})
				var opErr *OperationError
				if !errors.As(err, &opErr) || opErr.Reason != RefusedFolderHoldsRepository {
					t.Fatalf("err = %v, want RefusedFolderHoldsRepository", err)
				}
				if opErr.NestedKind != tc.kind {
					t.Fatalf("NestedKind = %q, want %q", opErr.NestedKind, tc.kind)
				}
				data := opErr.Data()
				if gotLink, _ := data["git_nested_repository_is_link"].(bool); gotLink != (tc.kind == NestedGitLink) {
					t.Fatalf("Data[git_nested_repository_is_link] = %v, want %v", data["git_nested_repository_is_link"], tc.kind == NestedGitLink)
				}
				if gotEntry, _ := data["git_nested_repository_is_entry"].(bool); gotEntry != (tc.kind == NestedGitEntry) {
					t.Fatalf("Data[git_nested_repository_is_entry] = %v, want %v", data["git_nested_repository_is_entry"], tc.kind == NestedGitEntry)
				}
			})
		}
	})

	t.Run("validateFolders returns repository_changed when empty folder vanishes between review and effect", func(t *testing.T) {
		t.Parallel()
		dir := seedFileReplacedByFolder(t)
		emptyDir := filepath.Join(dir, "place")
		testutil.FailErr(t, "mkdir empty place", os.Mkdir(emptyDir, 0o755))

		_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{
			Paths: []string{"place"},
			Review: func(_ context.Context, _ []RestoreFile) error {
				return os.Remove(emptyDir)
			},
		})
		var opErr *OperationError
		if !errors.As(err, &opErr) || opErr.Reason != RefusedRepositoryChanged {
			t.Fatalf("err = %v, want RefusedRepositoryChanged", err)
		}
		if !slices.Equal(opErr.Paths, []string{"place"}) {
			t.Fatalf("Paths = %v, want [place]", opErr.Paths)
		}
	})
}
