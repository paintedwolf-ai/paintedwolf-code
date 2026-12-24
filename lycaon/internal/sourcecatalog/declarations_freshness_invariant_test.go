package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// staticCatalogMetaIndex simulates a warm clean catalog whose DiscoverFiles
// emits only (size, mtime) prefixes (CatalogMetaOnly: true), matching
// cleanDeclIndex.DiscoverFiles in production.
type staticCatalogMetaIndex struct {
	instance uint64
	revision atomic.Uint64
	rootDir  string
	files    []string
}

func (s *staticCatalogMetaIndex) Instance() uint64 { return s.instance }
func (s *staticCatalogMetaIndex) Revision() uint64 { return s.revision.Load() }
func (s *staticCatalogMetaIndex) Close() error     { return nil }
func (s *staticCatalogMetaIndex) ValidateCoverage(context.Context) (uint64, uint64, bool) {
	return s.instance, s.revision.Load(), true
}

func (s *staticCatalogMetaIndex) DiscoverFiles(_ context.Context, subtree string) ([]declindex.DiscoveredFile, error) {
	out := make([]declindex.DiscoveredFile, 0, len(s.files))
	for _, rel := range s.files {
		if !declindex.PathInSubtree(rel, subtree) {
			continue
		}
		info, err := os.Lstat(filepath.Join(s.rootDir, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		out = append(out, declindex.DiscoveredFile{
			Path:            rel,
			RevisionKey:     declindex.CatalogMetaPrefix(info.Size(), info.ModTime()),
			CatalogMetaOnly: true,
			Size:            info.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// oracleAuthorizedDeclarations independently reads the authorized fixture files
// directly from disk (with optional draft overlays) without consulting
// sourcecatalog or declindex.
func oracleAuthorizedDeclarations(t *testing.T, rootDir string, scope FileScope, drafts map[string]string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(rootDir, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootDir, abs)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !scope.IncludeHidden && hiddenIndexPath(rel) {
			return nil
		}
		if scope.Audience != HumanAudience && agentMetadataPath(rel) {
			return nil
		}
		var content string
		if draft, ok := drafts[rel]; ok {
			content = draft
		} else {
			raw, readErr := os.ReadFile(abs)
			if readErr != nil {
				return readErr
			}
			content = string(raw)
		}
		for _, line := range strings.Split(content, "\n") {
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) >= 3 && fields[0] == "DECL" {
				names = append(names, fields[2])
			}
		}
		return nil
	})
	testutil.FailErr(t, "oracle walk", err)
	sort.Strings(names)
	return names
}

func rowNames(rows []declindex.DeclarationRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	sort.Strings(out)
	return out
}

type f19DeclHarness struct {
	rootDir         string
	storeDir        string
	target          string
	hidden          string
	origMod         time.Time
	rootID          string
	pinnedChanged   *atomic.Int64
	settles         *atomic.Bool // whether every later change would show
	onStamp         *atomic.Pointer[context.CancelFunc]
	maxFileBytes    int64
	ext             *stubDeclExtractor
	mgr             *declindex.Manager
	catIdx          *staticCatalogMetaIndex
	catalogMetaOnly bool
}

type testFloor bool

func (f testFloor) Settles(fspath.FileObservation) bool { return bool(f) }

func newF19DeclManager(storeDir string, pinnedChanged *atomic.Int64, settles *atomic.Bool, onStamp *atomic.Pointer[context.CancelFunc]) *declindex.Manager {
	return declindex.NewManager(declindex.Host{
		DirPath:     func() (string, error) { return storeDir, nil },
		ChangeFloor: func(*os.File) declindex.ChangeFloor { return testFloor(settles.Load()) },
		StampOf: func(info os.FileInfo) declindex.FileStamp {
			if hook := onStamp.Load(); hook != nil {
				(*hook)()
			}
			st := fileStampOf(info)
			if ts := pinnedChanged.Load(); ts != 0 {
				st.Changed = ts
			}
			return st
		},
		PathAllowed: func(rel string, s declindex.Scope) bool {
			if skippedIndexPath(rel) {
				return false
			}
			if !s.HumanAudience && agentMetadataPath(rel) {
				return false
			}
			if !s.IncludeHidden && hiddenIndexPath(rel) {
				return false
			}
			return true
		},
	})
}

func newF19DeclHarness(t *testing.T, catalogMetaOnly bool) *f19DeclHarness {
	t.Helper()
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	writeDeclFile(t, rootDir, "same.go", "DECL function AAAA\n")
	writeDeclFile(t, rootDir, ".hidden.go", "DECL function HID1\n")
	target := filepath.Join(rootDir, "same.go")
	hidden := filepath.Join(rootDir, ".hidden.go")

	origMod := time.Now().Add(-time.Hour).Truncate(time.Second)
	testutil.FailErr(t, "age target mtime", os.Chtimes(target, origMod, origMod))
	testutil.FailErr(t, "age hidden mtime", os.Chtimes(hidden, origMod, origMod))

	pinnedChanged, settles := &atomic.Int64{}, &atomic.Bool{}
	onStamp := &atomic.Pointer[context.CancelFunc]{}
	settles.Store(true)
	catIdx := &staticCatalogMetaIndex{
		instance: 1,
		rootDir:  rootDir,
		files:    []string{"same.go", ".hidden.go"},
	}
	catIdx.revision.Store(1)
	h := &f19DeclHarness{
		rootDir:         rootDir,
		storeDir:        storeDir,
		target:          target,
		hidden:          hidden,
		origMod:         origMod,
		rootID:          t.Name(),
		pinnedChanged:   pinnedChanged,
		settles:         settles,
		onStamp:         onStamp,
		ext:             &stubDeclExtractor{version: "f19-v1"},
		mgr:             newF19DeclManager(storeDir, pinnedChanged, settles, onStamp),
		catIdx:          catIdx,
		catalogMetaOnly: catalogMetaOnly,
	}
	t.Cleanup(func() {
		if h.mgr != nil {
			testutil.FailErr(t, "drain manager", h.mgr.Drain(context.Background()))
		}
	})
	return h
}

func (h *f19DeclHarness) reopenManager(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "drain old manager", h.mgr.Drain(t.Context()))
	h.mgr = newF19DeclManager(h.storeDir, h.pinnedChanged, h.settles, h.onStamp)
}

func (h *f19DeclHarness) query(t *testing.T, drafts map[string]string) declindex.DeclarationResult {
	t.Helper()
	res, err := h.enumerate(t.Context(), drafts)
	testutil.FailErr(t, "enumerate", err)
	return res
}

// opensDuring counts source files opened by one lookup.
func (h *f19DeclHarness) opensDuring(t *testing.T) int64 {
	t.Helper()
	opens := workcount.For("catalog_declaration_file_opens")
	before := opens.Count(h.rootID)
	h.assertMatchesOracle(t, "counted lookup", h.query(t, nil), nil)
	return opens.Count(h.rootID) - before
}

func (h *f19DeclHarness) enumerate(ctx context.Context, drafts map[string]string) (declindex.DeclarationResult, error) {
	agentScope := FileScope{Audience: AgentAudience, IncludeHidden: false}
	var overlay declindex.DeclarationDraftOverlay
	if len(drafts) > 0 {
		overlay = make(declindex.DeclarationDraftOverlay, len(drafts))
		for k, v := range drafts {
			overlay[k] = []byte(v)
		}
	}
	q := declindex.Query{
		ProjectID:    "p1",
		RootID:       h.rootID,
		MaxFileBytes: h.maxFileBytes,
		RootPath:     h.rootDir,
		Scope:        toDeclScope(agentScope),
		Drafts:       overlay,
		Extractor:    h.ext,
	}
	if h.catalogMetaOnly {
		h.catIdx.revision.Add(1)
		q.OpenCleanIndex = func(context.Context) (declindex.CleanIndex, bool) {
			return h.catIdx, true
		}
	}
	return h.mgr.Enumerate(ctx, "p1:r1", q)
}

func (h *f19DeclHarness) assertMatchesOracle(t *testing.T, label string, res declindex.DeclarationResult, drafts map[string]string) {
	t.Helper()
	agentScope := FileScope{Audience: AgentAudience, IncludeHidden: false}
	if res.Incomplete {
		t.Fatalf("%s incomplete: %+v", label, res)
	}
	if got, want := rowNames(res.Rows), oracleAuthorizedDeclarations(t, h.rootDir, agentScope, drafts); !slices.Equal(got, want) {
		t.Fatalf("%s rows = %v, want %v", label, got, want)
	}
}

func (h *f19DeclHarness) overwritePreservedMtime(t *testing.T, body string) {
	t.Helper()
	testutil.FailErr(t, "in-place overwrite", os.WriteFile(h.target, []byte(body), 0o644))
	testutil.FailErr(t, "preserve mtime", os.Chtimes(h.target, h.origMod, h.origMod))
}

func (h *f19DeclHarness) renameReplacePreservedMtime(t *testing.T, tmpName, body string) {
	t.Helper()
	tmp := filepath.Join(h.rootDir, tmpName)
	testutil.FailErr(t, "write tmp", os.WriteFile(tmp, []byte(body), 0o644))
	testutil.FailErr(t, "chtimes tmp", os.Chtimes(tmp, h.origMod, h.origMod))
	testutil.FailErr(t, "rename tmp", os.Rename(tmp, h.target))
}

func checkF19DeclarationMode(t *testing.T, catalogMetaOnly bool) {
	t.Helper()
	h := newF19DeclHarness(t, catalogMetaOnly)
	agedTick := time.Now().Add(-time.Hour).UnixNano()
	h.pinnedChanged.Store(agedTick)
	// Another program could change the file unseen, so rows stay provisional.
	h.settles.Store(false)

	// 1. Initial read matches independent oracle without tree walks under catalog-only discovery.
	r1 := h.query(t, nil)
	h.assertMatchesOracle(t, "initial", r1, nil)
	if catalogMetaOnly && r1.TreeWalks != 0 {
		t.Fatalf("catalog-only initial TreeWalks = %d, want 0", r1.TreeWalks)
	}

	// 2. Unchanged warm read reuses cached declarations with 0 extractor parses.
	callsBefore := h.ext.calls.Load()
	rUnchanged := h.query(t, nil)
	if rUnchanged.FilesScanned != 0 || h.ext.calls.Load() != callsBefore || rUnchanged.FilesReused != 1 {
		t.Fatalf("unchanged read = scanned:%d reused:%d callsDelta:%d, want 0/1/0",
			rUnchanged.FilesScanned, rUnchanged.FilesReused, h.ext.calls.Load()-callsBefore)
	}
	h.assertMatchesOracle(t, "unchanged", rUnchanged, nil)

	// 3. In-place overwrite by such a program with identical size, mtime, ctime, mode, dev and ino: the digest catches it.
	h.overwritePreservedMtime(t, "DECL function BBBB\n")
	r2 := h.query(t, nil)
	h.assertMatchesOracle(t, "after unseen in-place overwrite", r2, nil)
	if r2.FilesScanned < 1 {
		t.Fatalf("expected rescan after unseen overwrite, got FilesScanned=%d", r2.FilesScanned)
	}

	// 4. Manager reopen after identical-stamp in-place replacement (persisted content witness survives reopen).
	h.overwritePreservedMtime(t, "DECL function R1R1\n")
	h.reopenManager(t)
	rReopen := h.query(t, nil)
	h.assertMatchesOracle(t, "after manager reopen over identical-stamp replacement", rReopen, nil)
	if rReopen.FilesScanned < 1 {
		t.Fatalf("expected rescan after manager reopen over replacement, got FilesScanned=%d", rReopen.FilesScanned)
	}
	callsBefore = h.ext.calls.Load()
	rReopenWarm := h.query(t, nil)
	if rReopenWarm.FilesScanned != 0 || h.ext.calls.Load() != callsBefore || rReopenWarm.FilesReused != 1 {
		t.Fatalf("post-reopen warm read = scanned:%d reused:%d callsDelta:%d, want 0/1/0",
			rReopenWarm.FilesScanned, rReopenWarm.FilesReused, h.ext.calls.Load()-callsBefore)
	}

	// 5. Absent persisted content witness forces revalidation instead of false-fresh reuse.
	clearPersistedDigest(t, h)
	h.overwritePreservedMtime(t, "DECL function W1W1\n")
	rAbsentWitness := h.query(t, nil)
	h.assertMatchesOracle(t, "after absent content witness", rAbsentWitness, nil)

	// 6. Same-tick atomic rename replacement (new inode, same size, preserved mtime, same ctime, same mode).
	h.renameReplacePreservedMtime(t, ".tmp_f19", "DECL function CCCC\n")
	r3 := h.query(t, nil)
	h.assertMatchesOracle(t, "after same-tick atomic rename", r3, nil)
	if r3.FilesScanned < 1 {
		t.Fatalf("expected rescan after same-tick atomic rename, got FilesScanned=%d", r3.FilesScanned)
	}

	checkF19SingleScannerBeforePublish(t, h)
	checkF19CompetingPublication(t, h)
	checkF19IsolationDraftsAndRevocation(t, h)
}

// checkF19SingleScannerBeforePublish exercises a single scanner whose target
// file is overwritten in place with identical full metadata inside the
// beforePublish interval (with no competing scanner). The prepublication
// barrier must reject the stale row and digest so the initial consumer never
// receives stale PRE1, and the next query must observe POST and settle cleanly.
func checkF19SingleScannerBeforePublish(t *testing.T, h *f19DeclHarness) {
	t.Helper()
	h.overwritePreservedMtime(t, "DECL function PRE1\n")
	store, err := h.mgr.StoreFor("p1:r1", "p1", h.rootID, h.rootDir)
	testutil.FailErr(t, "store for single-scanner beforePublish", err)

	var replaced atomic.Bool
	store.SetBeforePublish(func(_ []string) {
		if replaced.CompareAndSwap(false, true) {
			h.overwritePreservedMtime(t, "DECL function POST\n")
		}
	})
	t.Cleanup(func() { store.SetBeforePublish(nil) })

	rFirst := h.query(t, nil)
	store.SetBeforePublish(nil)
	if !replaced.Load() {
		t.Fatal("single-scanner beforePublish hook did not execute")
	}
	firstNames := rowNames(rFirst.Rows)
	if slices.Contains(firstNames, "PRE1") {
		t.Fatalf("single-scanner beforePublish published stale PRE1: incomplete=%v reasons=%v rows=%v",
			rFirst.Incomplete, rFirst.IncompleteReasons, firstNames)
	}
	if !rFirst.Incomplete && !slices.Equal(firstNames, []string{"POST"}) {
		t.Fatalf("single-scanner beforePublish first answer = incomplete=%v reasons=%v rows=%v, want concurrent_modification uncertainty or [POST]",
			rFirst.Incomplete, rFirst.IncompleteReasons, firstNames)
	}
	if rFirst.Incomplete && !slices.Contains(rFirst.IncompleteReasons, "concurrent_modification") {
		t.Fatalf("single-scanner beforePublish incomplete reasons = %v, want concurrent_modification", rFirst.IncompleteReasons)
	}

	rRecovered := h.query(t, nil)
	h.assertMatchesOracle(t, "after single-scanner beforePublish recovery", rRecovered, nil)
	callsBefore := h.ext.calls.Load()
	rWarm := h.query(t, nil)
	h.assertMatchesOracle(t, "warm reuse after beforePublish recovery", rWarm, nil)
	if rWarm.FilesScanned != 0 || h.ext.calls.Load() != callsBefore || rWarm.FilesReused != 1 {
		t.Fatalf("post-beforePublish warm read = scanned:%d reused:%d callsDelta:%d, want 0/1/0",
			rWarm.FilesScanned, rWarm.FilesReused, h.ext.calls.Load()-callsBefore)
	}
}

func clearPersistedDigest(t *testing.T, h *f19DeclHarness) {
	t.Helper()
	store, err := h.mgr.StoreFor("p1:r1", "p1", h.rootID, h.rootDir)
	testutil.FailErr(t, "store for digest clear", err)
	dbFile := store.File()
	h.reopenManager(t)
	u := url.URL{Scheme: "file", Path: dbFile}
	db, err := catalogdb.OpenCatalog(u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	testutil.FailErr(t, "open decl db to clear digest", err)
	_, err = db.ExecContext(t.Context(), "UPDATE decl_files SET content_sha256='' WHERE path='same.go'")
	testutil.FailErr(t, "clear content_sha256", err)
	testutil.FailErr(t, "close decl db", db.Close())
}

// checkF19CompetingPublication deterministically interleaves an older scan
// paused at beforePublish with a newer scan over identical-metadata live bytes,
// verifying that the winning generation's rows and content digest remain bound
// together and never pair stale rows with a newer digest.
func checkF19CompetingPublication(t *testing.T, h *f19DeclHarness) {
	t.Helper()
	h.overwritePreservedMtime(t, "DECL function OLD1\n")
	store, err := h.mgr.StoreFor("p1:r1", "p1", h.rootID, h.rootDir)
	testutil.FailErr(t, "store for competing publication", err)

	paused := make(chan struct{})
	release := make(chan struct{})
	var hooked atomic.Bool
	store.SetBeforePublish(func(_ []string) {
		if hooked.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	})
	t.Cleanup(func() { store.SetBeforePublish(nil) })

	w1Done := make(chan declindex.DeclarationResult, 1)
	go func() {
		w1Done <- h.query(t, nil)
	}()
	<-paused

	// While Writer 1 holds OLD1 at beforePublish, replace in-place with NEW2
	// at identical full metadata and complete Writer 2.
	h.overwritePreservedMtime(t, "DECL function NEW2\n")
	r2 := h.query(t, nil)
	h.assertMatchesOracle(t, "competing writer 2", r2, nil)

	close(release)
	<-w1Done
	store.SetBeforePublish(nil)

	// After both writers settle, the persisted generation must serve NEW2 with
	// zero re-scans (proving rows and persisted content_sha256 both belong to NEW2).
	callsBefore := h.ext.calls.Load()
	rSettled := h.query(t, nil)
	h.assertMatchesOracle(t, "settled after competing publication", rSettled, nil)
	if rSettled.FilesScanned != 0 || h.ext.calls.Load() != callsBefore {
		t.Fatalf("settled competing publication rescanned: scanned=%d callsDelta=%d",
			rSettled.FilesScanned, h.ext.calls.Load()-callsBefore)
	}

	// A subsequent identical-metadata edit to NEW3 must still be detected.
	h.overwritePreservedMtime(t, "DECL function NEW3\n")
	rNext := h.query(t, nil)
	h.assertMatchesOracle(t, "post-competing replacement", rNext, nil)
}

func checkF19IsolationDraftsAndRevocation(t *testing.T, h *f19DeclHarness) {
	t.Helper()
	// Mutating only an excluded file (.hidden.go) cannot alter authorized agent output.
	testutil.FailErr(t, "replace excluded hidden", os.WriteFile(h.hidden, []byte("DECL function HID2\n"), 0o644))
	testutil.FailErr(t, "preserve hidden mtime", os.Chtimes(h.hidden, h.origMod, h.origMod))
	callsBefore := h.ext.calls.Load()
	rExcluded := h.query(t, nil)
	if rExcluded.FilesScanned != 0 || h.ext.calls.Load() != callsBefore {
		t.Fatalf("excluded-only edit caused scan: scanned=%d callsDelta=%d",
			rExcluded.FilesScanned, h.ext.calls.Load()-callsBefore)
	}
	h.assertMatchesOracle(t, "after excluded-only edit", rExcluded, nil)

	// Draft overlay shadows disk replacement; clearing draft reveals current disk replacement.
	drafts := map[string]string{"same.go": "DECL function DDDD\n"}
	h.assertMatchesOracle(t, "with draft", h.query(t, drafts), drafts)
	h.renameReplacePreservedMtime(t, ".tmp_f19_2", "DECL function EEEE\n")
	h.assertMatchesOracle(t, "after clearing draft over replacement", h.query(t, nil), nil)

	// Permission revocation fails closed even when CatalogMetaOnly still carries old (size, mtime).
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		h.pinnedChanged.Store(0)
		testutil.FailErr(t, "chmod 0000", os.Chmod(h.target, 0o000))
		t.Cleanup(func() { _ = os.Chmod(h.target, 0o644) })
		rRevoked := h.query(t, nil)
		hasReadFailure := slices.Contains(rRevoked.IncompleteReasons, "permission_denied") ||
			slices.Contains(rRevoked.IncompleteReasons, "parse_or_read_error")
		if !rRevoked.Incomplete || !hasReadFailure || len(rRevoked.Rows) != 0 {
			t.Fatalf("after permission revocation expected incomplete read failure with 0 rows, got incomplete=%v reasons=%v rows=%+v",
				rRevoked.Incomplete, rRevoked.IncompleteReasons, rRevoked.Rows)
		}
	}
}

// TestF19DeclarationConsumerObservesCurrentAuthorizedGeneration proves that
// declaration readers observe the current authorized source generation across
// cold root walks and warm catalog-only (CatalogMetaOnly) discovery, including
// identical-metadata in-place overwrites, manager reopens, absent content
// witnesses, same-tick atomic rename replacements, competing publications,
// excluded-file mutations, draft overlays, and permission revocations. It also
// proves which files a lookup opens.
func TestF19DeclarationConsumerObservesCurrentAuthorizedGeneration(t *testing.T) {
	t.Run("cold_walk", func(t *testing.T) {
		checkF19DeclarationMode(t, false)
	})
	t.Run("warm_catalog_meta_only", func(t *testing.T) {
		checkF19DeclarationMode(t, true)
	})
	for _, metaOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("settling/catalog_meta_only=%t", metaOnly), func(t *testing.T) {
			checkF19Settling(t, metaOnly)
		})
		t.Run(fmt.Sprintf("exchange/catalog_meta_only=%t", metaOnly), func(t *testing.T) {
			checkF19Exchange(t, metaOnly)
		})
	}
	t.Run("cancellation", checkF19CancellationBetweenFiles)
	t.Run("invalidations_and_restart", checkF19InvalidationsNeverDecide)
}

