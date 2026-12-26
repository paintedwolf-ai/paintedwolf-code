package declindex

import (
	"context"
	"os"
	"path/filepath"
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

func seedWatchedSubdir(t *testing.T, subName string) (*Manager, string, Query) {
	t.Helper()
	ctx := t.Context()
	proof := WatchProof{BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	rootDir, dbDir := fspath.CanonicalPath(t.TempDir()), t.TempDir()
	subDir := filepath.Join(rootDir, subName)
	testutil.FailErr(t, "mkdir "+subName, os.MkdirAll(subDir, 0o755))
	testutil.FailErr(t, "write "+subName+"/a.go", os.WriteFile(filepath.Join(subDir, "a.go"), []byte("DECL function SubSym\n"), 0o600))
	testutil.FailErr(t, "write keep.go", os.WriteFile(filepath.Join(rootDir, "keep.go"), []byte("DECL function KeepSym\n"), 0o600))
	mgr := NewManager(Host{DirPath: func() (string, error) { return dbDir, nil }})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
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

	t.Run("narrow_rights_caller_does_not_tombstone_hidden_files", func(t *testing.T) {
		mgr, _, broadQ := seedWatchedSubdir(t, "secret")
		mgr.Invalidate(func(string) ([]string, bool) { return []string{"keep.go"}, true })

		for _, tc := range []struct {
			name   string
			narrow func(Query) Query
		}{
			{
				name: "admits_dir",
				narrow: func(q Query) Query {
					q.AdmitsDir = func(rel string) bool { return rel != "secret" }
					return q
				},
			},
			{
				name: "admits_file",
				narrow: func(q Query) Query {
					q.Admits = func(rel string) bool { return rel != "secret/a.go" }
					return q
				},
			},
			{
				name: "boundary",
				narrow: func(q Query) Query {
					q.Boundary = Boundary{Path: func(rel string, _ bool) string {
						if rel == "secret" || rel == "secret/a.go" {
							return "denied"
						}
						return ""
					}}
					return q
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				nq := tc.narrow(broadQ)
				res1, err := mgr.Enumerate(ctx, "k", nq)
				testutil.FailErr(t, "narrow read 1", err)
				if res1.Incomplete || len(res1.Rows) != 1 || res1.Rows[0].Path != "keep.go" {
					t.Fatalf("narrow read 1 = incomplete:%v rows:%+v, want [keep.go]", res1.Incomplete, res1.Rows)
				}
				res2, err := mgr.Enumerate(ctx, "k", nq)
				testutil.FailErr(t, "narrow read 2", err)
				if res2.Incomplete || len(res2.Rows) != 1 || res2.Rows[0].Path != "keep.go" {
					t.Fatalf("narrow read 2 = incomplete:%v rows:%+v, want [keep.go]", res2.Incomplete, res2.Rows)
				}
				// Broad caller must still see secret/a.go without having to re-parse it.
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
