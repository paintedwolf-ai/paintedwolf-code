package declindex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	mgr := newTestManager(t)
	u := scanOneFile(context.Background(), persistedRows{osRoot: osRoot, opener: opener, stampOf: fixedStamp, floorOf: mgr.changeFloor}, DiscoveredFile{Path: "a.go"}, stubWatchExtractor{}, 1)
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
		rootDir := t.TempDir()
		subDir := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o755))
		testutil.FailErr(t, "write sub/a.go", os.WriteFile(filepath.Join(subDir, "a.go"), []byte("DECL function StaleSym\n"), 0o600))
		testutil.FailErr(t, "write keep.go", os.WriteFile(filepath.Join(rootDir, "keep.go"), []byte("DECL function KeepSym\n"), 0o600))
		mgr := newTestManager(t)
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
		if res.Incomplete || len(res.Rows) != 1 || res.Rows[0].Path != tc.rel || res.Rows[0].Name != tc.wantName {
			t.Fatalf("subtree+draft(%q) = incomplete:%v rows:%+v, want [%q:%s]", tc.rel, res.Incomplete, res.Rows, tc.rel, tc.wantName)
		}
	}
}

func seedWatchedSubdir(t *testing.T, subName string) (*Manager, string, Query) {
	t.Helper()
	ctx := t.Context()
	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	rootDir := fspath.CanonicalPath(t.TempDir())
	subDir := filepath.Join(rootDir, subName)
	testutil.FailErr(t, "mkdir "+subName, os.MkdirAll(subDir, 0o755))
	testutil.FailErr(t, "write "+subName+"/a.go", os.WriteFile(filepath.Join(subDir, "a.go"), []byte("DECL function SubSym\n"), 0o600))
	testutil.FailErr(t, "write keep.go", os.WriteFile(filepath.Join(rootDir, "keep.go"), []byte("DECL function KeepSym\n"), 0o600))
	mgr := newTestManager(t)
	q := Query{
		ProjectID:  "p-listing",
		RootID:     "r-listing",
		RootPath:   rootDir,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  &testVersionedExtractor{version: "listing-v1"},
		WatchState: func(context.Context) WatchProof { return proof },
	}
	initial, err := mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "initial enumerate", err)
	if initial.Incomplete || len(initial.Rows) != 2 {
		t.Fatalf("initial = incomplete:%v rows:%+v, want 2 complete rows", initial.Incomplete, initial.Rows)
	}
	return mgr, rootDir, q
}

func assertTwoCompleteReads(t *testing.T, mgr *Manager, q Query, want map[string]string) {
	t.Helper()
	ctx := t.Context()
	for _, step := range []struct {
		name      string
		wantWalks int
	}{
		{name: "first_read", wantWalks: 1},
		{name: "second_read", wantWalks: 0},
	} {
		res, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, step.name, err)
		if res.Incomplete || res.TreeWalks != step.wantWalks {
			t.Fatalf("%s = incomplete:%v walks:%d rows:%+v, want complete walks:%d",
				step.name, res.Incomplete, res.TreeWalks, res.Rows, step.wantWalks)
		}
		if len(res.Rows) != len(want) {
			t.Fatalf("%s rows = %+v (len %d), want %v", step.name, res.Rows, len(res.Rows), want)
		}
		for _, r := range res.Rows {
			if want[r.Path] != r.Name {
				t.Fatalf("%s row %q:%q unexpected, want %v", step.name, r.Path, r.Name, want)
			}
		}
	}
}