func (h *f19DeclHarness) addFiles(t *testing.T, count int, body string) {
	t.Helper()
	for i := range count {
		rel := fmt.Sprintf("extra%02d.go", i)
		writeDeclFile(t, h.rootDir, rel, body)
		h.catIdx.files = append(h.catIdx.files, rel)
	}
}

func checkF19Settling(t *testing.T, catalogMetaOnly bool) {
	h := newF19DeclHarness(t, catalogMetaOnly)
	h.addFiles(t, 2, "DECL function Extra\n")
	const files = 3
	opens := func(label string, want int64) {
		t.Helper()
		parses := h.ext.calls.Load()
		if got := h.opensDuring(t); got != want || h.ext.calls.Load() != parses {
			t.Fatalf("%s opened %d files and parsed %d, want %d and 0", label, got, h.ext.calls.Load()-parses, want)
		}
	}

	h.settles.Store(false)
	h.query(t, nil)
	opens("a later change could hide", files)
	opens("asked again", files)
	h.settles.Store(true)
	opens("settling", files)
	opens("settled", 0)
	h.reopenManager(t)
	opens("first lookup after a restart", 0)

	// The edited file is read, then read again just before publication.
	writeDeclFile(t, h.rootDir, "extra00.go", "DECL function ExtraEdited\n")
	if got := h.opensDuring(t); got != 2 {
		t.Fatalf("lookup after one edit opened files %d times, want 2 for the edited file", got)
	}
	opens("after the edit was stored", 0)

	// Bytes that cannot parse settle too. A timeout says nothing about the
	// bytes, so that file is parsed again.
	unusable := func(body string, wantOpens, wantParses int64) {
		t.Helper()
		lookup := func() {
			if res := h.query(t, nil); !res.Incomplete || res.FilesErrored != 1 {
				t.Fatalf("%q = %+v, want one error", body, res)
			}
		}
		writeDeclFile(t, h.rootDir, "extra01.go", body)
		lookup()
		counter := workcount.For("catalog_declaration_file_opens")
		opens, parses := counter.Count(h.rootID), h.ext.calls.Load()
		lookup()
		opens, parses = counter.Count(h.rootID)-opens, h.ext.calls.Load()-parses
		if opens != wantOpens || parses != wantParses {
			t.Fatalf("%q again: opened %d and parsed %d, want %d and %d", body, opens, parses, wantOpens, wantParses)
		}
	}
	unusable("BROKEN\n", 0, 0)
	unusable("TIMEOUT\n", 1, 1)

	// A settled oversized file is read again when the byte limit allows it.
	writeDeclFile(t, h.rootDir, "extra01.go", "DECL function Big\n"+strings.Repeat("// padding\n", 20))
	h.maxFileBytes = 64
	if res := h.query(t, nil); !slices.Contains(res.IncompleteReasons, "file_oversized") {
		t.Fatalf("small limit = %+v, want an oversized file", res)
	}
	h.maxFileBytes = 0
	h.assertMatchesOracle(t, "after the limit rose", h.query(t, nil), nil)
}

