package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

type stubDeclExtractor struct {
	version string
	calls   atomic.Int64
	extract func(ctx context.Context, relPath string, content []byte) DeclarationExtraction
}

func (e *stubDeclExtractor) ParserVersion() string { return e.version }

func (e *stubDeclExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) DeclarationExtraction {
	e.calls.Add(1)
	if e.extract != nil {
		return e.extract(ctx, relPath, content)
	}
	var decls []ExtractedDeclaration
	lines := strings.Split(string(content), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "DECL ") {
			parts := strings.Fields(trimmed)
			if len(parts) >= 3 {
				decls = append(decls, ExtractedDeclaration{
					Kind:    parts[1],
					Name:    parts[2],
					Line:    i + 1,
					Ordinal: len(decls),
				})
			}
		} else if strings.HasPrefix(trimmed, "BROKEN") {
			return DeclarationExtraction{
				Supported:    true,
				Partial:      true,
				Declarations: decls,
				Err:          errors.New("syntax error"),
			}
		}
	}
	return DeclarationExtraction{
		Supported:    true,
		Declarations: decls,
	}
}

func newTestDeclCatalog(t *testing.T) *Catalog {
	t.Helper()
	cat := New()
	cat.Trees.treeDir = t.TempDir()
	t.Cleanup(func() {
		_ = cat.Drain(context.Background())
	})
	return cat
}

func writeDeclFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(content), 0o644))
}

func TestDeclarationsExactPrefixOrderAndZeroWarmOpens(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}

	writeDeclFile(t, rootDir, "b.go", "DECL function Alpha\nDECL heading IgnoredHeading\nDECL constant a\n")
	writeDeclFile(t, rootDir, "a.go", "DECL type Alpha\nDECL function Alpha\nDECL function AlphaBeta\nDECL function alphaLower\n")

	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	// Cold enumeration scans both files.
	cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Extractor: ext,
	})
	testutil.FailErr(t, "cold enumerate", err)
	if cold.Incomplete || cold.FilesScanned != 2 || cold.FilesReused != 0 {
		t.Fatalf("cold stats = %+v, want complete with 2 scanned, 0 reused", cold)
	}
	// Verify synthetic headings are excluded and canonical order holds:
	// unsigned name bytes, path bytes, line, kind, ordinal.
	wantOrder := []string{
		"Alpha:a.go:1:type:0",
		"Alpha:a.go:2:function:1",
		"Alpha:b.go:1:function:0",
		"AlphaBeta:a.go:3:function:2",
		"a:b.go:3:constant:2",
		"alphaLower:a.go:4:function:3",
	}
	var gotOrder []string
	for _, r := range cold.Rows {
		gotOrder = append(gotOrder, fmt.Sprintf("%s:%s:%d:%s:%d", r.Name, r.Path, r.Line, r.Kind, r.Ordinal))
	}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("order mismatch:\ngot  %v\nwant %v", gotOrder, wantOrder)
	}

	// Warm exact lookup must open ZERO files.
	callsBefore := ext.calls.Load()
	warmExact, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Name:      "Alpha",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm exact", err)
	if warmExact.FilesScanned != 0 || warmExact.FilesReused != 2 || ext.calls.Load() != callsBefore {
		t.Fatalf("warm exact opened files: scanned=%d reused=%d callsDelta=%d",
			warmExact.FilesScanned, warmExact.FilesReused, ext.calls.Load()-callsBefore)
	}
	if len(warmExact.Rows) != 3 {
		t.Fatalf("warm exact rows = %d, want 3", len(warmExact.Rows))
	}

	// Warm case-insensitive prefix lookup must also open ZERO files.
	warmPrefix, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Prefix:    "ALPHA",
		FoldCase:  true,
		Extractor: ext,
	})
	testutil.FailErr(t, "warm prefix", err)
	if warmPrefix.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("warm prefix opened files: scanned=%d callsDelta=%d", warmPrefix.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(warmPrefix.Rows) != 5 {
		t.Fatalf("warm prefix rows = %d, want 5", len(warmPrefix.Rows))
	}
}

