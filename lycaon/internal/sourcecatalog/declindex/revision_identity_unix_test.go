//go:build unix

package declindex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

type barrierTestExtractor struct {
	inner   testVersionedExtractor
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *barrierTestExtractor) ParserVersion() string { return e.inner.ParserVersion() }

func (e *barrierTestExtractor) ExtractDeclarations(ctx context.Context, path string, content []byte) DeclarationExtraction {
	e.once.Do(func() {
		close(e.entered)
		<-e.release
	})
	return e.inner.ExtractDeclarations(ctx, path, content)
}

type staticCatalogIndex struct {
	instance uint64
	revision uint64
	files    []DiscoveredFile
}

func (s *staticCatalogIndex) Instance() uint64 { return s.instance }
func (s *staticCatalogIndex) Revision() uint64 { return s.revision }
func (s *staticCatalogIndex) ValidateCoverage(context.Context) (uint64, uint64, bool) {
	return s.instance, s.revision, true
}
func (s *staticCatalogIndex) DiscoverFiles(context.Context, string) ([]DiscoveredFile, error) {
	return append([]DiscoveredFile(nil), s.files...), nil
}
func (s *staticCatalogIndex) Close() error { return nil }

func overwriteInPlaceSameSize(t *testing.T, target string, origInfo os.FileInfo, body string) {
	t.Helper()
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0o644)
	testutil.FailErr(t, "open target in-place", err)
	_, err = f.WriteString(body)
	testutil.FailErr(t, "write target in-place", err)
	testutil.FailErr(t, "close target", f.Close())
	testutil.FailErr(t, "restore mtime", os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()))
	afterInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat after in-place write", err)
	if !os.SameFile(origInfo, afterInfo) {
		t.Fatal("in-place overwrite unexpectedly changed inode")
	}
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

func TestObserveBeforeReadCatchesSameTickRewriteAfterStall(t *testing.T) {
	for _, catalogOnly := range []bool{false, true} {
		name := "full_key"
		if catalogOnly {
			name = "catalog_meta_only"
		}
		t.Run(name, func(t *testing.T) {
			rootDir := t.TempDir()
			storeDir := t.TempDir()
			target := filepath.Join(rootDir, "same.go")
			testutil.FailErr(t, "write same.go", os.WriteFile(target, []byte("DECL function AAAA\n"), 0o644))
			origInfo, err := os.Lstat(target)
			testutil.FailErr(t, "lstat same.go", err)

			base := time.Unix(1_700_000_000, 123_456_789)
			clock := testutil.NewFixedClock(base)
			sameTickStamp := FileStamp{Modified: origInfo.ModTime().UnixNano(), Changed: base.UnixNano()}
			if catalogOnly {
				sameTickStamp.Modified = base.UnixNano()
			}

			mgr := NewManager(Host{
				DirPath:           func() (string, error) { return storeDir, nil },
				SharesKernelClock: func(string) bool { return true },
				ObserveClock:      func() (time.Time, bool) { return clock.Now(), true },
				StampOf:           func(os.FileInfo) FileStamp { return sameTickStamp },
			})
			t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseBarrier := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseBarrier)

			ext := &barrierTestExtractor{
				inner:   testVersionedExtractor{version: "v1"},
				entered: entered,
				release: release,
			}
			ctx := context.Background()
			baseQuery := Query{
				ProjectID: "p1",
				RootID:    "r1",
				RootPath:  rootDir,
				Scope:     Scope{HumanAudience: true, IncludeHidden: true},
				Extractor: ext,
			}

			settled := make(chan error, 1)
			joined := make(chan struct{})
			var r1 DeclarationResult
			go func() {
				defer close(joined)
				var scanErr error
				r1, scanErr = mgr.Enumerate(ctx, "k1", baseQuery)
				settled <- scanErr
			}()
			t.Cleanup(func() {
				releaseBarrier()
				select {
				case <-joined:
					return
				default:
				}
				testutil.AwaitClosed(t, "wait for scan goroutine", joined)
			})

			testutil.FailErr(t, "wait for scan to enter extractor", testutil.WaitForStart(t, "scan reaches extractor after reading old bytes", entered, settled))
			// Rewrite in place with identical size, restored mtime, and same
			// controlled ctime tick, then advance the clock by 1h to simulate a
			// task stall before commit. Because observedAt was captured BEFORE
			// reading, scanned_at must still be base (not base+1h).
			overwriteInPlaceSameSize(t, target, origInfo, "DECL function BBBB\n")
			clock.Advance(time.Hour)
			releaseBarrier()

			testutil.AwaitClosed(t, "initial enumerate finishes", joined)
			testutil.FailErr(t, "initial enumerate", <-settled)
			if r1.FilesScanned != 1 || len(r1.Rows) != 1 || r1.Rows[0].Name != "AAAA" {
				t.Fatalf("initial enumerate = scanned=%d rows=%+v, want 1 scanned [AAAA]", r1.FilesScanned, r1.Rows)
			}

			followQuery := baseQuery
			followQuery.Extractor = &countingTestExtractor{inner: testVersionedExtractor{version: "v1"}}
			if catalogOnly {
				revPrefix := CatalogMetaPrefix(origInfo.Size(), time.Unix(0, sameTickStamp.Modified))
				followQuery.OpenCleanIndex = func(context.Context) (CleanIndex, bool) {
					return &staticCatalogIndex{
						instance: 1,
						revision: 2,
						files: []DiscoveredFile{{
							Path:            "same.go",
							RevisionKey:     revPrefix,
							CatalogMetaOnly: true,
							Size:            origInfo.Size(),
						}},
					}, true
				}
			}

			r2, err := mgr.Enumerate(ctx, "k1", followQuery)
			testutil.FailErr(t, "follow-up enumerate", err)
			if r2.FilesVerified != 1 || r2.FilesScanned != 1 || len(r2.Rows) != 1 || r2.Rows[0].Name != "BBBB" {
				t.Fatalf("follow-up enumerate = verified=%d scanned=%d rows=%+v, want verified=1 scanned=1 [BBBB]",
					r2.FilesVerified, r2.FilesScanned, r2.Rows)
			}
		})
	}
}