// Some file systems keep every time of two files that change places, so only
// the file number at each path tells them apart.
func checkF19Exchange(t *testing.T, catalogMetaOnly bool) {
	h := newF19DeclHarness(t, catalogMetaOnly)
	h.pinnedChanged.Store(h.origMod.UnixNano())
	h.addFiles(t, 1, "DECL function BBBB\n")
	other := filepath.Join(h.rootDir, "extra00.go")
	testutil.FailErr(t, "age other file", os.Chtimes(other, h.origMod, h.origMod))
	expect := func(want map[string]string) {
		t.Helper()
		got := map[string]string{}
		for _, row := range h.query(t, nil).Rows {
			got[row.Path] = row.Name
		}
		if !maps.Equal(got, want) {
			t.Fatalf("declarations = %v, want %v", got, want)
		}
	}
	expect(map[string]string{"same.go": "AAAA", "extra00.go": "BBBB"})
	if opened := h.opensDuring(t); opened != 0 {
		t.Fatalf("opened %d settled files", opened)
	}

	aside := filepath.Join(t.TempDir(), "aside")
	testutil.FailErr(t, "move aside", os.Rename(h.target, aside))
	testutil.FailErr(t, "move other", os.Rename(other, h.target))
	testutil.FailErr(t, "move back", os.Rename(aside, other))
	expect(map[string]string{"same.go": "BBBB", "extra00.go": "AAAA"})
}