func TestDeclarationsAtomicEditRenameDeleteAndPartialError(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "one.go", "DECL function OldName\n")
	writeDeclFile(t, rootDir, "two.go", "DECL function KeepMe\n")

	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial", err)
	if len(res.Rows) != 2 {
		t.Fatalf("initial rows = %d, want 2", len(res.Rows))
	}

	// Edit one.go, rename two.go -> two_renamed.go, add broken.go.
	writeDeclFile(t, rootDir, "one.go", "DECL function NewName\nDECL function ExtraName\n")
	future := time.Now().Add(2 * time.Second)
	testutil.FailErr(t, "advance one.go mtime", os.Chtimes(filepath.Join(rootDir, "one.go"), future, future))
	testutil.FailErr(t, "rename", os.Rename(filepath.Join(rootDir, "two.go"), filepath.Join(rootDir, "two_renamed.go")))
	writeDeclFile(t, rootDir, "broken.go", "DECL function PartialSym\nBROKEN\n")

	res, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after edit/rename/broken", err)
	if !res.Incomplete || res.FilesErrored != 1 || len(res.Errors) != 1 || res.Errors[0].Path != "broken.go" {
		t.Fatalf("expected incomplete error for broken.go, got incomplete=%v errored=%d errors=%+v", res.Incomplete, res.FilesErrored, res.Errors)
	}
	// PartialSym from broken.go MUST NOT be persisted; OldName and two.go tombstoned.
	for _, r := range res.Rows {
		if r.Name == "OldName" || r.Name == "PartialSym" || r.Path == "two.go" {
			t.Fatalf("unexpected stale or partial row: %+v", r)
		}
	}
	if len(res.Rows) != 3 {
		t.Fatalf("rows = %+v, want 3 (ExtraName, KeepMe, NewName)", res.Rows)
	}

	// Delete broken.go -> inventory becomes complete again.
	testutil.FailErr(t, "remove broken.go", os.Remove(filepath.Join(rootDir, "broken.go")))
	res, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after delete", err)
	if res.Incomplete || res.FilesErrored != 0 {
		t.Fatalf("expected complete after removing broken.go, got incomplete=%v errored=%d", res.Incomplete, res.FilesErrored)
	}
}

func TestDeclarationsCancellationRetainsCompletedWork(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}

	const totalFiles = 20
	for i := range totalFiles {
		writeDeclFile(t, rootDir, fmt.Sprintf("f_%02d.go", i), fmt.Sprintf("DECL function Sym_%02d\n", i))
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	var seen atomic.Int64
	ext := &stubDeclExtractor{
		version: "test-v1",
		extract: func(ctx context.Context, relPath string, content []byte) DeclarationExtraction {
			n := seen.Add(1)
			if n == 7 {
				cancel()
			}
			return (&stubDeclExtractor{version: "test-v1"}).ExtractDeclarations(ctx, relPath, content)
		},
	}

	_, err := cat.Trees.EnumerateDeclarations(cancelCtx, DeclarationQuery{
		ProjectID:        "p1",
		Root:             root,
		Extractor:        ext,
		MaxFilesPerBatch: 3,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	// Resume with a fresh context: completed files from before cancellation must be reused!
	ext2 := &stubDeclExtractor{version: "test-v1"}
	res, err := cat.Trees.EnumerateDeclarations(context.Background(), DeclarationQuery{
		ProjectID:        "p1",
		Root:             root,
		Extractor:        ext2,
		MaxFilesPerBatch: 3,
	})
	testutil.FailErr(t, "resumed enumerate", err)
	if res.Incomplete || len(res.Rows) != totalFiles {
		t.Fatalf("resumed rows=%d incomplete=%v, want %d complete", len(res.Rows), res.Incomplete, totalFiles)
	}
	if res.FilesReused < 6 {
		t.Fatalf("FilesReused = %d, want >= 6 retained across cancellation", res.FilesReused)
	}
	if res.FilesScanned != totalFiles-res.FilesReused {
		t.Fatalf("FilesScanned=%d FilesReused=%d total=%d", res.FilesScanned, res.FilesReused, totalFiles)
	}
}

func TestDeclarationsSessionDraftOverlayIsolation(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "svc.go", "DECL function DiskName\n")

	// Warm persistent store.
	base, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "warm", err)
	if len(base.Rows) != 1 || base.Rows[0].Name != "DiskName" || base.Rows[0].Line != 1 {
		t.Fatalf("base rows = %+v", base.Rows)
	}

	// Session A has an unsaved rename + line insertion + new unsaved file.
	sessionA, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Extractor: ext,
		Drafts: DeclarationDraftOverlay{
			"svc.go": []byte("\n\nDECL function DraftRenamed\n"),
			"new.go": []byte("DECL type UnsavedType\n"),
		},
	})
	testutil.FailErr(t, "session A", err)
	if len(sessionA.Rows) != 2 {
		t.Fatalf("session A rows = %+v, want 2", sessionA.Rows)
	}
	if sessionA.Rows[0].Name != "DraftRenamed" || sessionA.Rows[0].Line != 3 || !sessionA.Rows[0].FromDraft {
		t.Fatalf("session A row 0 = %+v, want DraftRenamed@3 FromDraft=true", sessionA.Rows[0])
	}
	if sessionA.Rows[1].Name != "UnsavedType" || sessionA.Rows[1].Path != "new.go" || !sessionA.Rows[1].FromDraft {
		t.Fatalf("session A row 1 = %+v, want UnsavedType@new.go FromDraft=true", sessionA.Rows[1])
	}

	// Session B (no drafts) must still see ONLY disk rows and zero draft leaks.
	sessionB, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Extractor: ext,
	})
	testutil.FailErr(t, "session B", err)
	if len(sessionB.Rows) != 1 || sessionB.Rows[0].Name != "DiskName" || sessionB.Rows[0].FromDraft {
		t.Fatalf("session B leaked draft or lost disk row: %+v", sessionB.Rows)
	}
}

