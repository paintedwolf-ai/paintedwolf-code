//go:build unix

package declindex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

type countingTestExtractor struct {
	inner testVersionedExtractor
	calls atomic.Int64
}

func (e *countingTestExtractor) ParserVersion() string { return e.inner.ParserVersion() }

func (e *countingTestExtractor) ExtractDeclarations(ctx context.Context, path string, content []byte) DeclarationExtraction {
	e.calls.Add(1)
	return e.inner.ExtractDeclarations(ctx, path, content)
}

func TestFormatRevisionKeyDistinguishesRenamedInodeWithSameStamp(t *testing.T) {
	rootDir := t.TempDir()
	target := filepath.Join(rootDir, "same.go")
	testutil.FailErr(t, "write original", os.WriteFile(target, []byte("DECL function BBBB\n"), 0o644))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat original", err)

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	origAnchored, err := lstatInRoot(osRoot, opener, "same.go")
	testutil.FailErr(t, "anchored lstat original", err)

	tmp := filepath.Join(rootDir, ".tmp_same")
	testutil.FailErr(t, "write tmp", os.WriteFile(tmp, []byte("DECL function CCCC\n"), 0o644))
	testutil.FailErr(t, "chtimes tmp", os.Chtimes(tmp, origInfo.ModTime(), origInfo.ModTime()))
	testutil.FailErr(t, "rename tmp over target", os.Rename(tmp, target))

	renamedInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat renamed", err)
	renamedAnchored, err := lstatInRoot(osRoot, opener, "same.go")
	testutil.FailErr(t, "anchored lstat renamed", err)

	sameStamp := FileStamp{
		Modified: origInfo.ModTime().UnixNano(),
		Changed:  origInfo.ModTime().UnixNano() + 4_500_000,
	}

	origKey := FormatRevisionKey(origInfo, sameStamp)
	origAnchoredKey := FormatRevisionKey(origAnchored, sameStamp)
	if origKey != origAnchoredKey {
		t.Fatalf("anchored FormatRevisionKey = %q, want %q", origAnchoredKey, origKey)
	}

	renamedKey := FormatRevisionKey(renamedInfo, sameStamp)
	renamedAnchoredKey := FormatRevisionKey(renamedAnchored, sameStamp)
	if renamedKey != renamedAnchoredKey {
		t.Fatalf("anchored renamed FormatRevisionKey = %q, want %q", renamedAnchoredKey, renamedKey)
	}

	if origKey == renamedKey {
		t.Fatalf("FormatRevisionKey collided across atomic rename with identical size/mtime/ctime/mode: %q", origKey)
	}

	prefix := CatalogMetaPrefix(origInfo.Size(), origInfo.ModTime())
	if !strings.HasPrefix(origKey, prefix) || !strings.HasPrefix(renamedKey, prefix) {
		t.Fatalf("FormatRevisionKey lost CatalogMetaPrefix %q: orig=%q renamed=%q", prefix, origKey, renamedKey)
	}
}

func TestInPlaceSameTickOverwriteExcludedWithoutClockProgress(t *testing.T) {
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	target := filepath.Join(rootDir, "same.go")
	settled := filepath.Join(rootDir, "settled.go")
	testutil.FailErr(t, "write same.go", os.WriteFile(target, []byte("DECL function AAAA\n"), 0o644))
	testutil.FailErr(t, "write settled.go", os.WriteFile(settled, []byte("DECL function SettledSym\n"), 0o644))

	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat same.go", err)
	settledInfo, err := os.Lstat(settled)
	testutil.FailErr(t, "lstat settled.go", err)

	// Pin same.go's stamp at/ahead of scan time (guaranteed racily clean even
	// under heavy CI load) and settled.go's stamp well in the past (settled,
	// outside the coarse clock grain) so the test has zero wall-clock dependence.
	sameTickNS := time.Now().Add(time.Hour).UnixNano()
	settledNS := time.Now().Add(-time.Hour).UnixNano()
	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
		StampOf: func(info os.FileInfo) FileStamp {
			if sameRootFile(info, settledInfo) {
				return FileStamp{Modified: settledNS, Changed: settledNS}
			}
			return FileStamp{Modified: sameTickNS, Changed: sameTickNS}
		},
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	ext := &countingTestExtractor{inner: testVersionedExtractor{version: "v1"}}
	ctx := context.Background()
	query := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  rootDir,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: ext,
	}

	// 1. Initial scan populates both files.
	r1, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "initial enumerate", err)
	if r1.FilesScanned != 2 || len(r1.Rows) != 2 {
		t.Fatalf("initial enumerate = scanned=%d rows=%+v, want 2 scanned and 2 rows", r1.FilesScanned, r1.Rows)
	}

	// 2. Unchanged racily-clean and settled files both reuse cached declarations
	// without re-parsing (FilesScanned == 0, extractor call count unchanged).
	callsBefore := ext.calls.Load()
	r2, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "unchanged enumerate", err)
	if r2.FilesScanned != 0 || r2.FilesReused != 2 || ext.calls.Load() != callsBefore {
		t.Fatalf("unchanged enumerate = scanned=%d reused=%d callsDelta=%d, want 0/2/0",
			r2.FilesScanned, r2.FilesReused, ext.calls.Load()-callsBefore)
	}

	// Verify settled.go is non-racily-clean while same.go is racily clean.
	store, err := mgr.StoreFor("k1", "p1", "r1", rootDir)
	testutil.FailErr(t, "StoreFor", err)
	db, _, releaseDB, err := store.acquireDB(ctx, "v1")
	testutil.FailErr(t, "acquireDB", err)
	files, _, err := loadFiles(ctx, db)
	releaseDB()
	testutil.FailErr(t, "loadFiles", err)
	if !isRacilyClean(files["same.go"]) {
		t.Fatalf("expected same.go to be racily clean, rec=%+v", files["same.go"])
	}
	if isRacilyClean(files["settled.go"]) {
		t.Fatalf("expected settled.go to be non-racily-clean, rec=%+v", files["settled.go"])
	}

	// 3. In-place same-size overwrite of same.go preserving device, inode, mode,
	// size, mtime, and ctime tick (Host.StampOf returns identical nowNS).
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0o644)
	testutil.FailErr(t, "open same.go in-place", err)
	_, err = f.Write([]byte("DECL function BBBB\n"))
	testutil.FailErr(t, "write BBBB in-place", err)
	testutil.FailErr(t, "close same.go", f.Close())
	testutil.FailErr(t, "restore mtime", os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()))

	afterInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat after in-place write", err)
	if !os.SameFile(origInfo, afterInfo) {
		t.Fatal("in-place overwrite unexpectedly changed inode")
	}

	// Stale AAAA must be excluded and BBBB returned; settled.go must remain reused.
	r3, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "enumerate after in-place same-tick overwrite", err)
	if r3.FilesScanned != 1 || r3.FilesReused != 1 {
		t.Fatalf("after in-place overwrite = scanned=%d reused=%d, want 1/1", r3.FilesScanned, r3.FilesReused)
	}
	var names []string
	for _, row := range r3.Rows {
		names = append(names, row.Name)
	}
	if len(names) != 2 || names[0] != "BBBB" || names[1] != "SettledSym" {
		t.Fatalf("after in-place overwrite rows = %v, want [BBBB SettledSym]", names)
	}
}