func TestListingDecidesTombstones(t *testing.T) {
	ctx := t.Context()

	t.Run("parent_replaced_by_symlink_to_sibling", func(t *testing.T) {
		mgr, rootDir, q := seedWatchedSubdir(t, "sub")
		sibling := filepath.Join(rootDir, "other")
		testutil.FailErr(t, "mkdir other", os.MkdirAll(sibling, 0o755))
		testutil.FailErr(t, "write other/a.go", os.WriteFile(filepath.Join(sibling, "a.go"), []byte("DECL function OtherSym\n"), 0o600))
		subDir := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "remove sub", os.RemoveAll(subDir))
		testutil.FailErr(t, "symlink sub->other", os.Symlink("other", subDir))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"sub", "other/a.go"}, true })

		assertTwoCompleteReads(t, mgr, q, map[string]string{"keep.go": "KeepSym", "other/a.go": "OtherSym"})
	})

	t.Run("parent_renamed_then_symlinked", func(t *testing.T) {
		mgr, rootDir, q := seedWatchedSubdir(t, "sub")
		subDir := filepath.Join(rootDir, "sub")
		realDir := filepath.Join(rootDir, "real")
		testutil.FailErr(t, "rename sub->real", os.Rename(subDir, realDir))
		testutil.FailErr(t, "symlink sub->real", os.Symlink("real", subDir))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"sub", "real"}, true })

		assertTwoCompleteReads(t, mgr, q, map[string]string{"keep.go": "KeepSym", "real/a.go": "SubSym"})
	})

	t.Run("parent_replaced_by_plain_file", func(t *testing.T) {
		mgr, rootDir, q := seedWatchedSubdir(t, "sub")
		subDir := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "remove sub", os.RemoveAll(subDir))
		testutil.FailErr(t, "write plain file sub", os.WriteFile(subDir, []byte("not a directory\n"), 0o600))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"sub"}, true })

		assertTwoCompleteReads(t, mgr, q, map[string]string{"keep.go": "KeepSym"})
	})

	t.Run("parent_made_unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode 0000")
		}
		mgr, rootDir, q := seedWatchedSubdir(t, "sub")
		subDir := filepath.Join(rootDir, "sub")
		testutil.FailErr(t, "chmod sub 0000", os.Chmod(subDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(subDir, 0o755) })
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"sub"}, true })

		first, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "first read unreadable", err)
		if !first.Incomplete {
			t.Fatalf("first read = incomplete:false rows:%+v, want incomplete:true", first.Rows)
		}

		second, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "second read unreadable", err)
		if !second.Incomplete {
			t.Fatalf("second read = incomplete:false rows:%+v, want incomplete:true", second.Rows)
		}

		// Restoring permissions recovers sub/a.go without losing the stored entry.
		testutil.FailErr(t, "restore sub 0755", os.Chmod(subDir, 0o755))
		recovered, err := mgr.Enumerate(ctx, "k", q)
		testutil.FailErr(t, "recovered read", err)
		if recovered.Incomplete || len(recovered.Rows) != 2 {
			t.Fatalf("recovered = incomplete:%v rows:%+v, want 2 complete rows", recovered.Incomplete, recovered.Rows)
		}
		if recovered.FilesScanned != 0 {
			t.Fatalf("unreadable dir tombstoned sub/a.go: scanned=%d reused=%d", recovered.FilesScanned, recovered.FilesReused)
		}
	})
}