func TestDeclarationsParserVersionUpgradeDiscardsStaleRows(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "a.go", "DECL function Foo\n")

	extV1 := &stubDeclExtractor{version: "parser-v1"}
	r1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: extV1})
	testutil.FailErr(t, "v1", err)
	if r1.ParserVersion != "parser-v1" || r1.FilesScanned != 1 || len(r1.Rows) != 1 {
		t.Fatalf("v1 result = %+v", r1)
	}

	// Upgrade to parser-v2 that extracts an additional symbol: stale v1 rows must be discarded and rebuilt.
	extV2 := &stubDeclExtractor{
		version: "parser-v2",
		extract: func(ctx context.Context, relPath string, content []byte) DeclarationExtraction {
			return DeclarationExtraction{
				Supported: true,
				Declarations: []ExtractedDeclaration{
					{Name: "FooV2", Kind: "function", Line: 1, Ordinal: 0},
				},
			}
		},
	}
	r2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: extV2})
	testutil.FailErr(t, "v2", err)
	if r2.ParserVersion != "parser-v2" || r2.FilesScanned != 1 || r2.FilesReused != 0 {
		t.Fatalf("v2 stats = %+v, want 1 scanned, 0 reused", r2)
	}
	if len(r2.Rows) != 1 || r2.Rows[0].Name != "FooV2" {
		t.Fatalf("v2 rows = %+v, want only FooV2", r2.Rows)
	}
}

func TestDeclarationsBackgroundWarmCoalescing(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "bg.go", "DECL function BackgroundSym\n")

	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	// Multiple concurrent WarmDeclarations calls coalesce cleanly.
	cat.Trees.WarmDeclarations(ctx, "p1", root, FileScope{}, ext)
	cat.Trees.WarmDeclarations(ctx, "p1", root, FileScope{}, ext)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1",
			Root:      root,
			Extractor: ext,
			WarmOnly:  true,
		})
		testutil.FailErr(t, "warm poll", err)
		if !res.Incomplete && len(res.Rows) == 1 && res.Rows[0].Name == "BackgroundSym" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("background warm did not complete before deadline")
}

