package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

type stubDeclExtractor struct {
	version string
	calls   atomic.Int64
	extract func(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction
	// afterRead runs once a file's bytes are read, before its declarations
	// are checked again and published.
	afterRead func(relPath string)
}

func (e *stubDeclExtractor) ParserVersion() string { return e.version }

func (e *stubDeclExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	e.calls.Add(1)
	if e.afterRead != nil {
		e.afterRead(relPath)
	}
	if e.extract != nil {
		return e.extract(ctx, relPath, content)
	}
	var decls []declindex.ExtractedDeclaration
	lines := strings.Split(string(content), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "DECL ") {
			parts := strings.Fields(trimmed)
			if len(parts) >= 3 {
				decls = append(decls, declindex.ExtractedDeclaration{
					Kind:    parts[1],
					Name:    parts[2],
					Line:    i + 1,
					Ordinal: len(decls),
				})
			}
		} else if strings.HasPrefix(trimmed, "BROKEN") {
			return declindex.DeclarationExtraction{
				Supported:    true,
				Partial:      true,
				Declarations: decls,
				Err:          errors.New("syntax error"),
			}
		}
	}
	return declindex.DeclarationExtraction{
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
		extract: func(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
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
		Drafts: declindex.DeclarationDraftOverlay{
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
		extract: func(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
			return declindex.DeclarationExtraction{
				Supported: true,
				Declarations: []declindex.ExtractedDeclaration{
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

// A warm-only caller has its own live search to fall back on, so it must never
// wait for a walk of a folder the catalog cannot vouch for.
func TestDeclarationsWarmOnlyNeverWalksAnUnprovenFolder(t *testing.T) {
	cat := newTestDeclCatalog(t)
	root := Root{ID: "r-unproven", Path: t.TempDir()}
	writeDeclFile(t, root.Path, "a.go", "DECL function Held\n")
	q := DeclarationQuery{ProjectID: "p1", Root: root, Extractor: &stubDeclExtractor{version: "test-v1"}}
	walked, err := cat.Trees.EnumerateDeclarations(t.Context(), q)
	testutil.FailErr(t, "fill the inventory", err)
	if walked.TreeWalks != 1 || len(walked.Rows) != 1 {
		t.Fatalf("filling = %+v, want one walk and one row", walked)
	}
	q.WarmOnly = true
	walks := workcount.For("catalog_declaration_tree_walks")
	before := walks.Count(root.ID)
	held, err := cat.Trees.EnumerateDeclarations(t.Context(), q)
	testutil.FailErr(t, "warm only", err)
	if !held.Incomplete || len(held.Rows) != 0 || walks.Count(root.ID) != before {
		t.Fatalf("warm only = %+v, want no answer and no walk", held)
	}
}

func TestDeclarationsBackgroundWarmCoalescing(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r1")
	writeDeclFile(t, root.Path, "bg.go", "DECL function BackgroundSym\n")
	startWatch()

	ctx := t.Context()
	started := make(chan (<-chan struct{}), 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	parse := &stubDeclExtractor{version: "test-v1"}
	ext := &stubDeclExtractor{version: parse.version}
	var first sync.Once
	ext.extract = func(run context.Context, path string, data []byte) declindex.DeclarationExtraction {
		// The catalog has no broker. The manager cancels the worker context
		// under the store lock after clearing the warming state.
		first.Do(func() { started <- run.Done() })
		select {
		case <-release:
			return parse.ExtractDeclarations(run, path, data)
		case <-run.Done():
			return declindex.DeclarationExtraction{Err: run.Err()}
		}
	}
	cat.Trees.WarmDeclarations(ctx, "p1", root, FileScope{}, ext)
	done := testutil.Receive(t, "initial background extraction", started)
	cat.Trees.WarmDeclarations(ctx, "p1", root, FileScope{}, ext)
	q := DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext, WarmOnly: true}
	pending, err := cat.Trees.EnumerateDeclarations(ctx, q)
	testutil.FailErr(t, "warm while extracting", err)
	if !pending.Incomplete || !slices.Contains(pending.IncompleteReasons, declindex.ReasonWarming) || len(pending.Rows) != 0 || pending.FilesScanned != 0 {
		t.Fatalf("warm query exposed in-flight work: %+v", pending)
	}

	unblock()
	testutil.AwaitClosed(t, "background publication", done)
	res, err := cat.Trees.EnumerateDeclarations(ctx, q)
	testutil.FailErr(t, "completed warm", err)
	if res.Incomplete || len(res.Rows) != 1 || res.Rows[0].Name != "BackgroundSym" || res.FilesScanned != 0 || ext.calls.Load() != 1 {
		t.Fatalf("warm result = %+v, extractions = %d", res, ext.calls.Load())
	}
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
		Drafts: declindex.DeclarationDraftOverlay{
			"unicode.go": []byte("DECL function DraftParseConfig\n"),
		},
	})
	testutil.FailErr(t, "draft subseq pc", err)
	if len(resDraft.Rows) != 1 || resDraft.Rows[0].Name != "DraftParseConfig" || !resDraft.Rows[0].FromDraft {
		t.Fatalf("draft subseq pc = %+v, want [DraftParseConfig FromDraft=true]", resDraft.Rows)
	}

	// Pathological repeated-character name + query must remain strictly linear
	// in measured rune steps (no wildcard backtracking blowup).
	longName := strings.Repeat("a", 200) + "b"
	writeDeclFile(t, rootDir, "repeat.go", "DECL function "+longName+"\n")
	_, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "warm repeat", err)
	resMiss, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: strings.Repeat("a", 32) + "z", FoldCase: true,
	})
	testutil.FailErr(t, "repeat subseq miss", err)
	if len(resMiss.Rows) != 0 || resMiss.FilesScanned != 0 {
		t.Fatalf("expected 0 hits and 0 warm scans for repeated-char mismatch, got rows=%+v scanned=%d", resMiss.Rows, resMiss.FilesScanned)
	}
	if resMiss.SubseqSteps > int64(len(longName)) {
		t.Fatalf("repeated-character Subseq mismatch took %d steps, want <= %d (linear)", resMiss.SubseqSteps, len(longName))
	}
	// Ordering-miss query passes the distinct-rune SQL prefilter (both 'a' and 'b'
	// exist in longName) and must exercise runeSubseqMatchSteps in positive linear work.
	resOrderMiss, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: strings.Repeat("a", 32) + "ba", FoldCase: true,
	})
	testutil.FailErr(t, "repeat subseq ordering miss", err)
	if len(resOrderMiss.Rows) != 0 || resOrderMiss.FilesScanned != 0 {
		t.Fatalf("expected 0 hits and 0 warm scans for ordering mismatch, got rows=%+v scanned=%d", resOrderMiss.Rows, resOrderMiss.FilesScanned)
	}
	if resOrderMiss.SubseqSteps == 0 || resOrderMiss.SubseqSteps > int64(len(longName)) {
		t.Fatalf("repeated-character Subseq ordering miss took %d steps, want 1..%d (linear)", resOrderMiss.SubseqSteps, len(longName))
	}
	resHit, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
		Subseq: strings.Repeat("a", 32) + "b", FoldCase: true,
	})
	testutil.FailErr(t, "repeat subseq hit", err)
	if len(resHit.Rows) != 1 || resHit.Rows[0].Name != longName || resHit.FilesScanned != 0 {
		t.Fatalf("repeat subseq hit: rows=%+v scanned=%d, want [%s] scanned=0", resHit.Rows, resHit.FilesScanned, longName)
	}
	if resHit.SubseqSteps == 0 || resHit.SubseqSteps > int64(len(longName)) {
		t.Fatalf("repeated-character Subseq hit took %d steps, want 1..%d (linear)", resHit.SubseqSteps, len(longName))
	}
}