func TestListingDecidesTombstonesCaseAndNarrowRights(t *testing.T) {
	ctx := t.Context()

	t.Run("file_case_rename", func(t *testing.T) {
		mgr, rootDir, q := seedWatchedSubdir(t, "sub")
		testutil.FailErr(t, "rename keep.go", os.Rename(filepath.Join(rootDir, "keep.go"), filepath.Join(rootDir, "Keep.go")))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"keep.go", "Keep.go"}, true })

		assertTwoCompleteReads(t, mgr, q, map[string]string{"Keep.go": "KeepSym", "sub/a.go": "SubSym"})
	})

	t.Run("parent_case_rename_on_case_insensitive_volume", func(t *testing.T) {
		probeDir := t.TempDir()
		testutil.FailErr(t, "write probe", os.WriteFile(filepath.Join(probeDir, "caseprobe"), []byte("x"), 0o600))
		if _, err := os.Lstat(filepath.Join(probeDir, "CASEPROBE")); err != nil {
			t.Skip("filesystem is case-sensitive")
		}

		mgr, rootDir, q := seedWatchedSubdir(t, "src")
		// Rename src -> Src via a two-step move so APFS updates the directory entry case.
		tmpDir := filepath.Join(rootDir, "src_tmp_case")
		testutil.FailErr(t, "rename src->tmp", os.Rename(filepath.Join(rootDir, "src"), tmpDir))
		testutil.FailErr(t, "rename tmp->Src", os.Rename(tmpDir, filepath.Join(rootDir, "Src")))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"src", "Src"}, true })

		assertTwoCompleteReads(t, mgr, q, map[string]string{"keep.go": "KeepSym", "Src/a.go": "SubSym"})

		// Querying with SubtreePrefix in the old case through discovery must use the
		// listing's exact spelling ("Src/a.go") and never record stale casing.
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"Src"}, true })
		subQ := q
		subQ.SubtreePrefix = "src"
		subRes, err := mgr.Enumerate(ctx, "k", subQ)
		testutil.FailErr(t, "subtree query with old case", err)
		if subRes.Incomplete || len(subRes.Rows) != 1 || subRes.Rows[0].Path != "Src/a.go" {
			t.Fatalf("subtree(src) = incomplete:%v rows:%+v, want [Src/a.go]", subRes.Incomplete, subRes.Rows)
		}
		assertTwoCompleteReads(t, mgr, q, map[string]string{"keep.go": "KeepSym", "Src/a.go": "SubSym"})
	})

	// A walk leaves out a refused folder without an error, so the files below it
	// must count as refused too, whatever the rules say of the files themselves.
	t.Run("narrow_rights_caller_does_not_tombstone_hidden_files", func(t *testing.T) {
		mgr, _, broadQ := seedWatchedSubdir(t, "secret/deep")

		for _, tc := range []struct {
			name   string
			narrow func(Query) Query
			want   []string
		}{
			{
				name: "admits_dir",
				narrow: func(q Query) Query {
					q.AdmitsDir = func(rel string) bool { return rel != "secret" }
					return q
				},
				want: []string{"keep.go"},
			},
			{
				name: "admits_dir_of_the_start_folder",
				narrow: func(q Query) Query {
					q.SubtreePrefix = "secret/deep"
					q.AdmitsDir = func(rel string) bool { return rel != "secret" }
					return q
				},
			},
			{
				name: "admits_file",
				narrow: func(q Query) Query {
					q.Admits = func(rel string) bool { return rel != "secret/deep/a.go" }
					return q
				},
				want: []string{"keep.go"},
			},
			{
				name: "boundary",
				narrow: func(q Query) Query {
					q.Boundary = Boundary{
						Identity: "boundary-hide-secret",
						Path: func(rel string) string {
							if rel == "secret" {
								return "denied"
							}
							return ""
						},
					}
					return q
				},
				want: []string{"keep.go"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Without a change the read would use the last broad one and not walk.
				mgr.Invalidate(func(string) ([]string, bool) { return []string{"keep.go"}, true })
				nq := tc.narrow(broadQ)
				for read := range 2 {
					res, err := mgr.Enumerate(ctx, "k", nq)
					testutil.FailErr(t, "narrow read", err)
					var got []string
					for _, row := range res.Rows {
						got = append(got, row.Path)
					}
					if res.Incomplete || !slices.Equal(got, tc.want) || read == 0 && res.TreeWalks != 1 {
						t.Fatalf("narrow read = incomplete:%v walks:%d rows:%v, want %v", res.Incomplete, res.TreeWalks, got, tc.want)
					}
				}
				// Broad caller must still see secret/deep/a.go without having to re-parse it.
				broadRes, err := mgr.Enumerate(ctx, "k", broadQ)
				testutil.FailErr(t, "broad read after narrow", err)
				if broadRes.Incomplete || len(broadRes.Rows) != 2 || broadRes.FilesScanned != 0 {
					t.Fatalf("broad read after narrow = incomplete:%v rows:%+v scanned:%d, want 2 rows scanned=0",
						broadRes.Incomplete, broadRes.Rows, broadRes.FilesScanned)
				}
			})
		}
	})
}

