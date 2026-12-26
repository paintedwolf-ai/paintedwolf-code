package declindex

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Atomic rename replacement with identical size and preserved timestamps must
// still produce a distinct FormatRevisionKey via device and inode identity.
func TestFormatRevisionKeyDistinguishesSameSizeSameMtimeReplacement(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.go")
	testutil.FailErr(t, "write original", os.WriteFile(target, []byte("package AAAA\n"), 0o600))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat original", err)

	// Keep the original inode alive in another link so the replacement cannot
	// reuse the same inode number.
	keep := filepath.Join(dir, "keep.go")
	testutil.FailErr(t, "hardlink original", os.Link(target, keep))

	repl := filepath.Join(dir, "repl.go")
	testutil.FailErr(t, "write replacement", os.WriteFile(repl, []byte("package BBBB\n"), 0o600))
	testutil.FailErr(t, "preserve mtime", os.Chtimes(repl, origInfo.ModTime(), origInfo.ModTime()))
	testutil.FailErr(t, "rename replacement", os.Rename(repl, target))

	newInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat replacement", err)

	// Pass the exact same FileStamp (simulating a same-tick ctime collision) so
	// only dev:ino distinguishes the two files.
	sameStamp := FileStamp{Modified: origInfo.ModTime().UnixNano(), Changed: origInfo.ModTime().UnixNano()}
	origKey := FormatRevisionKey(origInfo, sameStamp)
	newKey := FormatRevisionKey(newInfo, sameStamp)
	if origKey == newKey {
		t.Fatalf("FormatRevisionKey collided across rename replacement: both %q", origKey)
	}
}

// If a file is overwritten in place with identical size and timestamps between
// scanOneFile and recheckFileBeforePublish, the bounded content digest check
// rejects publication as concurrent_modification instead of storing stale rows.
func TestRecheckFileBeforePublishRejectsSameMetadataContentEdit(t *testing.T) {
	rootDir := t.TempDir()
	target := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "write original", os.WriteFile(target, []byte("DECL function AlphaOne\n"), 0o600))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat original", err)

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "open root", err)
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	// Use a fixed stamp callback so metadata checks alone cannot detect a
	// same-size, same-tick in-place overwrite.
	fixedStamp := func(info os.FileInfo) FileStamp {
		return FileStamp{Modified: origInfo.ModTime().UnixNano(), Changed: origInfo.ModTime().UnixNano()}
	}
	u := scanOneFile(context.Background(), osRoot, opener, DiscoveredFile{Path: "a.go"}, stubWatchExtractor{}, fixedStamp, 1, maxDeclarationFileBytes)
	if u.state != DeclarationStateComplete && u.state != DeclarationStateEmpty {
		t.Fatalf("scanOneFile state = %q err=%q", u.state, u.errorMsg)
	}

	// Overwrite in place with the exact same byte length and preserved mtime.
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	testutil.FailErr(t, "open in-place", err)
	_, err = f.WriteString("DECL function BravoTwo\n")
	closeErr := f.Close()
	testutil.FailErr(t, "write in-place", err)
	testutil.FailErr(t, "close in-place", closeErr)
	testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()))

	reason, recErr := recheckFileBeforePublish(osRoot, opener, u, fixedStamp)
	if reason != ReasonConcurrentModification || recErr == nil {
		t.Fatalf("recheckFileBeforePublish = (%q, %v), want (%q, non-nil)", reason, recErr, ReasonConcurrentModification)
	}
}

// A verification sequence from a prior process must not suppress a watcher
// invalidation in a restarted process, while reopening without any change
// reuses persisted declarations without re-parsing.
func TestRestartInvalidationDoesNotReusePreviousProcessSequence(t *testing.T) {
	ctx := t.Context()
	rootDir, dbDir := t.TempDir(), t.TempDir()
	target := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "seed", os.WriteFile(target, []byte("DECL function AlphaOne\n"), 0o600))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat", err)

	// Fixed timestamps isolate process-local invalidation sequencing from ctime/mtime bumps.
	fixedStamp := func(info os.FileInfo) FileStamp {
		dev, ino, _ := fspath.StatDevIno(info)
		return FileStamp{
			Modified: origInfo.ModTime().UnixNano(),
			Changed:  origInfo.ModTime().UnixNano(),
			Device:   dev,
			Inode:    ino,
		}
	}
	host := Host{
		DirPath: func() (string, error) { return dbDir, nil },
		StampOf: fixedStamp,
	}

	ext := &testVersionedExtractor{version: "restart-v1"}
	first := NewManager(host)
	q := Query{ProjectID: "p", RootID: "r", RootPath: rootDir, Extractor: ext}

	// Load and advance invalidationSeq multiple times in the first process.
	res, err := first.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "initial enumerate", err)
	if len(res.Rows) != 1 || res.Rows[0].Name != "AlphaOne" || res.FilesScanned != 1 {
		t.Fatalf("initial enumerate = %+v", res)
	}
	for range 5 {
		first.Invalidate(func(string) ([]string, bool) { return []string{"a.go"}, true })
		_, err = first.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "advance first process seq", err)
	}
	testutil.FailErr(t, "close first process", first.Drain(ctx))

	// Reopen in a fresh process with no change: parses nothing.
	second := NewManager(host)
	t.Cleanup(func() { testutil.FailErr(t, "close second process", second.Drain(context.Background())) })
	reopened, err := second.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "reopen without change", err)
	if len(reopened.Rows) != 1 || reopened.Rows[0].Name != "AlphaOne" || reopened.FilesScanned != 0 || reopened.FilesReused != 1 {
		t.Fatalf("reopen without change = rows:%v scanned:%d reused:%d, want [AlphaOne] scanned=0 reused=1", reopened.Rows, reopened.FilesScanned, reopened.FilesReused)
	}

	// Write in place with identical size, inode, and timestamps, then report seq 1.
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	testutil.FailErr(t, "open in-place", err)
	_, err = f.WriteString("DECL function BravoTwo\n")
	closeErr := f.Close()
	testutil.FailErr(t, "write in-place", err)
	testutil.FailErr(t, "close in-place", closeErr)
	testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()))

	second.Invalidate(func(string) ([]string, bool) { return []string{"a.go"}, true })
	after, err := second.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "enumerate after restart invalidation", err)
	if len(after.Rows) != 1 || after.Rows[0].Name != "BravoTwo" || after.FilesScanned != 1 {
		t.Fatalf("after restart invalidation = rows:%v scanned:%d, want [BravoTwo] scanned=1", after.Rows, after.FilesScanned)
	}
}

