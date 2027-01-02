package toolhost

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

type folderEntry struct {
	mode    fs.FileMode
	content string
}

func (w *workerFolder) capture() {
	w.t.Helper()
	handled, err := workspace.PublishBranchCheckpoint(w.t.Context(), w.state, w.root)
	testutil.FailErr(w.t, "capture folder", err)
	if handled == "" {
		w.t.Fatal("the folder has no view to capture through")
	}
}

// snapshot lists the folder's files and links outside .git.
func (w *workerFolder) snapshot() map[string]folderEntry {
	w.t.Helper()
	out := map[string]folderEntry{}
	testutil.FailErr(w.t, "walk folder", filepath.WalkDir(w.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if err == nil && d.Name() == ".git" {
				return fs.SkipDir
			}
			return err
		}
		if d.Name() == ".git" {
			return nil
		}
		rel, err := filepath.Rel(w.root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			out[filepath.ToSlash(rel)] = folderEntry{mode: fs.ModeSymlink, content: target}
			return err
		}
		raw, err := os.ReadFile(path)
		out[filepath.ToSlash(rel)] = folderEntry{mode: info.Mode().Perm(), content: string(raw)}
		return err
	}))
	return out
}

// captured rebuilds the folder's content from its newest checkpoint and the source it started from.
func (w *workerFolder) captured() map[string]folderEntry {
	w.t.Helper()
	dir, id, err := workspace.ReadBranchCheckpoint(w.root)
	if err != nil || id == "" {
		w.t.Fatalf("no checkpoint: %v", err)
	}
	store, err := checkpoint.NewStore(dir)
	testutil.FailErr(w.t, "open checkpoint store", err)
	manifest, err := store.LoadManifest(id)
	testutil.FailErr(w.t, "load checkpoint", err)
	out := maps.Clone(w.source)
	for _, entry := range manifest.Entries {
		if entry.Path.Rel == ".git" || strings.HasPrefix(entry.Path.Rel, ".git/") {
			continue
		}
		if entry.Deleted || entry.Kind != layeredfs.EntryDirectory || entry.DirectoryReplaced {
			maps.DeleteFunc(out, func(rel string, _ folderEntry) bool {
				return rel == entry.Path.Rel || strings.HasPrefix(rel, entry.Path.Rel+"/")
			})
		}
	}
	for _, entry := range manifest.Entries {
		if entry.Deleted {
			continue
		}
		switch entry.Kind {
		case layeredfs.EntrySymlink:
			out[entry.Path.Rel] = folderEntry{mode: fs.ModeSymlink, content: entry.Final.LinkTarget}
		case layeredfs.EntryRegular:
			raw, err := store.ReadBlob(entry.Final.SHA256)
			testutil.FailErr(w.t, "read captured "+entry.Path.Rel, err)
			out[entry.Path.Rel] = folderEntry{mode: entry.Final.Mode.Perm(), content: string(raw)}
		default:
			delete(out, entry.Path.Rel)
		}
	}
	return out
}

// committed reads the files of HEAD in one archive pass.
func (w *workerFolder) committed() map[string]folderEntry {
	w.t.Helper()
	var buf bytes.Buffer
	stderr, exitCode, err := gitexec.RunTo(w.t.Context(), w.root, []string{"archive", "--format=tar", "HEAD"}, gitexec.Opts{}, &buf)
	if err != nil || exitCode != 0 {
		w.t.Fatalf("git archive HEAD: exit=%d err=%v stderr=%s", exitCode, err, string(stderr))
	}
	out := map[string]folderEntry{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		testutil.FailErr(w.t, "read archive header", err)
		switch hdr.Typeflag {
		case tar.TypeSymlink:
			out[hdr.Name] = folderEntry{mode: fs.ModeSymlink, content: hdr.Linkname}
		case tar.TypeReg:
			body, err := io.ReadAll(tr)
			testutil.FailErr(w.t, "read archive entry "+hdr.Name, err)
			mode := fs.FileMode(0o644)
			if hdr.Mode&0o100 != 0 {
				mode = 0o755
			}
			out[hdr.Name] = folderEntry{mode: mode, content: string(body)}
		}
	}
	return out
}