func TestDeclarationsSubseqAbbreviationsUnicodeAndDraftOverlay(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "unicode.go", "DECL function CaféHandler\nDECL function ΩmegaRunner\nDECL function ParseConfig\nDECL function OtherFunc\n")

	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	warm, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "warm unicode", err)
	if warm.Incomplete || len(warm.Rows) != 4 {
		t.Fatalf("warm rows = %+v, want 4", warm.Rows)
	}

	// Noncontiguous abbreviation subsequence ("pc", "ParseCfg") matches ParseConfig.
	for _, q := range []string{"pc", "ParseCfg"} {
		res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: ext,
			Subseq: q, FoldCase: true,
		})
		testutil.FailErr(t, "subseq "+q, err)
		if len(res.Rows) != 1 || res.Rows[0].Name != "ParseConfig" {
			t.Fatalf("subseq %q = %+v, want [ParseConfig]", q, res.Rows)
		}
	}

	// Case-insensitive Unicode Subseq matches CaféHandler and ΩmegaRunner.
	resFold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: "café", FoldCase: true,
	})
	testutil.FailErr(t, "fold subseq café", err)
	if len(resFold.Rows) != 1 || resFold.Rows[0].Name != "CaféHandler" {
		t.Fatalf("fold subseq café = %+v, want [CaféHandler]", resFold.Rows)
	}

	resGreek, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: "ωmega", FoldCase: true,
	})
	testutil.FailErr(t, "fold subseq ωmega", err)
	if len(resGreek.Rows) != 1 || resGreek.Rows[0].Name != "ΩmegaRunner" {
		t.Fatalf("fold subseq ωmega = %+v, want [ΩmegaRunner]", resGreek.Rows)
	}

	// Case-sensitive Subseq distinguishes case.
	resExactCase, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: "café", FoldCase: false,
	})
	testutil.FailErr(t, "case-sensitive subseq café", err)
	if len(resExactCase.Rows) != 0 {
		t.Fatalf("case-sensitive subseq café = %+v, want empty", resExactCase.Rows)
	}

	// Draft overlay shadows persisted rows and respects Subseq + FoldCase.
	resDraft, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: "pc", FoldCase: true,
		Drafts: DeclarationDraftOverlay{
			"unicode.go": []byte("DECL function DraftParseConfig\n"),
		},
	})
	testutil.FailErr(t, "draft subseq pc", err)
	if len(resDraft.Rows) != 1 || resDraft.Rows[0].Name != "DraftParseConfig" || !resDraft.Rows[0].FromDraft {
		t.Fatalf("draft subseq pc = %+v, want [DraftParseConfig FromDraft=true]", resDraft.Rows)
	}

	// Pathological repeated-character name + query must remain strictly linear
	// (no wildcard backtracking blowup).
	longName := strings.Repeat("a", 200) + "b"
	writeDeclFile(t, rootDir, "repeat.go", "DECL function "+longName+"\n")
	_, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "warm repeat", err)
	t0 := time.Now()
	resMiss, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: strings.Repeat("a", 32) + "z", FoldCase: true,
	})
	testutil.FailErr(t, "repeat subseq miss", err)
	if len(resMiss.Rows) != 0 {
		t.Fatalf("expected 0 hits for repeated-char mismatch, got %+v", resMiss.Rows)
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Second {
		t.Fatalf("repeated-character Subseq took %v (expected linear time)", elapsed)
	}
}

type versionedDeclExtractor struct {
	version string
	suffix  string
}

func (e *versionedDeclExtractor) ParserVersion() string { return e.version }

func (e *versionedDeclExtractor) ExtractDeclarations(_ context.Context, _ string, content []byte) DeclarationExtraction {
	base := (&stubDeclExtractor{version: e.version}).ExtractDeclarations(context.Background(), "", content)
	for i := range base.Declarations {
		base.Declarations[i].Name += e.suffix
	}
	return base
}