func TestBoundaryIdentityCachesAndIsolatesCoverage(t *testing.T) {
	ctx := t.Context()
	mgr, _, baseQ := seedWatchedSubdir(t, "secret")
	mgr.Invalidate(func(string) ([]string, bool) { return []string{"keep.go"}, true })

	qA := baseQ
	qA.Boundary = Boundary{
		Identity: "boundary-a",
		Path: func(rel string) string {
			if rel == "secret" || rel == "secret/a.go" {
				return "denied"
			}
			return ""
		},
	}
	// First read walks and records coverage for boundary-a; second read has 0 walks.
	assertTwoCompleteReads(t, mgr, qA, map[string]string{"keep.go": "KeepSym"})

	// Another boundary identity must walk (coverage does not cross identities),
	// and neither boundary removes files hidden from the other.
	qB := baseQ
	qB.Boundary = Boundary{
		Identity: "boundary-b",
		Path: func(dir string) string {
			return ""
		},
	}
	resB, err := mgr.Enumerate(ctx, "k", qB)
	testutil.FailErr(t, "read with boundary-b", err)
	if resB.Incomplete || resB.TreeWalks != 1 || len(resB.Rows) != 2 {
		t.Fatalf("boundary-b = incomplete:%v walks:%d rows:%+v, want complete walks:1 with 2 rows",
			resB.Incomplete, resB.TreeWalks, resB.Rows)
	}
	// Broad read still sees both files without re-scanning either.
	broad, err := mgr.Enumerate(ctx, "k", baseQ)
	testutil.FailErr(t, "broad read after both boundaries", err)
	if broad.Incomplete || len(broad.Rows) != 2 || broad.FilesScanned != 0 {
		t.Fatalf("broad read = incomplete:%v rows:%+v scanned:%d, want 2 rows scanned=0",
			broad.Incomplete, broad.Rows, broad.FilesScanned)
	}
}