func requireSameFolder(t *testing.T, what string, got, want map[string]folderEntry) {
	t.Helper()
	names := slices.Collect(maps.Keys(want))
	for name := range got {
		if _, ok := want[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var wrong []string
	for _, name := range names {
		if g, w := got[name], want[name]; g != w {
			wrong = append(wrong, fmt.Sprintf("%s: %v %q, want %v %q", name, g.mode, g.content, w.mode, w.content))
		}
	}
	if len(wrong) > 0 {
		t.Fatalf("%s: %d differences\n%s", what, len(wrong), strings.Join(wrong[:min(len(wrong), 12)], "\n"))
	}
}

func TestGitStatusKeepsWhatTheWorkerWroteAfterACapture(t *testing.T) {
	w := newWorkerFolder(t, false)
	w.run(`printf 'first\n' > main.go; printf 'temporary\n' > gone.txt`)
	w.capture()
	w.run(`printf 'second\n' > main.go; rm gone.txt`)
	if got := w.run(`git status --porcelain; cat main.go`); got != " M main.go\nsecond\n" {
		t.Fatalf("after git status the worker reads %q", got)
	}
}

// folderEdits are the ways a worker leaves a path changed. Programs it starts write the folder directly.
var folderEdits = map[string]func(path string) error{
	"write": func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		return os.WriteFile(path, fmt.Appendf(nil, "written %d\n", time.Now().UnixNano()), 0o644)
	},
	"same size and mtime": func(path string) error {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return ignoreAbsent(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		raw[0]++
		if err := os.WriteFile(path, raw, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chtimes(path, info.ModTime(), info.ModTime())
	},
	"delete": os.RemoveAll,
	"rename": func(path string) error {
		if err := os.RemoveAll(path + ".moved"); err != nil {
			return err
		}
		return ignoreAbsent(os.Rename(path, path+".moved"))
	},
	"to directory": func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(path, "inner"), []byte("inner\n"), 0o644)
	},
	"to link": func(path string) error {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		return os.Symlink("elsewhere", path)
	},
	"mode": func(path string) error {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return ignoreAbsent(err)
		}
		return os.Chmod(path, info.Mode().Perm()^0o111)
	},
}

func ignoreAbsent(err error) error {
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func TestWorkerFolderConcurrentCaptureAndGitReads(t *testing.T) {
	for _, kind := range []string{"materialized", "mounted"} {
		t.Run(kind, func(t *testing.T) {
			w := newWorkerFolder(t, kind == "mounted")
			target := filepath.Join(w.root, "main.go")
			testutil.FailErr(t, "write file before concurrent capture", folderEdits["write"](target))
			w.capture()
			testutil.FailErr(t, "rewrite file keeping size and mtime", folderEdits["same size and mtime"](target))
			want := w.snapshot()

			var wg sync.WaitGroup
			captureErrs := make(chan error, 2)
			for range 2 {
				wg.Go(func() {
					handled, err := workspace.PublishBranchCheckpoint(t.Context(), w.state, w.root)
					if err != nil {
						captureErrs <- err
						return
					}
					if handled == "" {
						captureErrs <- fmt.Errorf("branch %s had no view to capture through", w.root)
					}
				})
			}
			w.run("git status --porcelain")
			w.run("git diff --stat")
			wg.Wait()
			close(captureErrs)
			for err := range captureErrs {
				testutil.FailErr(t, "concurrent capture", err)
			}

			requireSameFolder(t, "folder after concurrent capture and git reads", w.snapshot(), want)
			requireSameFolder(t, "captured after concurrent capture and git reads", w.captured(), want)
		})
	}
}