func TestRevisionAuthorityFailsClosedOnAmbiguousEvidence(t *testing.T) {
	base := time.Unix(1_700_000_000, 123_456_789)
	settledNS := base.Add(-time.Hour).UnixNano()
	wholeSec := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name              string
		rec               fileRecord
		catalogMetaOnly   bool
		sharesKernelClock bool
		wantRacy          bool
	}{
		{
			name:              "unknown_filesystem_fails_closed",
			rec:               fileRecord{revisionKey: "19:100:100:0644", scannedAt: base.UnixNano(), contentHash: "h"},
			sharesKernelClock: false,
			wantRacy:          true,
		},
		{
			name:              "missing_ctime_fails_closed",
			rec:               fileRecord{revisionKey: "19:100:0:0644", scannedAt: base.UnixNano(), contentHash: "h"},
			sharesKernelClock: true,
			wantRacy:          true,
		},
		{
			name:              "missing_scanned_at_fails_closed",
			rec:               fileRecord{revisionKey: "19:100:100:0644", scannedAt: 0, contentHash: "h"},
			sharesKernelClock: true,
			wantRacy:          true,
		},
		{
			name:              "whole_second_same_second_fails_closed",
			rec:               fileRecord{revisionKey: "19:1700000000000000000:1700000000000000000:0644", scannedAt: wholeSec.Add(900 * time.Millisecond).UnixNano(), contentHash: "h"},
			sharesKernelClock: true,
			wantRacy:          true,
		},
		{
			name:              "catalog_only_same_tick_mtime_fails_closed",
			rec:               fileRecord{revisionKey: "19:1700000000123456789:100:0644", scannedAt: base.UnixNano(), contentHash: "h"},
			catalogMetaOnly:   true,
			sharesKernelClock: true,
			wantRacy:          true,
		},
		{
			name:              "trusted_settled_record_is_not_racy",
			rec:               fileRecord{revisionKey: "19:" + strconv.FormatInt(settledNS, 10) + ":" + strconv.FormatInt(settledNS, 10) + ":0644", scannedAt: base.UnixNano(), contentHash: "h"},
			sharesKernelClock: true,
			wantRacy:          false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRacilyClean(tc.rec, tc.catalogMetaOnly, tc.sharesKernelClock); got != tc.wantRacy {
				t.Fatalf("isRacilyClean(%+v, catalog=%v, shares=%v) = %v, want %v",
					tc.rec, tc.catalogMetaOnly, tc.sharesKernelClock, got, tc.wantRacy)
			}
		})
	}
}