func TestTombstonesWhenFileReplacedOrUnreadable(t *testing.T) {
	ctx := t.Context()
	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	watchState := func(context.Context) WatchProof { return proof }

	seedWatched := func(t *testing.T) (*Manager, string, Query) {
		t.Helper()
		rootDir, dbDir := t.TempDir(), t.TempDir()
		subDir := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o755))
		testutil.FailErr(t, "write sub/a.go", os.WriteFile(filepath.Join(subDir, "a.go"), []byte("DECL function StaleSym\n"), 0o600))
		testutil.FailErr(t, "write keep.go", os.WriteFile(filepath.Join(rootDir, "keep.go"), []byte("DECL function KeepSym\n"), 0o600))
		mgr := NewManager(Host{DirPath: func() (string, error) { return dbDir, nil }})
		t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
		q := Query{
			ProjectID:  "p-tomb",
			RootID:     "r-tomb",
			RootPath:   rootDir,
			Scope:      Scope{HumanAudience: true, IncludeHidden: true},
			Extractor:  &testVersionedExtractor{version: "tomb-v1"},
			WatchState: watchState,
		}
		initial, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "initial enumerate", err)
		if initial.Incomplete || len(initial.Rows) != 2 {
			t.Fatalf("initial enumerate = incomplete:%v rows:%v, want 2 rows", initial.Incomplete, initial.Rows)
		}
		return mgr, rootDir, q
	}

	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, rootDir string)
	}{
		{
			name: "replaced_by_symlink",
			replace: func(t *testing.T, rootDir string) {
				target := filepath.Join(rootDir, "sub", "a.go")
				testutil.FailErr(t, "remove file", os.Remove(target))
				testutil.FailErr(t, "create symlink", os.Symlink(filepath.Join(rootDir, "keep.go"), target))
			},
		},
		{
			name: "replaced_by_folder",
			replace: func(t *testing.T, rootDir string) {
				target := filepath.Join(rootDir, "sub", "a.go")
				testutil.FailErr(t, "remove file", os.Remove(target))
				testutil.FailErr(t, "create folder", os.Mkdir(target, 0o755))
			},
		},
		{
			name: "replaced_by_nothing",
			replace: func(t *testing.T, rootDir string) {
				testutil.FailErr(t, "remove file", os.Remove(filepath.Join(rootDir, "sub", "a.go")))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, rootDir, q := seedWatched(t)
			tc.replace(t, rootDir)
			mgr.Invalidate(func(string) ([]string, bool) { return []string{"sub/a.go"}, true })

			rescan, err := mgr.Enumerate(ctx, "k", q)
			testutil.FailErr(t, "rescan after replacement", err)
			if rescan.Incomplete || len(rescan.Rows) != 1 || rescan.Rows[0].Name != "KeepSym" {
				t.Fatalf("rescan = incomplete:%v rows:%v, want only [KeepSym]", rescan.Incomplete, rescan.Rows)
			}

			warm, err := mgr.Enumerate(ctx, "k", q)
			testutil.FailErr(t, "second warm query", err)
			if warm.Incomplete || warm.TreeWalks != 0 || len(warm.Rows) != 1 || warm.Rows[0].Name != "KeepSym" {
				t.Fatalf("warm query = incomplete:%v walks:%d rows:%v, want complete 0 walks [KeepSym]",
					warm.Incomplete, warm.TreeWalks, warm.Rows)
			}
		})
	}

	t.Run("made_unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode 0000")
		}
		mgr, rootDir, q := seedWatched(t)
		subDir := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "chmod sub 0000", os.Chmod(subDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(subDir, 0o755) })
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"sub/a.go"}, true })

		rescan, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "rescan with unreadable dir", err)
		if !rescan.Incomplete {
			t.Fatalf("rescan with unreadable dir = incomplete:false rows:%v, want incomplete:true", rescan.Rows)
		}

		// Folder must not be recorded as covered while sub/a.go could not be inspected.
		warmOnly := q
		warmOnly.WarmOnly = true
		warm, err := mgr.Enumerate(ctx, "k", warmOnly)
		testutil.FailErr(t, "second warm query while unreadable", err)
		if !warm.Incomplete || len(warm.Rows) != 0 {
			t.Fatalf("warm query while unreadable = incomplete:%v rows:%v, want incomplete with no trusted rows",
				warm.Incomplete, warm.Rows)
		}

		// Restoring permissions keeps the existing entry and restores complete coverage.
		testutil.FailErr(t, "restore sub 0755", os.Chmod(subDir, 0o755))
		recovered, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "rescan after restoring permissions", err)
		if recovered.Incomplete || len(recovered.Rows) != 2 {
			t.Fatalf("recovered = incomplete:%v rows:%v, want 2 rows", recovered.Incomplete, recovered.Rows)
		}
		if recovered.FilesScanned > 1 {
			t.Fatalf("unreadable inspection tombstoned untouched files: scanned=%d reused=%d", recovered.FilesScanned, recovered.FilesReused)
		}
	})
}

func TestExactNamesWithBackslashAndTrailingSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("backslash and trailing spaces are not ordinary filenames on Windows")
	}
	ctx := t.Context()
	rootDir, dbDir := fspath.CanonicalPath(t.TempDir()), t.TempDir()
	bsName := `a\b.go`
	spName := "trail.go "

	testutil.FailErr(t, "write backslash file", os.WriteFile(filepath.Join(rootDir, bsName), []byte("DECL function BackslashOld\n"), 0o600))
	testutil.FailErr(t, "write trailing-space file", os.WriteFile(filepath.Join(rootDir, spName), []byte("DECL function TrailingOld\n"), 0o600))

	mgr := NewManager(Host{
		DirPath: func() (string, error) { return dbDir, nil },
		StampOf: func(os.FileInfo) FileStamp { return FileStamp{Modified: 1, Changed: 1, Device: 1, Inode: 1} },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	q := Query{
		ProjectID:  "p-exact",
		RootID:     "r-exact",
		RootPath:   rootDir,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		WatchState: func(context.Context) WatchProof { return proof },
		Extractor:  &testVersionedExtractor{version: "exact-v1"},
	}

	initial, err := mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "initial enumerate", err)
	if initial.Incomplete || len(initial.Rows) != 2 {
		t.Fatalf("initial = incomplete:%v rows:%+v, want 2 complete rows", initial.Incomplete, initial.Rows)
	}

	// Replace both files while keeping the fake stamp identical so only exact
	// per-path dirty invalidation forces re-reading them.
	testutil.FailErr(t, "rewrite backslash file", os.WriteFile(filepath.Join(rootDir, bsName), []byte("DECL function BackslashNew\n"), 0o600))
	testutil.FailErr(t, "rewrite trailing-space file", os.WriteFile(filepath.Join(rootDir, spName), []byte("DECL function TrailingNew\n"), 0o600))
	mgr.Invalidate(func(string) ([]string, bool) { return []string{bsName, spName}, true })

	updated, err := mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "enumerate after change", err)
	if updated.Incomplete || len(updated.Rows) != 2 {
		t.Fatalf("updated = incomplete:%v rows:%+v, want 2 complete rows", updated.Incomplete, updated.Rows)
	}
	gotByPath := make(map[string]string, len(updated.Rows))
	for _, row := range updated.Rows {
		gotByPath[row.Path] = row.Name
	}
	if gotByPath[bsName] != "BackslashNew" || gotByPath[spName] != "TrailingNew" {
		t.Fatalf("rows by path = %v, want %q:BackslashNew and %q:TrailingNew", gotByPath, bsName, spName)
	}

	// Single-file SubtreePrefix and Drafts overlay must also preserve exact names.
	for _, tc := range []struct {
		rel      string
		wantName string
		draft    string
	}{
		{rel: bsName, wantName: "BackslashDraft", draft: "DECL function BackslashDraft\n"},
		{rel: spName, wantName: "TrailingDraft", draft: "DECL function TrailingDraft\n"},
	} {
		subQ := q
		subQ.SubtreePrefix = tc.rel
		subQ.Drafts = DeclarationDraftOverlay{tc.rel: []byte(tc.draft)}
		res, err := mgr.Enumerate(ctx, "k", subQ)
		testutil.FailErr(t, "enumerate subtree+draft "+tc.rel, err)
		if res.Incomplete || len(res.Rows) != 1 || res.Rows[0].Path != tc.rel || res.Rows[0].Name != tc.wantName || !res.Rows[0].FromDraft {
			t.Fatalf("subtree+draft(%q) = incomplete:%v rows:%+v, want [%q:%s draft=true]", tc.rel, res.Incomplete, res.Rows, tc.rel, tc.wantName)
		}
	}
}