type versionedDeclExtractor struct {
	version string
	suffix  string
}

func (e *versionedDeclExtractor) ParserVersion() string { return e.version }

func (e *versionedDeclExtractor) ExtractDeclarations(_ context.Context, _ string, content []byte) declindex.DeclarationExtraction {
	base := (&stubDeclExtractor{version: e.version}).ExtractDeclarations(context.Background(), "", content)
	for i := range base.Declarations {
		base.Declarations[i].Name += e.suffix
	}
	return base
}

func TestDeclarationsAnswerOnlyOutsideAFence(t *testing.T) {
	ctx := t.Context()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")
	enumerate := func() (declindex.DeclarationResult, error) {
		return cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: &versionedDeclExtractor{version: "v2", suffix: "_V2"},
		})
	}
	complete := func(res declindex.DeclarationResult, err error) bool {
		return err == nil && !res.Incomplete && len(res.Rows) == 1 && res.Rows[0].Name == "Alpha_V2"
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 8 {
			release, err := cat.Trees.FenceBindings(ctx, "p1", []string{rootDir})
			if err != nil {
				t.Errorf("fence: %v", err)
				return
			}
			if res, err := enumerate(); !errors.Is(err, pagedview.ErrExpired) {
				t.Errorf("fenced folder answered %+v, %v", res.Rows, err)
			}
			release()
		}
	})
	wg.Go(func() {
		for range 8 {
			if res, err := enumerate(); !errors.Is(err, pagedview.ErrExpired) && !complete(res, err) {
				t.Errorf("answer beside a fence = %+v, %v", res, err)
			}
		}
	})
	wg.Wait()
	if res, err := enumerate(); !complete(res, err) {
		t.Fatalf("after the last fence = %+v, %v", res, err)
	}
}