func TestDirtyAndVerifiedPathMapsStayBoundedAcrossEphemeralFiles(t *testing.T) {
	ctx := t.Context()
	rootDir := t.TempDir()
	keepNames := []string{"keep0.go", "keep1.go", "keep2.go"}
	for i, name := range keepNames {
		testutil.FailErr(t, "seed permanent file", os.WriteFile(filepath.Join(rootDir, name), []byte(fmt.Sprintf("DECL function Keep%d\n", i)), 0o600))
	}
	testutil.FailErr(t, "seed sub dir", os.MkdirAll(filepath.Join(rootDir, "sub"), 0o700))
	testutil.FailErr(t, "seed sub file", os.WriteFile(filepath.Join(rootDir, "sub", "in.go"), []byte("DECL function SubIn\n"), 0o600))

	mgr := newTestManager(t)
	fullQ := Query{
		ProjectID: "p", RootID: "r", RootPath: rootDir,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: stubWatchExtractor{},
	}
	res, err := mgr.Enumerate(ctx, "k", fullQ)
	testutil.FailErr(t, "initial enumerate", err)
	if res.Incomplete || len(res.Rows) != 4 {
		t.Fatalf("initial enumerate = incomplete:%v rows:%d, want 4", res.Incomplete, len(res.Rows))
	}
	store, err := mgr.StoreFor(ctx, Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: rootDir})
	testutil.FailErr(t, "store", err)

	// Dirty keep0.go once so a live file holds a verifiedPathSeq entry alongside
	// the ephemeral churn.
	mgr.Invalidate(func(string) ([]string, bool) { return []string{"keep0.go"}, true })
	_, err = mgr.Enumerate(ctx, "k", fullQ)
	testutil.FailErr(t, "enumerate keep0", err)

	// 1. Many rounds of short-lived files (both never-indexed and indexed-then-deleted).
	for round := range 40 {
		unindexed := fmt.Sprintf("ephemeral_unindexed_%02d.go", round)
		indexed := fmt.Sprintf("ephemeral_indexed_%02d.go", round)
		mgr.Invalidate(func(string) ([]string, bool) { return []string{unindexed}, true })

		indexedPath := filepath.Join(rootDir, indexed)
		testutil.FailErr(t, "write ephemeral indexed", os.WriteFile(indexedPath, []byte("DECL function Temp\n"), 0o600))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{indexed}, true })
		_, err = mgr.Enumerate(ctx, "k", fullQ)
		testutil.FailErr(t, "enumerate with ephemeral", err)

		testutil.FailErr(t, "remove ephemeral indexed", os.Remove(indexedPath))
		mgr.Invalidate(func(string) ([]string, bool) { return []string{indexed}, true })
	}
	res, err = mgr.Enumerate(ctx, "k", fullQ)
	testutil.FailErr(t, "final whole-folder enumerate", err)
	if res.Incomplete || len(res.Rows) != 4 {
		t.Fatalf("final enumerate = incomplete:%v rows:%d, want 4", res.Incomplete, len(res.Rows))
	}
	store.mu.Lock()
	dirtyCount, verifiedCount := len(store.dirtyPathSeq), len(store.verifiedPathSeq)
	_, keep0Verified := store.verifiedPathSeq["keep0.go"]
	store.mu.Unlock()
	if dirtyCount != 0 {
		t.Fatalf("dirtyPathSeq kept %d stale entries after whole-folder scan, want 0", dirtyCount)
	}
	if verifiedCount != 1 || !keep0Verified {
		t.Fatalf("verifiedPathSeq kept %d entries (keep0=%v) after ephemeral deletions, want 1 (only live keep0.go)", verifiedCount, keep0Verified)
	}

	// 2. Partial-folder look settles nothing for absent paths.
	mgr.Invalidate(func(string) ([]string, bool) { return []string{"partial_ghost.go"}, true })
	partialQ := fullQ
	partialQ.SubtreePrefix = "sub"
	_, err = mgr.Enumerate(ctx, "k", partialQ)
	testutil.FailErr(t, "partial enumerate", err)
	store.mu.Lock()
	_, partialKept := store.dirtyPathSeq["partial_ghost.go"]
	store.mu.Unlock()
	if !partialKept {
		t.Fatal("partial-folder look settled an absent dirty path")
	}

	// 3. Unreadable directory settles nothing for paths beneath it.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		blocked := filepath.Join(rootDir, "blocked")
		testutil.FailErr(t, "mkdir blocked", os.MkdirAll(blocked, 0o700))
		testutil.FailErr(t, "chmod blocked", os.Chmod(blocked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"blocked/unreadable.go"}, true })
		_, err = mgr.Enumerate(ctx, "k", fullQ)
		testutil.FailErr(t, "enumerate with unreadable dir", err)
		store.mu.Lock()
		_, blockedKept := store.dirtyPathSeq["blocked/unreadable.go"]
		_, partialSettled := store.dirtyPathSeq["partial_ghost.go"]
		store.mu.Unlock()
		if !blockedKept {
			t.Fatal("unreadable directory path was settled despite discovery error")
		}
		if partialSettled {
			t.Fatal("absent readable path partial_ghost.go was not settled by whole-folder scan")
		}
		testutil.FailErr(t, "restore blocked", os.Chmod(blocked, 0o700))
		testutil.FailErr(t, "remove blocked", os.Remove(blocked))
	}

	// 4. A change arriving during a whole-folder look (seq > startSeq) is NOT settled.
	testutil.FailErr(t, "modify keep0", os.WriteFile(filepath.Join(rootDir, "keep0.go"), []byte("DECL function Keep0V2\n"), 0o600))
	mgr.Invalidate(func(string) ([]string, bool) { return []string{"keep0.go"}, true })
	injected := false
	mgr.beforeOpen = func(string) error {
		if !injected {
			injected = true
			mgr.Invalidate(func(string) ([]string, bool) { return []string{"arrived_during_scan.go"}, true })
		}
		return nil
	}
	_, err = mgr.Enumerate(ctx, "k", fullQ)
	mgr.beforeOpen = nil
	testutil.FailErr(t, "enumerate with concurrent invalidation", err)
	if !injected {
		t.Fatal("beforeOpen hook did not run during scan")
	}
	store.mu.Lock()
	_, newerKept := store.dirtyPathSeq["arrived_during_scan.go"]
	store.mu.Unlock()
	if !newerKept {
		t.Fatal("invalidation arriving during whole-folder scan was wrongly settled")
	}
}