func TestRacilyCleanSettlesAfterVerificationWithoutIndefiniteRehashing(t *testing.T) {
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	target := filepath.Join(rootDir, "same.go")
	settled := filepath.Join(rootDir, "settled.go")
	testutil.FailErr(t, "write same.go", os.WriteFile(target, []byte("DECL function AAAA\n"), 0o644))
	testutil.FailErr(t, "write settled.go", os.WriteFile(settled, []byte("DECL function SettledSym\n"), 0o644))

	settledInfo, err := os.Lstat(settled)
	testutil.FailErr(t, "lstat settled.go", err)

	base := time.Unix(1_700_000_000, 123_456_789)
	clock := testutil.NewFixedClock(base)
	settledNS := base.Add(-time.Hour).UnixNano()

	newMgr := func() *Manager {
		mgr := NewManager(Host{
			DirPath:           func() (string, error) { return storeDir, nil },
			SharesKernelClock: func(string) bool { return true },
			ObserveClock:      func() (time.Time, bool) { return clock.Now(), true },
			StampOf: func(info os.FileInfo) FileStamp {
				if sameRootFile(info, settledInfo) {
					return FileStamp{Modified: settledNS, Changed: settledNS}
				}
				return FileStamp{Modified: base.UnixNano(), Changed: base.UnixNano()}
			},
		})
		t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
		return mgr
	}

	mgr := newMgr()
	ext := &countingTestExtractor{inner: testVersionedExtractor{version: "v1"}}
	ctx := context.Background()
	query := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  rootDir,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: ext,
	}

	// 1. Initial scan at base: same.go is racily clean (stamp == observedAt),
	// settled.go is already settled (stamp < observedAt).
	r1, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "initial enumerate", err)
	if r1.FilesScanned != 2 || r1.FilesVerified != 0 {
		t.Fatalf("initial = scanned=%d verified=%d, want 2/0", r1.FilesScanned, r1.FilesVerified)
	}

	// 2. Same-tick follow-up (clock still at base): same.go must be verified
	// (FilesVerified == 1) and NOT settled yet; settled.go avoids content reads.
	callsBefore := ext.calls.Load()
	r2, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "same-tick unchanged enumerate", err)
	if r2.FilesScanned != 0 || r2.FilesVerified != 1 || r2.FilesReused != 2 || ext.calls.Load() != callsBefore {
		t.Fatalf("same-tick unchanged = scanned=%d verified=%d reused=%d callsDelta=%d, want 0/1/2/0",
			r2.FilesScanned, r2.FilesVerified, r2.FilesReused, ext.calls.Load()-callsBefore)
	}

	// 3. Advance clock past base: next query verifies same.go once and settles
	// its scanned_at so it stops rehashing indefinitely.
	clock.Advance(time.Second)
	r3, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "post-tick settling enumerate", err)
	if r3.FilesScanned != 0 || r3.FilesVerified != 1 || r3.FilesReused != 2 {
		t.Fatalf("post-tick settling = scanned=%d verified=%d reused=%d, want 0/1/2",
			r3.FilesScanned, r3.FilesVerified, r3.FilesReused)
	}

	// 4. Subsequent authoritative query (even via a fresh Manager with cold
	// in-memory state) must perform ZERO content reads and ZERO scans.
	clock.Advance(time.Second)
	freshMgr := newMgr()
	r4, err := freshMgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "settled warm authoritative enumerate", err)
	if r4.FilesScanned != 0 || r4.FilesVerified != 0 || r4.FilesReused != 2 || ext.calls.Load() != callsBefore {
		t.Fatalf("settled warm = scanned=%d verified=%d reused=%d callsDelta=%d, want 0/0/2/0",
			r4.FilesScanned, r4.FilesVerified, r4.FilesReused, ext.calls.Load()-callsBefore)
	}
}