func checkF19CancellationBetweenFiles(t *testing.T) {
	h := newF19DeclHarness(t, true)
	const extra = 200
	h.addFiles(t, extra, "DECL function Extra\n")
	h.settles.Store(false)
	h.query(t, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.onStamp.Store(&cancel)
	opens := workcount.For("catalog_declaration_file_opens")
	before := opens.Count(h.rootID)
	_, err := h.enumerate(ctx, nil)
	h.onStamp.Store(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup = %v", err)
	}
	if got := opens.Count(h.rootID) - before; got >= extra {
		t.Fatalf("cancelled lookup opened %d of %d files", got, extra+1)
	}
}

// checkF19InvalidationsNeverDecide shows that only a file's own state decides
// whether it is read again, however many invalidations a store counted before
// and after it was closed and opened.
func checkF19InvalidationsNeverDecide(t *testing.T) {
	for _, before := range []int{0, 3} {
		for _, after := range []int{0, 1} {
			for _, edit := range []bool{false, true} {
				t.Run(fmt.Sprintf("before=%d/after=%d/edit=%t", before, after, edit), func(t *testing.T) {
					h := newF19DeclHarness(t, false)
					h.addFiles(t, 1, "DECL function Extra\n")
					invalidate := func(times int) {
						for range times {
							h.mgr.Invalidate(func(string) bool { return true })
						}
					}
					h.query(t, nil)
					invalidate(before)
					h.overwritePreservedMtime(t, "DECL function LATE\n")
					h.query(t, nil)

					h.reopenManager(t)
					h.query(t, nil)
					want := int64(0)
					if edit {
						h.renameReplacePreservedMtime(t, ".tmp_restart", "DECL function EDIT\n")
						want = 1
					}
					invalidate(after)
					parses := h.ext.calls.Load()
					h.assertMatchesOracle(t, "after restart", h.query(t, nil), nil)
					if got := h.ext.calls.Load() - parses; got != want {
						t.Fatalf("parsed %d files, want %d", got, want)
					}
				})
			}
		}
	}
}