func TestCoveredLookupSkipsDirtyMapSnapshot(t *testing.T) {
	ctx := t.Context()
	rootDir := t.TempDir()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("DECL function Alpha\n"), 0o600))
	mgr := newTestManager(t)
	q := Query{
		ProjectID: "p", RootID: "r", RootPath: rootDir,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  stubWatchExtractor{},
		WatchState: func(context.Context) WatchProof { return WatchProof{Valid: true, Epoch: 1} },
	}
	res, err := mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "warm enumerate", err)
	if res.Incomplete || len(res.Rows) != 1 {
		t.Fatalf("warm enumerate = incomplete:%v rows:%d", res.Incomplete, len(res.Rows))
	}
	store, err := mgr.StoreFor(ctx, Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: rootDir})
	testutil.FailErr(t, "store", err)

	// Populate both maps with 5,000 entries at seq <= verifiedSeq so coverage
	// remains valid while a map copy would allocate hundreds of KiB per lookup.
	store.mu.Lock()
	verifiedSeq := store.coverage.verifiedSeq
	store.dirtyPathSeq = make(map[string]uint64, 5000)
	store.verifiedPathSeq = make(map[string]uint64, 5000)
	for i := range 5000 {
		name := fmt.Sprintf("entry_%05d.go", i)
		store.dirtyPathSeq[name] = verifiedSeq
		store.verifiedPathSeq[name] = verifiedSeq
	}
	store.mu.Unlock()

	measureAlloc := func(fn func()) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	// Baseline: one map snapshot allocates hundreds of KiB.
	var snapSink dirtySnapshot
	snapshotBytes := measureAlloc(func() { snapSink = store.snapshotDirty() })
	if len(snapSink.pathSeq) != 5000 || snapshotBytes < 64<<10 {
		t.Fatalf("unexpected snapshot baseline: entries=%d bytes=%d", len(snapSink.pathSeq), snapshotBytes)
	}

	// Warm one covered lookup before measuring so one-time caches are settled.
	res, err = mgr.Enumerate(ctx, "k", q)
	testutil.FailErr(t, "warmup covered enumerate", err)
	if res.Incomplete || len(res.Rows) != 1 || res.TreeWalks != 0 {
		t.Fatalf("warmup covered enumerate = incomplete:%v rows:%d walks:%d", res.Incomplete, len(res.Rows), res.TreeWalks)
	}

	const runs = 10
	coveredBytes := measureAlloc(func() {
		for range runs {
			res, err = mgr.Enumerate(ctx, "k", q)
			testutil.FailErr(t, "covered enumerate", err)
			if res.Incomplete || len(res.Rows) != 1 || res.TreeWalks != 0 {
				t.Fatalf("covered enumerate = incomplete:%v rows:%d walks:%d", res.Incomplete, len(res.Rows), res.TreeWalks)
			}
		}
	})
	if perLookup := coveredBytes / runs; perLookup >= snapshotBytes/2 {
		t.Fatalf("covered lookup allocated %d B/op (snapshot baseline %d B), indicating dirty/verified maps were copied", perLookup, snapshotBytes)
	}
}
