package git

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if !errors.As(err, &refused) || refused.Reason != "repository_changed_during_review" {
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