func TestUnavailableClockFailsClosedAndCatchesSameStampRewrite(t *testing.T) {
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	target := filepath.Join(rootDir, "file.go")
	testutil.FailErr(t, "write file.go", os.WriteFile(target, []byte("DECL function AAAA\n"), 0o644))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat file.go", err)

	pastNS := time.Unix(1_700_000_000, 123_456_789).UnixNano()
	mgr := NewManager(Host{
		DirPath:           func() (string, error) { return storeDir, nil },
		SharesKernelClock: func(string) bool { return true },
		ObserveClock:      func() (time.Time, bool) { return time.Time{}, false },
		StampOf:           func(os.FileInfo) FileStamp { return FileStamp{Modified: pastNS, Changed: pastNS} },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	ctx := context.Background()
	query := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  rootDir,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: &countingTestExtractor{inner: testVersionedExtractor{version: "v1"}},
	}

	r1, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "initial enumerate with unavailable clock", err)
	if r1.FilesScanned != 1 || len(r1.Rows) != 1 || r1.Rows[0].Name != "AAAA" {
		t.Fatalf("initial = scanned=%d rows=%+v, want 1/[AAAA]", r1.FilesScanned, r1.Rows)
	}

	// Unchanged follow-up must verify content (not skip) and must NOT settle scanned_at.
	r2, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "unchanged enumerate with unavailable clock", err)
	if r2.FilesScanned != 0 || r2.FilesVerified != 1 || r2.FilesReused != 1 {
		t.Fatalf("unchanged = scanned=%d verified=%d reused=%d, want 0/1/1", r2.FilesScanned, r2.FilesVerified, r2.FilesReused)
	}

	store, err := mgr.StoreFor("k1", "p1", "r1", rootDir)
	testutil.FailErr(t, "StoreFor", err)
	db, _, releaseDB, err := store.acquireDB(ctx, "v1")
	testutil.FailErr(t, "acquireDB", err)
	files, _, err := loadFiles(ctx, db)
	releaseDB()
	testutil.FailErr(t, "loadFiles", err)
	if files["file.go"].scannedAt != 0 {
		t.Fatalf("unavailable clock settled scanned_at=%d, want 0", files["file.go"].scannedAt)
	}

	// Same-stamp in-place overwrite must be caught immediately despite past stamp.
	overwriteInPlaceSameSize(t, target, origInfo, "DECL function BBBB\n")
	r3, err := mgr.Enumerate(ctx, "k1", query)
	testutil.FailErr(t, "overwrite enumerate with unavailable clock", err)
	if r3.FilesVerified != 1 || r3.FilesScanned != 1 || len(r3.Rows) != 1 || r3.Rows[0].Name != "BBBB" {
		t.Fatalf("after overwrite = verified=%d scanned=%d rows=%+v, want 1/1/[BBBB]",
			r3.FilesVerified, r3.FilesScanned, r3.Rows)
	}
}