func TestDeclarationStorePoolParserSwitchAndCanceledRetirement(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")

	extV1 := &versionedDeclExtractor{version: "v1", suffix: "_V1"}
	res1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV1,
	})
	testutil.FailErr(t, "enumerate v1", err)
	if res1.ParserVersion != "v1" || len(res1.Rows) != 1 || res1.Rows[0].Name != "Alpha_V1" {
		t.Fatalf("unexpected v1 result: %+v", res1)
	}

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "declarationStoreFor", err)

	// 1. Overlapping v1 lease + v2 parser switch: v2 MUST wait until the active
	// v1 lease releases and MUST NOT reset the DB while v1 is still reading.
	dbV1, metaV1, releaseV1, err := store.acquireDB(ctx, "v1")
	testutil.FailErr(t, "acquire v1 lease", err)
	if metaV1.parserVersion != "v1" {
		releaseV1()
		t.Fatalf("metaV1.parserVersion = %q, want v1", metaV1.parserVersion)
	}

	extV2 := &versionedDeclExtractor{version: "v2", suffix: "_V2"}
	v2Done := make(chan DeclarationResult, 1)
	v2ErrCh := make(chan error, 1)
	go func() {
		r, e := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: extV2,
		})
		v2ErrCh <- e
		v2Done <- r
	}()

	// Wait deterministically until the v2 caller has registered on dbIdle.
	testutil.WaitFor(t, "v2 caller waiting on active v1 lease", func() bool {
		store.dbMu.Lock()
		waiting := store.dbIdle != nil
		store.dbMu.Unlock()
		return waiting
	})

	// While v1 lease is held, v1 rows and metadata must remain completely intact.
	var nameWhileHeld string
	testutil.FailErr(t, "query v1 row under lease", dbV1.QueryRowContext(ctx, "SELECT name FROM decl_rows").Scan(&nameWhileHeld))
	if nameWhileHeld != "Alpha_V1" {
		releaseV1()
		t.Fatalf("v1 row altered while lease held: got %q, want Alpha_V1", nameWhileHeld)
	}
	releaseV1()

	testutil.FailErr(t, "enumerate v2 after v1 release", <-v2ErrCh)
	res2 := <-v2Done
	if res2.ParserVersion != "v2" || len(res2.Rows) != 1 || res2.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected v2 result: %+v", res2)
	}

	// 2. Overlapping foreground reader during releaseDeclarationRoot with an
	// already-canceled caller context: retirement must wait for the reader,
	// close the pooled DB, remove DB files, and allow clean root reuse.
	_, _, releaseReader, err := store.acquireDB(ctx, "v2")
	testutil.FailErr(t, "acquire foreground reader lease", err)

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	retireDone := make(chan struct{})
	go func() {
		cat.Trees.releaseDeclarationRoot(canceledCtx, rootDir)
		close(retireDone)
	}()

	testutil.WaitFor(t, "retirement waiting for active foreground reader", func() bool {
		store.dbMu.Lock()
		waiting := store.isRetired() && store.isRetiring() && store.dbIdle != nil
		store.dbMu.Unlock()
		return waiting
	})
	// Concurrent same-key lookup during active retirement must stay fenced and
	// MUST NOT register a duplicate store or race the unlinking files.
	if _, fenceErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV2,
	}); !errors.Is(fenceErr, pagedview.ErrExpired) {
		releaseReader()
		t.Fatalf("expected pagedview.ErrExpired for concurrent same-key lookup during retirement, got %v", fenceErr)
	}
	if _, statErr := os.Stat(store.file); statErr != nil {
		releaseReader()
		t.Fatalf("expected DB file to remain present while foreground reader holds lease, statErr=%v", statErr)
	}
	releaseReader()
	<-retireDone

	store.dbMu.Lock()
	dbAfterRetire := store.db
	store.dbMu.Unlock()
	if dbAfterRetire != nil {
		t.Fatal("expected retired declarationStore to close pooled DB even with canceled caller ctx")
	}
	if _, statErr := os.Stat(store.file); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected retired declaration DB file removed, statErr=%v", statErr)
	}
	if _, _, _, err := store.acquireDB(ctx, "v2"); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("expected pagedview.ErrExpired on retired store, got %v", err)
	}

	// Root reuse after retirement must cleanly create a fresh store.
	resReused, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV2,
	})
	testutil.FailErr(t, "enumerate after root reuse", err)
	if len(resReused.Rows) != 1 || resReused.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected reused root result: %+v", resReused)
	}

	// 3. Concurrent FenceBindings and EnumerateDeclarations must be race-free
	// and never deadlock.
	var fenceWG sync.WaitGroup
	fenceWG.Add(2)
	go func() {
		defer fenceWG.Done()
		for range 8 {
			rel, fErr := cat.Trees.FenceBindings(ctx, "p1", []string{rootDir})
			if fErr == nil && rel != nil {
				rel()
			}
		}
	}()
	go func() {
		defer fenceWG.Done()
		for range 8 {
			_, _ = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
				ProjectID: "p1", Root: root, Extractor: extV2,
			})
		}
	}()
	fenceWG.Wait()
}

func TestDeclarationStoreSuspendToReleaseUnlinkEscalation(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")
	extV2 := &versionedDeclExtractor{version: "v2", suffix: "_V2"}
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV2,
	})
	testutil.FailErr(t, "enumerate initial", err)

	// Overlapping SuspendProjectStores (unlink=false) followed by
	// ReleaseTreeRoot (unlink=true) while a reader holds a lease must preserve
	// the stronger unlink request before releasing the lookup fence.
	store2, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	_, _, releaseLease2, err := store2.acquireDB(ctx, "v2")
	testutil.FailErr(t, "acquire lease2", err)

	suspendDone := make(chan struct{})
	go func() {
		cat.Trees.SuspendProjectStores("p1")
		close(suspendDone)
	}()
	testutil.WaitFor(t, "suspend waiting on lease2", func() bool {
		store2.dbMu.Lock()
		waiting := store2.isRetiring() && store2.dbIdle != nil
		store2.dbMu.Unlock()
		return waiting
	})

	releaseDone := make(chan error, 1)
	go func() {
		releaseDone <- cat.Trees.ReleaseTreeRoot(ctx, rootDir)
	}()
	testutil.WaitFor(t, "release escalated retireUnlink", func() bool {
		store2.mu.Lock()
		escalated := store2.retireUnlink
		store2.mu.Unlock()
		return escalated
	})
	releaseLease2()
	<-suspendDone
	testutil.FailErr(t, "join escalated ReleaseTreeRoot", <-releaseDone)
	if _, statErr := os.Stat(store2.file); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected DB file unlinked after suspend->release overlap, statErr=%v", statErr)
	}
}
