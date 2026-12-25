//go:build !windows

package repochange

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestReferenceStateComesFromOrdinaryFilesOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "HEAD")
	testutil.FailErr(t, "write HEAD", os.WriteFile(path, []byte("ref: refs/heads/main\n"), 0o600))
	surfaces := refSurfaces{gitDir: dir, commonDir: dir}
	gittest.RequireOrdinaryFile(t, path, 0, func() string {
		state, err := surfaces.read(path, openRefFile)
		if err == nil && state.own.exists {
			return "present"
		}
		return ""
	})
}

func TestReferenceReadDistinguishesDirectoryFromNonRegularFile(t *testing.T) {
	dir := t.TempDir()
	heads := filepath.Join(dir, "refs", "heads")
	testutil.FailErr(t, "make refs/heads", os.MkdirAll(heads, 0o700))
	surfaces := refSurfaces{gitDir: dir, commonDir: dir}

	folderRef := filepath.Join(heads, "topic")
	testutil.FailErr(t, "make ref directory", os.Mkdir(folderRef, 0o700))
	_, err := surfaces.read(folderRef, openRefFile)
	if !errors.Is(err, syscall.EISDIR) || !errors.Is(err, gitrepo.ErrNotAFile) {
		t.Fatalf("directory read error = %v, want both syscall.EISDIR and gitrepo.ErrNotAFile", err)
	}
	if !absent(err) {
		t.Fatalf("absent(%v) = false, want true for directory", err)
	}

	files := refFiles{
		surfaces: surfaces, openFile: openRefFile, readDir: os.ReadDir,
		states: map[string]refFileState{}, unread: map[string]struct{}{},
		listed: map[string]struct{}{}, unlisted: map[string]struct{}{},
	}
	if kind := files.changed(folderRef); kind != 0 {
		t.Fatalf("changed(directory) = %v, want 0", kind)
	}
	if !files.isUnlisted(folderRef) {
		t.Fatalf("directory ref path was not marked unlisted")
	}

	pipeRef := filepath.Join(heads, "pipe")
	testutil.FailErr(t, "make fifo", syscall.Mkfifo(pipeRef, 0o600))
	_, err = surfaces.read(pipeRef, openRefFile)
	if !errors.Is(err, gitrepo.ErrNotAFile) || errors.Is(err, syscall.EISDIR) {
		t.Fatalf("fifo read error = %v, want gitrepo.ErrNotAFile without syscall.EISDIR", err)
	}
	if absent(err) {
		t.Fatalf("absent(%v) = true, want false for fifo", err)
	}
	if kind := files.changed(pipeRef); kind != 0 {
		t.Fatalf("changed(fifo) = %v, want 0", kind)
	}
	if _, unread := files.unread[pipeRef]; !unread {
		t.Fatalf("fifo ref path was not recorded as unread")
	}

	devRef := filepath.Join(heads, "devnull")
	testutil.FailErr(t, "link devnull", os.Symlink(os.DevNull, devRef))
	_, err = surfaces.read(devRef, openRefFile)
	if !errors.Is(err, gitrepo.ErrNotAFile) || errors.Is(err, syscall.EISDIR) || absent(err) {
		t.Fatalf("device read error = %v, want non-absent gitrepo.ErrNotAFile", err)
	}
}

func TestReferenceReadHashesOversizedFileBySizeAndTime(t *testing.T) {
	dir := t.TempDir()
	index := filepath.Join(dir, "index")
	f, err := os.Create(index)
	testutil.FailErr(t, "create index", err)
	testutil.FailErr(t, "close index", f.Close())
	testutil.FailErr(t, "truncate oversized index", os.Truncate(index, maxHashedRefFile+1))

	surfaces := refSurfaces{gitDir: dir, commonDir: dir}
	first, err := surfaces.read(index, openRefFile)
	testutil.FailErr(t, "read oversized index", err)
	info, err := os.Stat(index)
	testutil.FailErr(t, "stat oversized index", err)
	if !first.own.exists || first.own != digestSizeAndTime(info) {
		t.Fatalf("oversized digest mismatch: got %+v, want %+v", first.own, digestSizeAndTime(info))
	}

	testutil.FailErr(t, "grow oversized index", os.Truncate(index, maxHashedRefFile+2))
	second, err := surfaces.read(index, openRefFile)
	testutil.FailErr(t, "re-read oversized index", err)
	if second.own == first.own {
		t.Fatalf("oversized index digest did not change after size change")
	}
}