func TestNestedMountTrustScopedToFileDeviceIncludingCatalogOnly(t *testing.T) {
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	nestedDir := filepath.Join(rootDir, "mounted")
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(nestedDir, 0o755))
	sameMountFile := filepath.Join(rootDir, "local.go")
	nestedFile := filepath.Join(nestedDir, "remote.go")
	testutil.FailErr(t, "write local.go", os.WriteFile(sameMountFile, []byte("DECL function LocalSym\n"), 0o644))
	testutil.FailErr(t, "write remote.go", os.WriteFile(nestedFile, []byte("DECL function RemoteOld\n"), 0o644))

	rootInfo, err := os.Stat(rootDir)
	testutil.FailErr(t, "stat root", err)
	rootDev, rootDevOK := fileDeviceID(rootInfo)
	if !rootDevOK {
		t.Fatal("expected unix root device ID")
	}
	localInfo, err := os.Lstat(sameMountFile)
	testutil.FailErr(t, "lstat local.go", err)
	remoteInfo, err := os.Lstat(nestedFile)
	testutil.FailErr(t, "lstat remote.go", err)

	base := time.Unix(1_700_000_000, 123_456_789)
	settledNS := base.Add(-time.Hour).UnixNano()
	clock := testutil.NewFixedClock(base)

	var probedPaths []string
	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
		SharesKernelClock: func(path string) bool {
			probedPaths = append(probedPaths, path)
			// Root filesystem is trusted; nested mount path is untrusted.
			return path == rootDir
		},
		ObserveClock: func() (time.Time, bool) { return clock.Now(), true },
		StampOf:      func(os.FileInfo) FileStamp { return FileStamp{Modified: settledNS, Changed: settledNS} },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	ctx := context.Background()
	ext := &countingTestExtractor{inner: testVersionedExtractor{version: "v1"}}
	baseQuery := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  rootDir,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: ext,
	}

	r1, err := mgr.Enumerate(ctx, "k1", baseQuery)
	testutil.FailErr(t, "initial enumerate", err)
	if r1.FilesScanned != 2 {
		t.Fatalf("initial scanned=%d, want 2", r1.FilesScanned)
	}

	// Simulate mounted/remote.go residing on a different device ID (nested mount)
	// while keeping the exact same size/mtime/ctime prefix and settled scanned_at.
	store, err := mgr.StoreFor("k1", "p1", "r1", rootDir)
	testutil.FailErr(t, "StoreFor", err)
	db, _, releaseDB, err := store.acquireDB(ctx, "v1")
	testutil.FailErr(t, "acquireDB", err)
	nestedDevKey := fmt.Sprintf("%d:%d:%d:%x:%x:%x",
		remoteInfo.Size(), settledNS, settledNS, uint32(remoteInfo.Mode()), rootDev+99, uint64(42))
	_, err = db.ExecContext(ctx, "UPDATE decl_files SET revision_key=? WHERE path='mounted/remote.go'", nestedDevKey)
	releaseDB()
	testutil.FailErr(t, "rewrite nested device key", err)

	// Catalog-only query: local.go shares rootDev (zero content reads!);
	// mounted/remote.go has recDev != rootDev, so trust probes mounted/remote.go,
	// fails closed, verifies content, and catches a same-stamp overwrite.
	overwriteInPlaceSameSize(t, nestedFile, remoteInfo, "DECL function RemoteNew\n")
	catalogQuery := baseQuery
	catalogQuery.OpenCleanIndex = func(context.Context) (CleanIndex, bool) {
		return &staticCatalogIndex{
			instance: 1,
			revision: 2,
			files: []DiscoveredFile{
				{
					Path:            "local.go",
					RevisionKey:     CatalogMetaPrefix(localInfo.Size(), time.Unix(0, settledNS)),
					CatalogMetaOnly: true,
					Size:            localInfo.Size(),
				},
				{
					Path:            "mounted/remote.go",
					RevisionKey:     CatalogMetaPrefix(remoteInfo.Size(), time.Unix(0, settledNS)),
					CatalogMetaOnly: true,
					Size:            remoteInfo.Size(),
				},
			},
		}, true
	}

	r2, err := mgr.Enumerate(ctx, "k1", catalogQuery)
	testutil.FailErr(t, "catalog-only nested mount enumerate", err)
	if r2.FilesReused != 1 || r2.FilesVerified != 1 || r2.FilesScanned != 1 {
		t.Fatalf("catalog-only nested mount = reused=%d verified=%d scanned=%d, want 1/1/1",
			r2.FilesReused, r2.FilesVerified, r2.FilesScanned)
	}
	var names []string
	for _, row := range r2.Rows {
		names = append(names, row.Name)
	}
	if len(names) != 2 || names[0] != "LocalSym" || names[1] != "RemoteNew" {
		t.Fatalf("catalog-only nested mount rows = %v, want [LocalSym RemoteNew]", names)
	}
	foundNestedProbe := false
	for _, p := range probedPaths {
		if p == nestedFile {
			foundNestedProbe = true
			break
		}
	}
	if !foundNestedProbe {
		t.Fatalf("expected SharesKernelClock to probe nested mount path %q, probed=%v", nestedFile, probedPaths)
	}
}
