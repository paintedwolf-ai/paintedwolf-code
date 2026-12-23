package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

type stubDeclExtractor struct {
	version string
	calls   atomic.Int64
	extract func(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction
}

func (e *stubDeclExtractor) ParserVersion() string { return e.version }

func (e *stubDeclExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	e.calls.Add(1)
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

func TestDeclarationsBackgroundWarmCoalescing(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "bg.go", "DECL function BackgroundSym\n")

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
	if !pending.Incomplete || !slices.Contains(pending.IncompleteReasons, "warm_only_warming") || len(pending.Rows) != 0 || pending.FilesScanned != 0 {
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

func TestDeclarationStoreFenceBindingsConcurrency(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")

	extV2 := &versionedDeclExtractor{version: "v2", suffix: "_V2"}

	// Concurrent FenceBindings and EnumerateDeclarations must be race-free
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

// Background warm batches hold sixteen files; forty files take three batches.
const (
	yieldWarmFiles = 40
	yieldWarmBatch = 16
)

type yieldWarmRun struct {
	cat  *Catalog
	root Root
	ext  *stubDeclExtractor
}

func newYieldWarmRun(t *testing.T, rootID string) yieldWarmRun {
	t.Helper()
	cat := newTestDeclCatalog(t)
	cat.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 4, PerLane: 1},
	})
	root := Root{ID: rootID, Path: t.TempDir()}
	for i := range yieldWarmFiles {
		writeDeclFile(t, root.Path, fmt.Sprintf("pkg/f%02d.go", i), fmt.Sprintf("DECL function Warm%02d\nDECL type Kind%02d\n", i, i))
	}
	return yieldWarmRun{cat: cat, root: root, ext: &stubDeclExtractor{version: "test-v1"}}
}

func (r yieldWarmRun) warm(ctx context.Context) {
	r.cat.Trees.WarmDeclarations(ctx, "p1", r.root, FileScope{}, r.ext)
}

func (r yieldWarmRun) query(t *testing.T) declindex.DeclarationResult {
	t.Helper()
	res, err := r.cat.Trees.EnumerateDeclarations(t.Context(), DeclarationQuery{ProjectID: "p1", Root: r.root, Extractor: r.ext, WarmOnly: true})
	testutil.FailErr(t, "warm-only query", err)
	return res
}

func (r yieldWarmRun) finished(t *testing.T) bool {
	res := r.query(t)
	return !res.Incomplete && len(res.Rows) == 2*yieldWarmFiles
}

func yieldWaits() int64 {
	return workcount.For("broker_yield_waited").Count(string(backgroundwork.ResourceCPU))
}

// awaitYieldOrFinish returns once the warm worker has parked for the want-th
// time since base, or has finished, whichever the code under test reaches.
func (r yieldWarmRun) awaitYieldOrFinish(t *testing.T, base, want int64) {
	t.Helper()
	testutil.WaitFor(t, fmt.Sprintf("warm parks %d times or finishes", want), func() bool {
		return yieldWaits()-base >= want || r.finished(t)
	})
}

type comparableDecl struct {
	Name, Kind, Path string
	Line, Ordinal    int
}

func comparableDecls(rows []declindex.DeclarationRow) []comparableDecl {
	out := make([]comparableDecl, 0, len(rows))
	for _, row := range rows {
		out = append(out, comparableDecl{row.Name, row.Kind, row.Path, row.Line, row.Ordinal})
	}
	return out
}

func TestBackgroundWarmParsesNothingWhileForegroundWaits(t *testing.T) {
	control := newYieldWarmRun(t, "r-yield-control")
	control.warm(t.Context())
	testutil.WaitFor(t, "control warm finishes", func() bool { return control.finished(t) })
	want := control.query(t)
	if got := control.ext.calls.Load(); got != yieldWarmFiles {
		t.Fatalf("idle warm parsed %d files, want %d", got, yieldWarmFiles)
	}

	run := newYieldWarmRun(t, "r-yield-held")
	held := run.cat.Trees.Foreground()
	base := yieldWaits()
	run.warm(t.Context())
	run.awaitYieldOrFinish(t, base, 1)
	if got := run.ext.calls.Load(); got != 0 {
		t.Fatalf("background warm parsed %d files while a foreground query was pending, want 0", got)
	}

	// Each fixed share of completed foreground queries admits one batch.
	for range backgroundwork.ProactiveShare {
		run.cat.Trees.Foreground()()
	}
	run.awaitYieldOrFinish(t, base, 2)
	if got := run.ext.calls.Load(); got != yieldWarmBatch {
		t.Fatalf("one earned share parsed %d files, want one batch of %d", got, yieldWarmBatch)
	}

	held()
	testutil.WaitFor(t, "warm finishes once foreground drains", func() bool { return run.finished(t) })
	got := run.query(t)
	if calls := run.ext.calls.Load(); calls != yieldWarmFiles {
		t.Fatalf("yielding warm parsed %d files, want %d", calls, yieldWarmFiles)
	}
	if !slices.Equal(comparableDecls(got.Rows), comparableDecls(want.Rows)) ||
		got.FilesScanned != want.FilesScanned || got.FilesReused != want.FilesReused || got.Incomplete != want.Incomplete {
		t.Fatalf("yielding warm result differs from idle warm:\n got %+v\nwant %+v", got, want)
	}
}

func TestBackgroundWarmParkedBehindForegroundStopsOnDrain(t *testing.T) {
	run := newYieldWarmRun(t, "r-yield-drain")
	held := run.cat.Trees.Foreground()
	defer held()
	base := yieldWaits()
	run.warm(t.Context())
	run.awaitYieldOrFinish(t, base, 1)
	testutil.FailErr(t, "drain parked warm", run.cat.Drain(t.Context()))
	if got := run.ext.calls.Load(); got != 0 {
		t.Fatalf("cancelled warm parsed %d files, want 0", got)
	}
	if res := run.query(t); !res.Incomplete || len(res.Rows) != 0 {
		t.Fatalf("cancelled warm published %+v", res)
	}
}

// Re-verifying unchanged files parses nothing, so it never waits behind a
// foreground query and cannot keep the inventory warming while one runs.
func TestBackgroundRewarmOfUnchangedFilesDoesNotWaitForForeground(t *testing.T) {
	run := newYieldWarmRun(t, "r-yield-reverify")
	run.warm(t.Context())
	testutil.WaitFor(t, "initial warm finishes", func() bool { return run.finished(t) })
	held := run.cat.Trees.Foreground()
	defer held()
	base := yieldWaits()
	// Warm marks the store warming before it returns, so finishing below
	// means this re-verification ran to completion.
	run.warm(t.Context())
	testutil.WaitFor(t, "re-verification finishes", func() bool { return run.finished(t) })
	if got := yieldWaits() - base; got != 0 {
		t.Fatalf("re-verifying unchanged files waited %d times behind foreground work, want 0", got)
	}
	if got := run.ext.calls.Load(); got != yieldWarmFiles {
		t.Fatalf("re-verification parsed %d files in total, want the initial %d", got, yieldWarmFiles)
	}
}

func inspectDeclDBState(t *testing.T, dbFile string) (map[string]struct{}, bool) {
	t.Helper()
	u := url.URL{Scheme: "file", Path: dbFile}
	db, err := catalogdb.OpenCatalog(u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	testutil.FailErr(t, "open decl db for inspection", err)
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(t.Context(), "SELECT path FROM decl_files")
	testutil.FailErr(t, "query decl_files", err)
	defer func() { _ = rows.Close() }()
	files := make(map[string]struct{})
	for rows.Next() {
		var p string
		testutil.FailErr(t, "scan decl_files path", rows.Scan(&p))
		files[p] = struct{}{}
	}
	testutil.FailErr(t, "rows.Err", rows.Err())

	var completeInt int
	testutil.FailErr(t, "query complete_snapshot", db.QueryRowContext(t.Context(), "SELECT complete_snapshot FROM decl_meta WHERE id=1").Scan(&completeInt))
	return files, completeInt != 0
}

func TestDeclarationsAlternatingHumanAgentScopesNeverTombstone(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "pub.go", "DECL function PublicSym\n")
	writeDeclFile(t, rootDir, ".hidden.go", "DECL function HiddenSym\n")
	writeDeclFile(t, rootDir, ".paintedwolf/meta.go", "DECL function MetaSym\n")

	humanScope := FileScope{Audience: HumanAudience, IncludeHidden: true}
	agentScope := FileScope{Audience: AgentAudience, IncludeHidden: false}

	// 1. Human+hidden scan populates all 3 files in the shared store.
	h1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Scope: humanScope, Extractor: ext,
	})
	testutil.FailErr(t, "human scan 1", err)
	if h1.Incomplete || len(h1.Rows) != 3 {
		t.Fatalf("human scan 1 = %d rows incomplete=%v, want 3 complete", len(h1.Rows), h1.Incomplete)
	}

	// 2. Agent visible scan must return ONLY pub.go and NEVER tombstone hidden/meta files.
	a1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Scope: agentScope, Extractor: ext,
	})
	testutil.FailErr(t, "agent scan", err)
	if a1.Incomplete || len(a1.Rows) != 1 || a1.Rows[0].Name != "PublicSym" {
		t.Fatalf("agent scan = %+v, want only PublicSym", a1.Rows)
	}

	// 3. Subsequent human+hidden scan must still find all 3 files with ZERO re-scans
	// (proving agent scope did not tombstone hidden/meta rows).
	callsBefore := ext.calls.Load()
	h2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Scope: humanScope, Extractor: ext,
	})
	testutil.FailErr(t, "human scan 2", err)
	if h2.Incomplete || len(h2.Rows) != 3 || h2.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("human scan 2 = rows=%d scanned=%d callsDelta=%d, want 3 rows with 0 re-scans",
			len(h2.Rows), h2.FilesScanned, ext.calls.Load()-callsBefore)
	}
}

func TestDeclarationsPermissionLossAndRecoveryPreservesCoverage(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")
	writeDeclFile(t, rootDir, "locked/b.go", "DECL function Beta\n")

	initial, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "initial", err)
	if initial.Incomplete || len(initial.Rows) != 2 {
		t.Fatalf("initial = %+v, want 2 complete", initial)
	}

	lockedDir := filepath.Join(rootDir, "locked")
	testutil.FailErr(t, "chmod 0000 locked", os.Chmod(lockedDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	// Probe whether the OS enforces chmod 0000 on directory reads. On non-root
	// Unix this exercises kernel EACCES -> Incomplete + permission_denied; on
	// privileged (root) hosts or Windows where chmod 0000 is bypassed, exercise
	// the same non-tombstoning refusal and recovery path via AdmitsDir.
	if _, probeErr := os.ReadDir(lockedDir); errors.Is(probeErr, os.ErrPermission) {
		// With locked/ unreadable, enumeration MUST report Incomplete + permission_denied
		// and MUST NOT silently drop or tombstone locked/b.go as deleted.
		degraded, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: ext,
		})
		testutil.FailErr(t, "degraded", err)
		if !degraded.Incomplete || !slices.Contains(degraded.IncompleteReasons, "permission_denied") || len(degraded.Errors) == 0 {
			t.Fatalf("expected incomplete permission_denied, got incomplete=%v reasons=%v errors=%+v",
				degraded.Incomplete, degraded.IncompleteReasons, degraded.Errors)
		}
		testutil.FailErr(t, "chmod 0755 locked", os.Chmod(lockedDir, 0o755))
	} else {
		testutil.FailErr(t, "chmod 0755 locked", os.Chmod(lockedDir, 0o755))
		degraded, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1",
			Root:      root,
			Extractor: ext,
			AdmitsDir: func(rel string) bool { return rel != "locked" },
		})
		testutil.FailErr(t, "degraded via AdmitsDir", err)
		if len(degraded.Rows) != 1 || degraded.Rows[0].Name != "Alpha" {
			t.Fatalf("degraded via AdmitsDir = %+v, want only Alpha", degraded.Rows)
		}
	}

	// Restore permissions/admission: coverage recovers cleanly and locked/b.go is still intact.
	recovered, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "recovered", err)
	if recovered.Incomplete || len(recovered.Rows) != 2 {
		t.Fatalf("recovered = %+v, want 2 complete rows", recovered)
	}
}

func TestDeclarationsWarmSelectiveLookupAvoidsWholeTreeWalk(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r1")
	setup := startWatch().Begin()
	setup.Write(t, "a.go", []byte("DECL function Alpha\nDECL function AlphaTwo\n"))
	setup.Write(t, "sub/b.go", []byte("DECL function Beta\n"))
	setup.Await(t)

	ctx := context.Background()
	// Warm the path index until it has a clean, watched, complete generation.
	var reader *IndexReader
	testutil.WaitFor(t, "clean watched index", func() bool {
		r, _, err := cat.Trees.OpenIndex(ctx, "p1", root, 2*time.Second)
		if err != nil || r == nil {
			return false
		}
		proof, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
		if pErr == nil && proof.Clean() && len(frontier) == 0 {
			reader = r
			return true
		}
		_ = r.Close()
		return false
	})
	defer func() { _ = reader.Close() }()

	ext := &stubDeclExtractor{version: "test-v1"}
	// Cold declaration sync uses the pinned clean catalog (0 tree walks!).
	cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "cold catalog-backed scan", err)
	if cold.Incomplete || cold.TreeWalks != 0 || cold.FilesScanned != 2 {
		t.Fatalf("cold = incomplete=%v walks=%d scanned=%d, want 0 walks, 2 scanned",
			cold.Incomplete, cold.TreeWalks, cold.FilesScanned)
	}

	// Warm selective exact & prefix lookups take the zero-walk, zero-open fast path!
	callsBefore := ext.calls.Load()
	warmExact, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Name: "Alpha", Extractor: ext,
	})
	testutil.FailErr(t, "warm exact", err)
	if warmExact.Incomplete || warmExact.TreeWalks != 0 || warmExact.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("warm exact = incomplete=%v walks=%d scanned=%d callsDelta=%d",
			warmExact.Incomplete, warmExact.TreeWalks, warmExact.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(warmExact.Rows) != 1 || warmExact.Rows[0].Name != "Alpha" {
		t.Fatalf("warm exact rows = %+v, want [Alpha]", warmExact.Rows)
	}
}

func TestDeclarationsSymlinkReplacementBeforePublishRefused(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "swap.go", "DECL function RealSym\n")
	outsideFile := filepath.Join(outsideDir, "outside.go")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("DECL function EscapedSym\n"), 0o644))

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var swapped atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if swapped.CompareAndSwap(false, true) {
			swapPath := filepath.Join(rootDir, "swap.go")
			_ = os.Remove(swapPath)
			_ = os.Symlink(outsideFile, swapPath)
		}
	})

	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate with symlink swap", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "symlink_or_nonregular") {
		t.Fatalf("expected symlink_or_nonregular incomplete, got incomplete=%v reasons=%v", res.Incomplete, res.IncompleteReasons)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("expected 0 published rows after symlink swap, got %+v", res.Rows)
	}
}

func TestDeclarationsOversizedAndGrowthPastCeilingNotCertifiedEmpty(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	// File exceeding MaxFileBytes must record oversized (NOT empty) and mark Incomplete.
	writeDeclFile(t, rootDir, "big.go", "DECL function BigSym\n"+strings.Repeat("// padding line\n", 10))
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:    "p1",
		Root:         root,
		Extractor:    ext,
		MaxFileBytes: 64,
	})
	testutil.FailErr(t, "oversized enumerate", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "file_oversized") || res.FilesErrored != 1 {
		t.Fatalf("expected file_oversized incomplete, got incomplete=%v reasons=%v errored=%d",
			res.Incomplete, res.IncompleteReasons, res.FilesErrored)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("oversized file should not certify rows, got %+v", res.Rows)
	}

	// File growing between read and publication must be rejected at pre-publish recheck.
	testutil.FailErr(t, "remove big.go", os.Remove(filepath.Join(rootDir, "big.go")))
	writeDeclFile(t, rootDir, "grow.go", "DECL function Small\n")
	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var grew atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if grew.CompareAndSwap(false, true) {
			_ = os.WriteFile(filepath.Join(rootDir, "grow.go"), []byte("DECL function Small\n"+strings.Repeat("x", 128)), 0o644)
		}
	})
	res2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:    "p1",
		Root:         root,
		Extractor:    ext,
		MaxFileBytes: 64,
	})
	testutil.FailErr(t, "growth enumerate", err)
	if !res2.Incomplete || !slices.Contains(res2.IncompleteReasons, "concurrent_modification") {
		t.Fatalf("expected concurrent_modification after growth, got incomplete=%v reasons=%v",
			res2.Incomplete, res2.IncompleteReasons)
	}
}

func TestDeclarationsRootDetachBeforePublishAbortsPublication(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "detach.go", "DECL function DetachedSym\n")
	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	detachDone := make(chan error, 1)
	var detachStarted atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if detachStarted.CompareAndSwap(false, true) {
			go func() {
				detachDone <- cat.Trees.ReleaseTreeRoot(context.Background(), rootDir)
			}()
			testutil.WaitFor(t, "concurrent root detach marks declaration store retired", func() bool {
				return store.IsRetired()
			})
		}
	})

	_, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	if !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("err = %v, want pagedview.ErrExpired after root detach", err)
	}
	testutil.FailErr(t, "join concurrent root detach", <-detachDone)
	if _, statErr := os.Stat(store.File()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected detached declaration DB file removed, statErr=%v", statErr)
	}
}

func TestDeclarationsRevokedAccessBeforePublishRefused(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "secret.go", "DECL function SecretSym\n")
	secretPath := filepath.Join(rootDir, "secret.go")
	t.Cleanup(func() { _ = os.Chmod(secretPath, 0o644) })

	// Probe whether chmod 0000 enforces kernel EACCES on file open.
	probePath := filepath.Join(t.TempDir(), "probe.go")
	testutil.FailErr(t, "write probe", os.WriteFile(probePath, []byte("x"), 0o600))
	testutil.FailErr(t, "chmod probe", os.Chmod(probePath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(probePath, 0o600) })
	probeFile, probeErr := os.Open(probePath)
	if probeFile != nil {
		_ = probeFile.Close()
	}
	chmodEnforced := errors.Is(probeErr, os.ErrPermission)

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var revoked atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if revoked.CompareAndSwap(false, true) && chmodEnforced {
			_ = os.Chmod(secretPath, 0o000)
		}
	})

	query := DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	}
	wantReason := "permission_denied"
	if !chmodEnforced {
		query.Admits = func(rel string) bool {
			return !revoked.Load() || rel != "secret.go"
		}
		wantReason = "authority_revoked"
	}

	res, err := cat.Trees.EnumerateDeclarations(ctx, query)
	testutil.FailErr(t, "enumerate with revoked access", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, wantReason) || len(res.Rows) != 0 {
		t.Fatalf("expected %s with 0 rows, got incomplete=%v reasons=%v rows=%+v",
			wantReason, res.Incomplete, res.IncompleteReasons, res.Rows)
	}
}

func TestDeclarationsSameSizePreservedMtimeReplacementDetected(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	target := filepath.Join(rootDir, "same.go")
	writeDeclFile(t, rootDir, "same.go", "DECL function AAAA\n")
	origInfo, err := os.Stat(target)
	testutil.FailErr(t, "stat orig", err)
	origMod := origInfo.ModTime()

	r1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial", err)
	if len(r1.Rows) != 1 || r1.Rows[0].Name != "AAAA" {
		t.Fatalf("initial rows = %+v, want [AAAA]", r1.Rows)
	}

	// 1. In-place same-size overwrite with preserved mtime (ctime advances on POSIX).
	testutil.FailErr(t, "overwrite same size", os.WriteFile(target, []byte("DECL function BBBB\n"), 0o644))
	testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origMod, origMod))

	r2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after in-place same-size", err)
	if len(r2.Rows) != 1 || r2.Rows[0].Name != "BBBB" {
		t.Fatalf("after in-place replacement rows = %+v, want [BBBB]", r2.Rows)
	}

	// 2. Atomic rename replacement with same size and preserved mtime.
	tmp := filepath.Join(rootDir, ".tmp_same")
	testutil.FailErr(t, "write tmp", os.WriteFile(tmp, []byte("DECL function CCCC\n"), 0o644))
	testutil.FailErr(t, "chtimes tmp", os.Chtimes(tmp, origMod, origMod))
	testutil.FailErr(t, "rename tmp", os.Rename(tmp, target))

	r3, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after rename same-size", err)
	if len(r3.Rows) != 1 || r3.Rows[0].Name != "CCCC" {
		t.Fatalf("after rename replacement rows = %+v, want [CCCC]", r3.Rows)
	}
}

func TestDeclarationsCancellationAfterInvalidationPreservesDirtyState(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "f1.go", "DECL function F1\n")
	writeDeclFile(t, rootDir, "f2.go", "DECL function F2\n")

	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial warm", err)

	// Explicitly invalidate both paths.
	cat.InvalidateRoot(rootDir, "f1.go", "f2.go")

	// Start a scan that cancels before scanning anything.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelExt := &stubDeclExtractor{
		version: "test-v1",
		extract: func(c context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
			cancel()
			return declindex.DeclarationExtraction{Supported: true}
		},
	}
	_, err = cat.Trees.EnumerateDeclarations(cancelCtx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: cancelExt,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	// Next scan MUST still see the invalidation and re-scan BOTH files!
	callsBefore := ext.calls.Load()
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after cancelled invalidation", err)
	if res.FilesScanned != 2 || ext.calls.Load()-callsBefore != 2 {
		t.Fatalf("expected 2 re-scanned files after cancelled invalidation, got scanned=%d callsDelta=%d",
			res.FilesScanned, ext.calls.Load()-callsBefore)
	}
}

func TestDeclarationsNarrowerQueryDoesNotConsumeBroaderInvalidation(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "sub/a.go", "DECL function SubA\n")
	writeDeclFile(t, rootDir, "other/b.go", "DECL function OtherB\n")

	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial warm", err)

	// Whole-root invalidation affects both sub/a.go and other/b.go.
	cat.InvalidateRoot(rootDir)

	// Narrower query only refreshes sub/a.go; it MUST NOT consume the invalidation for other/b.go.
	narrow, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, SubtreePrefix: "sub", Extractor: ext,
	})
	testutil.FailErr(t, "narrow query", err)
	if narrow.FilesScanned != 1 || len(narrow.Rows) != 1 {
		t.Fatalf("narrow = scanned=%d rows=%d, want 1, 1", narrow.FilesScanned, len(narrow.Rows))
	}

	// Broad query MUST still see other/b.go as invalidated and re-scan it!
	broad, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "broad query", err)
	if broad.FilesScanned != 1 || broad.FilesReused != 1 || len(broad.Rows) != 2 {
		t.Fatalf("broad = scanned=%d reused=%d rows=%d, want 1 scanned (other/b.go), 1 reused (sub/a.go), 2 rows",
			broad.FilesScanned, broad.FilesReused, len(broad.Rows))
	}
}

func TestDeclarationsOlderScanFinishingLastCannotOverwriteNewerGeneration(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "race.go", "DECL function OldGen\n")

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)

	// Exercise concurrent EnumerateDeclarations end-to-end with beforePublish barrier.
	var entered, release chan struct{}
	entered = make(chan struct{})
	release = make(chan struct{})
	var hooked atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if hooked.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	}()

	<-entered
	writeDeclFile(t, rootDir, "race.go", "DECL function LiveLatest\n")
	future := time.Now().Add(2 * time.Second)
	testutil.FailErr(t, "advance race.go mtime", os.Chtimes(filepath.Join(rootDir, "race.go"), future, future))
	newer, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "newer concurrent scan", err)
	close(release)
	wg.Wait()

	if len(newer.Rows) != 1 || newer.Rows[0].Name != "LiveLatest" {
		t.Fatalf("newer rows = %+v, want [LiveLatest]", newer.Rows)
	}
	finalRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "final after older finishes", err)
	if len(finalRes.Rows) != 1 || finalRes.Rows[0].Name != "LiveLatest" {
		t.Fatalf("final rows = %+v, want [LiveLatest] (older scan must never overwrite)", finalRes.Rows)
	}
}

func TestDeclarationsAttachedRootAutoWarmsAndReadtagsAdmitsEstablishesWarmSnapshot(t *testing.T) {
	// Part A: Attached root index completion automatically triggers coalesced
	// background declaration warming when a default extractor is configured.
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-auto")
	setup := startWatch().Begin()
	setup.Write(t, "allowed/a.go", []byte("DECL function AllowedSym\n"))
	setup.Write(t, "denied/secret.go", []byte("DECL function DeniedSym\n"))
	setup.Await(t)

	ext := &stubDeclExtractor{version: "test-v1"}
	cat.Trees.SetDeclarationExtractor(ext)
	releaseAttach := cat.Trees.SetAttachments(func(_ context.Context, r string) (bool, error) {
		return r == root.Path, nil
	})
	t.Cleanup(releaseAttach)

	ctx := context.Background()
	// Trigger normal catalog index discovery (no manual WarmDeclarations call!).
	r, _, err := cat.Trees.OpenIndex(ctx, "p-auto", root, 5*time.Second)
	testutil.FailErr(t, "open index", err)
	if r != nil {
		_ = r.Close()
	}

	// Background warming triggered by publishFinal should make WarmOnly succeed!
	testutil.WaitFor(t, "attached root auto-warmed declarations", func() bool {
		res, wErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-auto",
			Root:      root,
			Name:      "AllowedSym",
			WarmOnly:  true,
		})
		return wErr == nil && !res.Incomplete && res.TreeWalks == 0 && res.FilesScanned == 0 && len(res.Rows) == 1
	})

	// Part B: A cold readtags-style caller with Admits != nil establishes the warm
	// snapshot on a fresh root without leaking unauthorized rows!
	cat2, root2, startWatch2 := newTestCatalogWithWatch(t, "r-admits")
	admitsSetup := startWatch2().Begin()
	admitsSetup.Write(t, "allowed/a.go", []byte("DECL function AllowedSym\n"))
	admitsSetup.Write(t, "denied/secret.go", []byte("DECL function DeniedSym\n"))
	admitsSetup.Await(t)

	testutil.WaitFor(t, "clean watched index for admits test", func() bool {
		idx, _, oErr := cat2.Trees.OpenIndex(ctx, "p-admits", root2, 2*time.Second)
		if oErr != nil || idx == nil {
			return false
		}
		proof, frontier, pErr := idx.ValidateScopeCoverage(ctx, ".")
		_ = idx.Close()
		return pErr == nil && proof.Clean() && len(frontier) == 0
	})

	ext2 := &stubDeclExtractor{version: "test-v1"}
	admits := func(rel string) bool { return strings.HasPrefix(rel, "allowed/") }

	// Cold readtags-style query with Admits != nil.
	cold, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-admits",
		Root:      root2,
		Extractor: ext2,
		Admits:    admits,
	})
	testutil.FailErr(t, "cold admits enumerate", err)
	if cold.Incomplete || len(cold.Rows) != 1 || cold.Rows[0].Name != "AllowedSym" {
		t.Fatalf("cold admits = incomplete=%v rows=%+v, want only AllowedSym", cold.Incomplete, cold.Rows)
	}

	// Subsequent selective query with Admits != nil MUST take the zero-walk, zero-open fast path!
	callsBefore := ext2.calls.Load()
	warm, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-admits",
		Root:      root2,
		Name:      "AllowedSym",
		Extractor: ext2,
		Admits:    admits,
	})
	testutil.FailErr(t, "warm admits selective", err)
	if warm.Incomplete || warm.TreeWalks != 0 || warm.FilesScanned != 0 || ext2.calls.Load() != callsBefore {
		t.Fatalf("warm admits = incomplete=%v walks=%d scanned=%d callsDelta=%d",
			warm.Incomplete, warm.TreeWalks, warm.FilesScanned, ext2.calls.Load()-callsBefore)
	}
	if len(warm.Rows) != 1 || warm.Rows[0].Name != "AllowedSym" {
		t.Fatalf("warm admits rows = %+v, want [AllowedSym]", warm.Rows)
	}
	// Denied symbol must never leak even though the shared root store holds it.
	denied, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-admits",
		Root:      root2,
		Name:      "DeniedSym",
		Extractor: ext2,
		Admits:    admits,
	})
	testutil.FailErr(t, "warm denied lookup", err)
	if len(denied.Rows) != 0 || denied.TreeWalks != 0 || denied.FilesScanned != 0 {
		t.Fatalf("denied lookup leaked or walked: rows=%+v walks=%d scanned=%d", denied.Rows, denied.TreeWalks, denied.FilesScanned)
	}
}

type bulkDeclarationIndex struct {
	declindex.CleanIndex
	files []declindex.DiscoveredFile
}

func (idx *bulkDeclarationIndex) DiscoverFiles(context.Context, string) ([]declindex.DiscoveredFile, error) {
	return idx.files, nil
}

// Verify bounded exact and prefix queries on a clean, watched 100k inventory,
// including complete 250-hit delivery and isolation of session drafts.
func TestDeclarationsWarmSelective100kWork(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-100k")
	setup := startWatch().Begin()
	setup.Write(t, "seed.go", []byte("DECL function Seed\n"))
	setup.Await(t)

	ctx := context.Background()

	testutil.WaitFor(t, "clean watched index 100k", func() bool {
		idx, _, oErr := cat.Trees.OpenIndex(ctx, "p-100k", root, 2*time.Second)
		if oErr != nil || idx == nil {
			return false
		}
		p, frontier, pErr := idx.ValidateScopeCoverage(ctx, ".")
		_ = idx.Close()
		if pErr == nil && p.Clean() && len(frontier) == 0 {
			return true
		}
		return false
	})

	seedExt := &stubDeclExtractor{version: "scale-v1"}
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Scope:     FileScope{Audience: HumanAudience, IncludeHidden: true},
		Extractor: seedExt,
	})
	testutil.FailErr(t, "initialize schema via enumerate", err)
	store, err := cat.Trees.declarationStoreFor("p-100k", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	dbFile := store.File()
	cat.Trees.declManager().Clear(ctx)

	ext := &stubDeclExtractor{version: "scale-v1"}

	u := url.URL{Scheme: "file", Path: dbFile}
	db, err := catalogdb.OpenCatalog(u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	testutil.FailErr(t, "open bulk seed db", err)
	_, err = db.ExecContext(ctx, "DELETE FROM decl_rows; DELETE FROM decl_files;")
	testutil.FailErr(t, "clear seed tables", err)

	// Bulk-insert 100,000 files and 100,000 declarations in one SQLite transaction:
	// - 10 files with prefix "TargetTen_"
	// - 250 files with prefix "Prefix250_"
	// - 10 exact duplicate names and 10 longer names sharing their prefix
	// - 99,720 ordinary files with "OrdinarySym_XXXXXX"
	const totalFiles = 100_000
	tx, err := db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin bulk tx", err)
	rootInfo, err := os.Stat(root.Path)
	testutil.FailErr(t, "stat bulk seed root", err)
	settledStampNS := time.Now().Add(-2 * time.Hour).UnixNano()
	settledScanNS := time.Now().Add(-time.Hour).UnixNano()
	settledRev := declindex.FormatRevisionKey(rootInfo, declindex.FileStamp{Modified: settledStampNS, Changed: settledStampNS})
	insFile, err := tx.PrepareContext(ctx,
		`INSERT INTO decl_files(path, revision_key, parser_version, state, error_msg, verified_seq, write_gen, content_hash, scanned_at)
		 VALUES(?, ?, 'scale-v1', 'complete', '', 0, 1, 'settled-digest', ?)`)
	testutil.FailErr(t, "prepare insFile", err)
	defer func() { _ = insFile.Close() }()
	insRow, err := tx.PrepareContext(ctx,
		`INSERT INTO decl_rows(name, fold_key, kind, path, line, ordinal, revision_key)
		 VALUES(?, ?, 'function', ?, 3, 0, ?)`)
	testutil.FailErr(t, "prepare insRow", err)
	defer func() { _ = insRow.Close() }()

	files := make([]declindex.DiscoveredFile, 0, totalFiles)
	for i := range totalFiles {
		rel := fmt.Sprintf("d%03d/f%06d.go", i/100, i)
		files = append(files, declindex.DiscoveredFile{Path: rel, RevisionKey: settledRev})
		var name string
		switch {
		case i < 10:
			name = fmt.Sprintf("TargetTen_%02d", i)
		case i < 260:
			name = fmt.Sprintf("Prefix250_%03d", i-10)
		case i%10_000 == 9_999:
			name = "RepeatedTarget"
		case i%10_000 == 9_998:
			name = "RepeatedTargetSuffix"
		default:
			name = fmt.Sprintf("OrdinarySym_%06d", i)
		}
		if _, err := insFile.ExecContext(ctx, rel, settledRev, settledScanNS); err != nil {
			testutil.FailErr(t, "exec insFile", err)
		}
		if _, err := insRow.ExecContext(ctx, name, strings.ToLower(name), rel, settledRev); err != nil {
			testutil.FailErr(t, "exec insRow", err)
		}
	}
	_ = insFile.Close()
	_ = insRow.Close()
	_, err = tx.ExecContext(ctx,
		`UPDATE decl_meta SET revision=2, total_files=?, updated_at=? WHERE id=1`,
		totalFiles, time.Now().UnixNano(),
	)
	testutil.FailErr(t, "update decl_meta 100k", err)
	testutil.FailErr(t, "commit bulk 100k", tx.Commit())
	_ = db.Close()

	// Verify synthetic entries via the same reader binding used by ordinary
	// discovery. A SQL row cannot establish a live coverage proof.
	seed := cat.Trees.toDeclQuery(ctx, DeclarationQuery{ProjectID: "p-100k", Root: root, Extractor: ext, Prefix: "TargetTen_"}, root)
	open := seed.OpenCleanIndex
	seed.OpenCleanIndex = func(ctx context.Context) (declindex.CleanIndex, bool) {
		idx, ok := open(ctx)
		if !ok {
			t.Fatal("missing clean reader for bulk fixture")
		}
		return &bulkDeclarationIndex{idx, files}, true
	}
	verified, err := cat.Trees.declManager().Enumerate(ctx, rootKey("p-100k", root), seed)
	testutil.FailErr(t, "verify bulk seed", err)
	if verified.FilesReused != totalFiles || verified.FilesScanned != 0 || verified.FilesVerified != 0 || verified.Incomplete {
		t.Fatalf("seed reused %d scanned %d verified %d incomplete %v", verified.FilesReused, verified.FilesScanned, verified.FilesVerified, verified.Incomplete)
	}

	checkWarmDeclarationQueries(t, ctx, cat, root, ext)
}

func checkWarmDeclarationQueries(t *testing.T, ctx context.Context, cat *Catalog, root Root, ext *stubDeclExtractor) {
	t.Helper()
	// Repeated reads must reuse the same complete generation without opening files.
	for i := range 35 {
		res, qErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-100k",
			Root:      root,
			Prefix:    "TargetTen_",
			Extractor: ext,
		})
		testutil.FailErr(t, "warm 100k 10-hit", qErr)
		if res.Incomplete || res.TreeWalks != 0 || res.FilesScanned != 0 || res.FilesVerified != 0 || ext.calls.Load() != 0 {
			t.Fatalf("warm 100k opened files or walked (call %d): incomplete=%v walks=%d scanned=%d verified=%d extCalls=%d",
				i, res.Incomplete, res.TreeWalks, res.FilesScanned, res.FilesVerified, ext.calls.Load())
		}
		if len(res.Rows) != 10 || res.RowsExamined != 10 {
			t.Fatalf("10-hit query (call %d) returned %d rows (examined=%d), want 10 and 10", i, len(res.Rows), res.RowsExamined)
		}
	}

	// Verify exact-name lookup on 100k warm store examines exactly 1 row with zero walks/opens.
	resExact, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Name:      "TargetTen_00",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm 100k exact 1-hit", err)
	if resExact.Incomplete || len(resExact.Rows) != 1 || resExact.Rows[0].Name != "TargetTen_00" ||
		resExact.RowsExamined != 1 || resExact.TreeWalks != 0 || resExact.FilesScanned != 0 || ext.calls.Load() != 0 {
		t.Fatalf("exact 1-hit = rows=%+v examined=%d walks=%d scanned=%d extCalls=%d",
			resExact.Rows, resExact.RowsExamined, resExact.TreeWalks, resExact.FilesScanned, ext.calls.Load())
	}

	// Match a name shared by ten different directories. A prefix lookup would
	// also deliver the longer name planted next to each hit.
	repeated, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k", Root: root, Name: "RepeatedTarget", Extractor: ext,
	})
	testutil.FailErr(t, "warm 100k duplicate exact name", err)
	if repeated.Incomplete || repeated.Limited || len(repeated.Errors) != 0 || repeated.FilesErrored != 0 ||
		len(repeated.Rows) != 10 || repeated.RowsExamined != 10 || repeated.FilesReused != 100_000 ||
		repeated.TreeWalks != 0 || repeated.FilesScanned != 0 || ext.calls.Load() != 0 || repeated.Revision != resExact.Revision {
		t.Fatalf("duplicate exact lookup = %+v, extractions = %d, prior revision = %d", repeated, ext.calls.Load(), resExact.Revision)
	}
	for i, row := range repeated.Rows {
		fileIndex := (i+1)*10_000 - 1
		want := fmt.Sprintf("d%03d/f%06d.go", fileIndex/100, fileIndex)
		if row.Name != "RepeatedTarget" || row.Path != want || row.Line != 3 || row.FromDraft {
			t.Fatalf("duplicate row %d = %+v, want RepeatedTarget in %s:3", i, row, want)
		}
	}

	// Verify 250-hit prefix query delivers ALL 250 rows with O(250) rows examined.
	res250, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Prefix:    "Prefix250_",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm 100k 250-hit", err)
	if len(res250.Rows) != 250 || res250.RowsExamined != 250 || res250.TreeWalks != 0 || res250.FilesScanned != 0 {
		t.Fatalf("250-hit = rows=%d examined=%d walks=%d scanned=%d",
			len(res250.Rows), res250.RowsExamined, res250.TreeWalks, res250.FilesScanned)
	}

	// Verify session draft overlay on top of 100k warm store without mutating it.
	draftRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Prefix:    "TargetTen_",
		Extractor: ext,
		Drafts: declindex.DeclarationDraftOverlay{
			"d000/f000000.go": []byte("DECL function TargetTen_Drafted\n"),
		},
	})
	testutil.FailErr(t, "warm 100k draft overlay", err)
	if len(draftRes.Rows) != 10 || draftRes.TreeWalks != 0 || draftRes.FilesScanned != 0 {
		t.Fatalf("draft 100k = rows=%d walks=%d scanned=%d", len(draftRes.Rows), draftRes.TreeWalks, draftRes.FilesScanned)
	}
	foundDraft := false
	for _, r := range draftRes.Rows {
		if r.Name == "TargetTen_00" {
			t.Fatalf("disk row TargetTen_00 was not shadowed by draft")
		}
		if r.Name == "TargetTen_Drafted" && r.FromDraft {
			foundDraft = true
		}
	}
	if !foundDraft {
		t.Fatalf("TargetTen_Drafted missing from draft overlay result")
	}
}

type recordingDeclExtractor struct {
	inner declindex.DeclarationExtractor
	mu    sync.Mutex
	seen  []string
}

func (r *recordingDeclExtractor) ParserVersion() string { return r.inner.ParserVersion() }

func (r *recordingDeclExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	r.mu.Lock()
	r.seen = append(r.seen, relPath)
	r.mu.Unlock()
	return r.inner.ExtractDeclarations(ctx, relPath, content)
}

func (r *recordingDeclExtractor) reset() {
	r.mu.Lock()
	r.seen = nil
	r.mu.Unlock()
}

func (r *recordingDeclExtractor) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.seen))
	copy(out, r.seen)
	return out
}

func TestDeclarationsRestrictedCommandAuthorityIsolationAndWarmFastPath(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-auth")
	rootDir := root.Path
	recExt := &recordingDeclExtractor{inner: &stubDeclExtractor{version: "test-v1"}}
	ctx := context.Background()

	// The watch is open before the first lookup; the restricted command still
	// runs before any catalog index exists.
	setup := startWatch().Begin()
	setup.Write(t, "allowed/pub.go", []byte("DECL function AllowedSym\n"))
	setup.Write(t, "secret/cred.go", []byte("DECL function SecretSym\n"))
	setup.Write(t, "denied_file.go", []byte("DECL function DeniedFileSym\n"))
	setup.Write(t, ".hidden/hid.go", []byte("DECL function HiddenSym\n"))
	setup.Await(t)

	admits := func(rel string) bool {
		return rel != "denied_file.go" && rel != "secret/cred.go" && !strings.HasPrefix(rel, "secret/")
	}
	admitsDir := func(rel string) bool {
		return rel != "secret" && !strings.HasPrefix(rel, "secret/")
	}
	restrictedScope := FileScope{Audience: AgentAudience, IncludeHidden: false}
	broadScope := FileScope{Audience: HumanAudience, IncludeHidden: true}

	// 1. Cold restricted command (no catalog index yet): must never touch, extract,
	// or persist any denied directory/file or hidden file, and must not certify a
	// broad complete snapshot.
	coldRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Extractor: recExt,
	})
	testutil.FailErr(t, "cold restricted enumerate", err)
	if len(coldRes.Rows) != 1 || coldRes.Rows[0].Name != "AllowedSym" {
		t.Fatalf("cold restricted rows = %+v, want only AllowedSym", coldRes.Rows)
	}
	for _, p := range recExt.snapshot() {
		if p != "allowed/pub.go" {
			t.Fatalf("cold restricted command extracted denied path %q", p)
		}
	}

	store, err := cat.Trees.declarationStoreFor("p-auth", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	storedFiles, completeSnapshot := inspectDeclDBState(t, store.File())
	if _, leaked := storedFiles["secret/cred.go"]; leaked {
		t.Fatalf("cold restricted command persisted denied secret/cred.go")
	}
	if _, leaked := storedFiles["denied_file.go"]; leaked {
		t.Fatalf("cold restricted command persisted denied_file.go")
	}
	if _, leaked := storedFiles[".hidden/hid.go"]; leaked {
		t.Fatalf("cold restricted command persisted .hidden/hid.go")
	}
	if completeSnapshot {
		t.Fatalf("cold restricted command must not certify complete_snapshot")
	}

	// Denied subtree start and denied-path draft overlays must not leak diagnostics,
	// invoke the extractor, or return rows.
	recExt.reset()
	deniedSubtreeRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:     "p-auth",
		Root:          root,
		Scope:         restrictedScope,
		SubtreePrefix: "secret",
		Admits:        admits,
		AdmitsDir:     admitsDir,
		Drafts: declindex.DeclarationDraftOverlay{
			"secret/cred.go": []byte("DECL function DraftSecretSym\n"),
			"denied_file.go": []byte("DECL function DraftDeniedSym\n"),
		},
		Extractor: recExt,
	})
	testutil.FailErr(t, "denied subtree enumerate", err)
	if len(deniedSubtreeRes.Rows) != 0 || len(deniedSubtreeRes.Errors) != 0 || deniedSubtreeRes.Incomplete {
		t.Fatalf("denied subtree = rows=%+v errs=%+v incomplete=%v, want empty clean",
			deniedSubtreeRes.Rows, deniedSubtreeRes.Errors, deniedSubtreeRes.Incomplete)
	}
	if len(recExt.snapshot()) != 0 {
		t.Fatalf("denied subtree/drafts invoked extractor: %v", recExt.snapshot())
	}

	// 2. Wait for a clean watched catalog index, and perform an
	// independently authorized project-wide warm (broadScope, Admits=nil).
	testutil.WaitFor(t, "clean watched index auth", func() bool {
		idx, _, oErr := cat.Trees.OpenIndex(ctx, "p-auth", root, 2*time.Second)
		if oErr != nil || idx == nil {
			return false
		}
		p, frontier, pErr := idx.ValidateScopeCoverage(ctx, ".")
		_ = idx.Close()
		return pErr == nil && p.Clean() && len(frontier) == 0
	})

	recExt.reset()
	broadRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     broadScope,
		Extractor: recExt,
	})
	testutil.FailErr(t, "independent broad warm", err)
	if len(broadRes.Rows) != 4 {
		t.Fatalf("independent broad warm rows = %d, want 4 (%+v)", len(broadRes.Rows), broadRes.Rows)
	}

	// 3. Valid independent generation exists: BOTH narrower (restricted command)
	// and broader warm lookups must hit the selective warm fast path with zero
	// tree walks and zero extractor calls.
	recExt.reset()
	warmNarrowAllowed, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Name:      "AllowedSym",
		Extractor: recExt,
	})
	testutil.FailErr(t, "warm narrow allowed", err)
	if len(warmNarrowAllowed.Rows) != 1 || warmNarrowAllowed.FilesScanned != 0 || warmNarrowAllowed.TreeWalks != 0 {
		t.Fatalf("warm narrow allowed = rows=%d scanned=%d walks=%d",
			len(warmNarrowAllowed.Rows), warmNarrowAllowed.FilesScanned, warmNarrowAllowed.TreeWalks)
	}
	if len(recExt.snapshot()) != 0 {
		t.Fatalf("warm narrow lookup invoked extractor: %v", recExt.snapshot())
	}

	warmNarrowSecret, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Name:      "SecretSym",
		Extractor: recExt,
	})
	testutil.FailErr(t, "warm narrow secret", err)
	if len(warmNarrowSecret.Rows) != 0 || warmNarrowSecret.FilesScanned != 0 || warmNarrowSecret.TreeWalks != 0 {
		t.Fatalf("warm narrow secret = rows=%+v scanned=%d walks=%d",
			warmNarrowSecret.Rows, warmNarrowSecret.FilesScanned, warmNarrowSecret.TreeWalks)
	}

	warmBroadSecret, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     broadScope,
		Name:      "SecretSym",
		Extractor: recExt,
	})
	testutil.FailErr(t, "warm broad secret", err)
	if len(warmBroadSecret.Rows) != 1 || warmBroadSecret.FilesScanned != 0 || warmBroadSecret.TreeWalks != 0 {
		t.Fatalf("warm broad secret = rows=%+v scanned=%d walks=%d",
			warmBroadSecret.Rows, warmBroadSecret.FilesScanned, warmBroadSecret.TreeWalks)
	}

	// 4. Excluded file changes on disk: restricted command must neither extract
	// the changed excluded file, nor delete its previously stored shared rows,
	// nor re-certify the broad snapshot; a subsequent broader lookup must see
	// the updated declaration.
	verifyExcludedMutationBehavior(t, ctx, cat, store, root, rootDir, restrictedScope, broadScope, admits, admitsDir, recExt)
}

func verifyExcludedMutationBehavior(
	t *testing.T,
	ctx context.Context,
	cat *Catalog,
	store *declindex.Store,
	root Root,
	rootDir string,
	restrictedScope FileScope,
	broadScope FileScope,
	admits func(string) bool,
	admitsDir func(string) bool,
	recExt *recordingDeclExtractor,
) {
	t.Helper()
	writeDeclFile(t, rootDir, "secret/cred.go", "DECL function SecretSymV2\n")
	cat.Trees.invalidateDeclarations(rootDir, []string{"secret/cred.go"})

	recExt.reset()
	afterMutRestricted, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Extractor: recExt,
	})
	testutil.FailErr(t, "restricted after excluded mutation", err)
	if len(afterMutRestricted.Rows) != 1 || afterMutRestricted.Rows[0].Name != "AllowedSym" {
		t.Fatalf("restricted after excluded mutation rows = %+v, want AllowedSym", afterMutRestricted.Rows)
	}
	for _, p := range recExt.snapshot() {
		if p == "secret/cred.go" || p == "denied_file.go" || p == ".hidden/hid.go" {
			t.Fatalf("restricted command extracted excluded file %q after mutation", p)
		}
	}

	// Confirm previously valid shared row for secret/cred.go was NOT tombstoned.
	storedAfterRestricted, _ := inspectDeclDBState(t, store.File())
	if _, ok := storedAfterRestricted["secret/cred.go"]; !ok {
		t.Fatalf("restricted command tombstoned previously valid shared row for secret/cred.go")
	}

	// Broader lookup must now re-extract secret/cred.go and serve SecretSymV2.
	recExt.reset()
	afterMutBroad, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     broadScope,
		Name:      "SecretSymV2",
		Extractor: recExt,
	})
	testutil.FailErr(t, "broad after excluded mutation", err)
	if len(afterMutBroad.Rows) != 1 || afterMutBroad.Rows[0].Name != "SecretSymV2" {
		t.Fatalf("broad after excluded mutation rows = %+v, want SecretSymV2", afterMutBroad.Rows)
	}
	if !slices.Contains(recExt.snapshot(), "secret/cred.go") {
		t.Fatalf("expected broad lookup to extract updated secret/cred.go, saw %v", recExt.snapshot())
	}
}

type statefulNonConcurrentExtractor struct {
	calls map[string]int
	total int
	inner *stubDeclExtractor
}

func (e *statefulNonConcurrentExtractor) ParserVersion() string { return "stateful-seq-v1" }

func (e *statefulNonConcurrentExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	e.total++
	e.calls[relPath]++
	return e.inner.ExtractDeclarations(ctx, relPath, content)
}

type concurrentSafeStubExtractor struct {
	inner   *stubDeclExtractor
	inFly   atomic.Int32
	maxFly  atomic.Int32
	onEnter func(relPath string)
}

func (e *concurrentSafeStubExtractor) ParserVersion() string { return "concurrent-safe-v1" }
func (e *concurrentSafeStubExtractor) ConcurrentSafe() bool  { return true }

func (e *concurrentSafeStubExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	cur := e.inFly.Add(1)
	for {
		prev := e.maxFly.Load()
		if cur <= prev || e.maxFly.CompareAndSwap(prev, cur) {
			break
		}
	}
	if e.onEnter != nil {
		e.onEnter(relPath)
	}
	defer e.inFly.Add(-1)
	return e.inner.ExtractDeclarations(ctx, relPath, content)
}

func TestDeclarationForegroundParallelSafetyAndStatefulCallbacks(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r-par", Path: rootDir}
	scope := FileScope{Audience: HumanAudience, IncludeHidden: true}

	for i := range 32 {
		writeDeclFile(t, rootDir, fmt.Sprintf("pkg/f_%02d.go", i), fmt.Sprintf("DECL function Sym_%02d\n", i))
	}

	// 1. Custom non-concurrent extractor + stateful Admits/AdmitsDir must never
	//    be invoked concurrently (verified by unsynchronized map writes under -race).
	nonConc := &statefulNonConcurrentExtractor{
		calls: make(map[string]int),
		inner: &stubDeclExtractor{version: "stateful-seq-v1"},
	}
	admitsSeen := make(map[string]int)
	admitsDirSeen := make(map[string]int)
	res1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-par-seq",
		Root:      root,
		Scope:     scope,
		Extractor: nonConc,
		Admits: func(relPath string) bool {
			admitsSeen[relPath]++
			return true
		},
		AdmitsDir: func(relPath string) bool {
			admitsDirSeen[relPath]++
			return true
		},
	})
	testutil.FailErr(t, "stateful non-concurrent query", err)
	if len(res1.Rows) != 32 || nonConc.total != 32 {
		t.Fatalf("stateful non-concurrent rows=%d calls=%d, want 32/32", len(res1.Rows), nonConc.total)
	}

	// 2. ConcurrentSafe extractor may run across goroutines, while stateful
	//    Admits/AdmitsDir MUST still be invoked sequentially on the caller goroutine.
	concExt := &concurrentSafeStubExtractor{inner: &stubDeclExtractor{version: "concurrent-safe-v1"}}
	admitsSeen2 := make(map[string]int)
	admitsDirSeen2 := make(map[string]int)
	res2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-par-conc",
		Root:      root,
		Scope:     scope,
		Extractor: concExt,
		Admits: func(relPath string) bool {
			admitsSeen2[relPath]++
			return true
		},
		AdmitsDir: func(relPath string) bool {
			admitsDirSeen2[relPath]++
			return true
		},
	})
	testutil.FailErr(t, "concurrent extractor with stateful admits", err)
	if len(res2.Rows) != 32 || res2.Incomplete {
		t.Fatalf("concurrent extractor rows=%d incomplete=%v, want 32/false", len(res2.Rows), res2.Incomplete)
	}

	// 3. Cancellation + overlapping queries + oversized ceiling enforcement.
	writeDeclFile(t, rootDir, "pkg/big.go", strings.Repeat("a", 2048))
	cancelCtx, cancel := context.WithCancel(ctx)
	var cancelCount atomic.Int32
	cancelExt := &concurrentSafeStubExtractor{
		inner: &stubDeclExtractor{version: "concurrent-cancel-v1"},
		onEnter: func(string) {
			if cancelCount.Add(1) >= 4 {
				cancel()
			}
		},
	}
	_, cancelErr := cat.Trees.EnumerateDeclarations(cancelCtx, DeclarationQuery{
		ProjectID:    "p-par-cancel",
		Root:         root,
		Scope:        scope,
		Extractor:    cancelExt,
		MaxFileBytes: 1024,
	})
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", cancelErr)
	}

	// Two simultaneous queries with tight MaxFileBytes must both observe oversized
	// file as incomplete and return identical deterministic rows.
	var wg sync.WaitGroup
	results := make([]declindex.DeclarationResult, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
				ProjectID:    "p-par-cancel",
				Root:         root,
				Scope:        scope,
				Extractor:    &concurrentSafeStubExtractor{inner: &stubDeclExtractor{version: "concurrent-cancel-v1"}},
				MaxFileBytes: 1024,
			})
		}(i)
	}
	wg.Wait()
	for i := range 2 {
		testutil.FailErr(t, fmt.Sprintf("simultaneous bounded query %d", i), errs[i])
		if len(results[i].Rows) != 32 || !results[i].Incomplete || !slices.Contains(results[i].IncompleteReasons, "file_oversized") {
			t.Fatalf("query %d rows=%d incomplete=%v reasons=%v", i, len(results[i].Rows), results[i].Incomplete, results[i].IncompleteReasons)
		}
	}
}

func TestDeclarationDirectoryAdmissionOrderingAndSiblingRevocation(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r-dir-ord", Path: rootDir}
	scope := FileScope{Audience: HumanAudience, IncludeHidden: true}

	writeDeclFile(t, rootDir, "denied_dir/secret.go", "DECL function DeniedSym\n")
	writeDeclFile(t, rootDir, "ok_dir/a.go", "DECL function SiblingA\n")
	writeDeclFile(t, rootDir, "ok_dir/b.go", "DECL function SiblingB\n")
	writeDeclFile(t, rootDir, "ok_dir/c.go", "DECL function SiblingC\n")

	// Mid-recheck sibling revocation during EnumerateDeclarations blocks later siblings.
	store, err := cat.Trees.declarationStoreFor("p-dir-ord", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	inRecheck := false
	recheckDirCalls := 0
	store.SetBeforePublish(func([]string) {
		inRecheck = true
	})
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dir-ord",
		Root:      root,
		Scope:     scope,
		Extractor: &stubDeclExtractor{version: "dir-ord-v1"},
		AdmitsDir: func(dir string) bool {
			if dir == "denied_dir" {
				return false
			}
			if inRecheck && dir == "ok_dir" {
				recheckDirCalls++
				return recheckDirCalls <= 1
			}
			return true
		},
		Admits: func(rel string) bool {
			if strings.HasPrefix(rel, "denied_dir/") {
				t.Errorf("Admits called for child of denied_dir: %s", rel)
			}
			return true
		},
	})
	testutil.FailErr(t, "EnumerateDeclarations sibling revocation", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "authority_revoked") {
		t.Fatalf("expected authority_revoked incomplete result, got incomplete=%v reasons=%v rows=%+v", res.Incomplete, res.IncompleteReasons, res.Rows)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("expected 0 returned rows after ok_dir revocation (no post-revocation leakage), got %+v", res.Rows)
	}
	storedFiles, _ := inspectDeclDBState(t, store.File())
	if _, ok := storedFiles["ok_dir/a.go"]; !ok || len(storedFiles) != 1 {
		t.Fatalf("expected only ok_dir/a.go published before revocation, stored=%v", storedFiles)
	}
}

func (c *TreeStores) declarationStoreFor(projectID string, root Root) (*declindex.Store, error) {
	cleaned, err := cleanRoots([]Root{root})
	if err != nil {
		return nil, err
	}
	root = cleaned[0]
	return c.declManager().StoreFor(rootKey(projectID, root), projectID, root.ID, root.Path)
}

// testDeadlineWait leaves deadlock protection to the test harness. A
// successful wait still requires actual delivery or readiness. With
// -timeout=0 the test's context controls cancellation.
func testDeadlineWait(t *testing.T) time.Duration {
	t.Helper()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		return time.Until(deadline)
	}
	return time.Duration(math.MaxInt64)
}

func indexStoreCount(cat *Catalog) int {
	cat.Trees.mu.Lock()
	defer cat.Trees.mu.Unlock()
	return len(cat.Trees.trees)
}

func TestPassiveOpenReadyIndexFreshAttachedRootColdToWarmWithoutTreeIndex(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-fresh")
	var watchAttachCalls atomic.Int64
	cat.Trees.watch = func(context.Context, string) {
		watchAttachCalls.Add(1)
	}
	setup := startWatch().Begin()
	setup.Write(t, "allowed/a.go", []byte("DECL function AlphaOne\nDECL function AlphaTwo\n"))
	setup.Write(t, "allowed/b.go", []byte("DECL type BetaType\n"))
	setup.Write(t, "denied/secret.go", []byte("DECL function SecretSym\n"))
	setup.Await(t)

	ctx := context.Background()
	if r, ok := cat.Trees.openReadyIndex(ctx, "p-fresh", root); ok || r != nil {
		if r != nil {
			_ = r.Close()
		}
		t.Fatal("openReadyIndex returned reader on fresh root with no index store")
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("openReadyIndex created %d tree stores, want 0", got)
	}

	walksCompletedBefore := workcount.For("catalog_walks_completed").Count(root.ID)
	walksFullBefore := workcount.For("catalog_walks_full").Count(root.ID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")

	ext := &stubDeclExtractor{version: "passive-v1"}
	admits := func(rel string) bool { return strings.HasPrefix(rel, "allowed/") }
	admitsDir := func(rel string) bool { return rel == "allowed" || strings.HasPrefix(rel, "allowed/") }

	// 1. Cold lookup with readtags-style Admits + AdmitsCacheKey scans cold without starting a tree index.
	cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-fresh",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: "readtags-allowed-only",
	})
	testutil.FailErr(t, "cold enumerate", err)
	if cold.Incomplete || cold.TreeWalks != 1 || cold.FilesScanned != 2 || len(cold.Rows) != 3 {
		t.Fatalf("cold enumerate = incomplete=%v walks=%d scanned=%d rows=%d",
			cold.Incomplete, cold.TreeWalks, cold.FilesScanned, len(cold.Rows))
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("cold enumerate created %d tree stores, want 0", got)
	}
	if got := watchAttachCalls.Load(); got != 0 {
		t.Fatalf("cold enumerate attached %d tree watches, want 0", got)
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - walksCompletedBefore; got != 0 {
		t.Fatalf("tree-index walks completed delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_walks_full").Count(root.ID) - walksFullBefore; got != 0 {
		t.Fatalf("tree-index full walks delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("tree-index catalog_write_admissions delta = %d, want 0", got)
	}

	// 2. Repeated lookup with same AdmitsCacheKey hits the zero-walk, zero-scan warm fast path without OpenIndex.
	callsBefore := ext.calls.Load()
	warm, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-fresh",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Prefix:         "Alpha",
		Extractor:      ext,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: "readtags-allowed-only",
	})
	testutil.FailErr(t, "warm enumerate", err)
	if warm.Incomplete || warm.TreeWalks != 0 || warm.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("warm enumerate = incomplete=%v walks=%d scanned=%d callsDelta=%d",
			warm.Incomplete, warm.TreeWalks, warm.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(warm.Rows) != 2 {
		t.Fatalf("warm enumerate rows = %+v, want 2 Alpha* rows", warm.Rows)
	}

	// 3. QueryWarmDeclarationsWithSummary also hits the warm fast path without OpenIndex.
	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID:      "p-fresh",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Prefix:         "Alpha",
		Extractor:      ext,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: "readtags-allowed-only",
	}, true, false)
	testutil.FailErr(t, "warm summary without OpenIndex", err)
	if !warmOK {
		t.Fatal("QueryWarmDeclarationsWithSummary returned warmOK=false, want true without OpenIndex")
	}
	defer snap.Close()
	if snap.TotalRows != 3 || len(snap.Rows) != 2 || !snap.Revalidate(ctx) {
		t.Fatalf("warm summary = total=%d rows=%d revalidate=%v", snap.TotalRows, len(snap.Rows), snap.Revalidate(ctx))
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("warm lookups created %d tree stores, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("tree-index catalog_write_admissions delta after warm lookups = %d, want 0", got)
	}
}

func TestPassiveOpenReadyIndexReopenedPersistedRootWarmWithoutTreeIndex(t *testing.T) {
	cat1, root, startWatch := newTestCatalogWithWatch(t, "r-passive-reopen")
	treeDir := cat1.Trees.treeDir
	setup := startWatch().Begin()
	setup.Write(t, "a.go", []byte("DECL function ReopenAlpha\n"))
	setup.Write(t, "b.go", []byte("DECL function ReopenBeta\n"))
	setup.Await(t)

	ctx := context.Background()
	ext1 := &stubDeclExtractor{version: "passive-v1"}

	// Session 1: populate persisted declaration DB without calling OpenIndex.
	cold, err := cat1.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext1,
	})
	testutil.FailErr(t, "session1 cold enumerate", err)
	if cold.Incomplete || cold.FilesScanned != 2 {
		t.Fatalf("session1 cold = %+v", cold)
	}
	testutil.FailErr(t, "drain session1", cat1.Drain(ctx))

	// Session 2: fresh Catalog pointing at the same persisted treeDir and watched root.
	cat2 := New()
	cat2.Trees.treeDir = treeDir
	t.Cleanup(func() { testutil.FailErr(t, "drain session2", cat2.Drain(context.Background())) })

	walksBefore := workcount.For("catalog_walks_completed").Count(root.ID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")
	ext2 := &stubDeclExtractor{version: "passive-v1"}

	// First lookup after reopen verifies persisted rows (0 files scanned) and establishes watched snapshot.
	reopen1, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext2,
	})
	testutil.FailErr(t, "session2 first enumerate", err)
	if reopen1.Incomplete || reopen1.TreeWalks != 1 || reopen1.FilesScanned != 0 || reopen1.FilesReused != 2 || ext2.calls.Load() != 0 {
		t.Fatalf("session2 first = incomplete=%v walks=%d scanned=%d reused=%d calls=%d",
			reopen1.Incomplete, reopen1.TreeWalks, reopen1.FilesScanned, reopen1.FilesReused, ext2.calls.Load())
	}

	// Second lookup after reopen hits the zero-walk, zero-scan warm fast path without OpenIndex.
	reopen2, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "ReopenAlpha",
		Extractor: ext2,
	})
	testutil.FailErr(t, "session2 second enumerate", err)
	if reopen2.Incomplete || reopen2.TreeWalks != 0 || reopen2.FilesScanned != 0 || ext2.calls.Load() != 0 || len(reopen2.Rows) != 1 {
		t.Fatalf("session2 second = incomplete=%v walks=%d scanned=%d calls=%d rows=%+v",
			reopen2.Incomplete, reopen2.TreeWalks, reopen2.FilesScanned, ext2.calls.Load(), reopen2.Rows)
	}

	// QueryWarmDeclarationsWithSummary also succeeds without OpenIndex.
	snap, warmOK, err := cat2.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Reopen",
		Extractor: ext2,
	}, false, false)
	testutil.FailErr(t, "session2 warm summary", err)
	if !warmOK {
		t.Fatal("session2 QueryWarmDeclarationsWithSummary returned warmOK=false, want true")
	}
	defer snap.Close()
	if snap.TotalRows != 2 || len(snap.Rows) != 2 || !snap.Revalidate(ctx) {
		t.Fatalf("session2 warm summary = total=%d rows=%d revalidate=%v", snap.TotalRows, len(snap.Rows), snap.Revalidate(ctx))
	}
	if got := indexStoreCount(cat2); got != 0 {
		t.Fatalf("reopened root created %d tree stores, want 0", got)
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - walksBefore; got != 0 {
		t.Fatalf("reopened root tree-index walks delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("reopened root catalog_write_admissions delta = %d, want 0", got)
	}
}

func TestPassiveOpenReadyIndexDirtyEditRevokedAuthorityDetachedAndReplacedRoot(t *testing.T) {
	t.Run("dirty edit invalidates watched warm snapshot", checkPassiveDirtyEdit)
	t.Run("revoked authority never leaks cached declarations", checkPassiveRevokedAuthority)
	t.Run("detached and replaced root never leaks or starts background work on replacement", checkPassiveReplacement)
}

func checkPassiveDirtyEdit(t *testing.T) {
	ctx := context.Background()
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-dirty")
	deliveries := startWatch()
	setup := deliveries.Begin()
	setup.Write(t, "a.go", []byte("DECL function OldName\n"))
	setup.Await(t)

	ext := &stubDeclExtractor{version: "passive-v1"}
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "initial enumerate", err)

	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Old",
		Extractor: ext,
	}, false, false)
	testutil.FailErr(t, "warm summary before edit", err)
	if !warmOK {
		t.Fatal("expected warm summary before edit")
	}
	defer snap.Close()

	// Mutate file and signal invalidation deterministically. The real edit
	// is delivered first; a delayed observer would correctly revoke the
	// rebuilt warm result.
	edit := deliveries.Begin()
	edit.Write(t, "a.go", []byte("DECL function NewName\n"))
	edit.Await(t)
	repochangetest.Touch(t, root.Path)
	cat.InvalidateRoot(root.Path, "a.go")

	if snap.Revalidate(ctx) {
		t.Fatal("warm summary Revalidate returned true after dirty edit")
	}

	after, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "enumerate after dirty edit", err)
	if len(after.Rows) != 1 || after.Rows[0].Name != "NewName" {
		t.Fatalf("after dirty edit rows = %+v, want [NewName]", after.Rows)
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("dirty edit recovery created %d tree stores, want 0", got)
	}

	// Subsequent lookup re-enters warm fast path.
	callsBefore := ext.calls.Load()
	rewarmed, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "NewName",
		Extractor: ext,
	})
	testutil.FailErr(t, "rewarmed enumerate", err)
	if rewarmed.TreeWalks != 0 || rewarmed.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(rewarmed.Rows) != 1 {
		t.Fatalf("rewarmed = walks=%d scanned=%d callsDelta=%d rows=%+v",
			rewarmed.TreeWalks, rewarmed.FilesScanned, ext.calls.Load()-callsBefore, rewarmed.Rows)
	}
}

func checkPassiveRevokedAuthority(t *testing.T) {
	ctx := context.Background()
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-revoke")
	setup := startWatch().Begin()
	setup.Write(t, "public/a.go", []byte("DECL function PublicSym\n"))
	setup.Write(t, "secret/b.go", []byte("DECL function SecretSym\n"))
	setup.Await(t)

	ext := &stubDeclExtractor{version: "passive-v1"}
	allowAll := func(string) bool { return true }
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-revoke",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         allowAll,
		AdmitsCacheKey: "scope-all",
	})
	testutil.FailErr(t, "warm broad enumerate", err)

	// Revoke secret/b.go.
	allowPublicOnly := func(rel string) bool { return strings.HasPrefix(rel, "public/") }
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-revoke",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         allowPublicOnly,
		AdmitsCacheKey: "scope-public",
	})
	testutil.FailErr(t, "revoked enumerate", err)
	if len(res.Rows) != 1 || res.Rows[0].Name != "PublicSym" {
		t.Fatalf("revoked enumerate leaked rows: %+v", res.Rows)
	}

	// QueryWarmDeclarationsWithSummary must decline when decl_files contains an unadmitted file.
	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID:      "p-revoke",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Prefix:         "Secret",
		Extractor:      ext,
		Admits:         allowPublicOnly,
		AdmitsCacheKey: "scope-public",
	}, false, false)
	testutil.FailErr(t, "revoked warm summary", err)
	if warmOK {
		snap.Close()
		t.Fatal("QueryWarmDeclarationsWithSummary succeeded despite unadmitted file in store")
	}
}

func checkPassiveReplacement(t *testing.T) {
	ctx := t.Context()
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-detach")
	setup := startWatch().Begin()
	setup.Write(t, "a.go", []byte("DECL function DetachedSym\n"))
	setup.Await(t)

	// Build a ready tree-index store first.
	testutil.WaitFor(t, "ready watched index before detach", func() bool {
		r, _, oErr := cat.Trees.OpenIndex(ctx, "p-detach", root, testDeadlineWait(t))
		if oErr != nil || r == nil {
			return false
		}
		p, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
		_ = r.Close()
		return pErr == nil && p.Clean() && len(frontier) == 0
	})

	// Passive openReadyIndex succeeds while store is live and complete.
	r, ok := cat.Trees.openReadyIndex(ctx, "p-detach", root)
	if !ok || r == nil {
		t.Fatal("openReadyIndex failed on ready live store")
	}
	_ = r.Close()

	// Fence the root binding: openReadyIndex must return false and EnumerateDeclarations must fail expired.
	releaseFence, err := cat.Trees.FenceBindings(ctx, "p-detach", []string{root.Path})
	testutil.FailErr(t, "fence bindings", err)
	if r2, ok2 := cat.Trees.openReadyIndex(ctx, "p-detach", root); ok2 || r2 != nil {
		if r2 != nil {
			_ = r2.Close()
		}
		t.Fatal("openReadyIndex succeeded on fenced root")
	}
	ext := &stubDeclExtractor{version: "passive-v1"}
	if _, enumErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-detach",
		Root:      root,
		Extractor: ext,
	}); !errors.Is(enumErr, pagedview.ErrExpired) {
		t.Fatalf("EnumerateDeclarations on fenced root err = %v, want ErrExpired", enumErr)
	}
	releaseFence()

	// Detach the root completely.
	testutil.FailErr(t, "release tree root", cat.Trees.ReleaseTreeRoot(ctx, root.Path))
	if r3, ok3 := cat.Trees.openReadyIndex(ctx, "p-detach", root); ok3 || r3 != nil {
		if r3 != nil {
			_ = r3.Close()
		}
		t.Fatal("openReadyIndex succeeded after ReleaseTreeRoot")
	}

	// Install a fresh, unstarted replacement indexStore under the same canonical key.
	cleaned, err := cleanRoots([]Root{root})
	testutil.FailErr(t, "clean root", err)
	key := indexStoreKey("p-detach", cleaned[0])
	replacement := &indexStore{
		stores: cat.Trees,
		storeCore: storeCore{
			instance:  pageCacheSerial.Add(1),
			projectID: "p-detach",
			root:      cleaned[0],
			full:      true,
			lastUsed:  time.Now(),
		},
	}
	cat.Trees.mu.Lock()
	cat.Trees.trees[key] = replacement
	cat.Trees.mu.Unlock()

	walksBefore := workcount.For("catalog_walks_completed").Count(root.ID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")

	// Passive openReadyIndex and EnumerateDeclarations must NOT start background work on replacement.
	if r4, ok4 := cat.Trees.openReadyIndex(ctx, "p-detach", root); ok4 || r4 != nil {
		if r4 != nil {
			_ = r4.Close()
		}
		t.Fatal("openReadyIndex succeeded on unstarted replacement store")
	}
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-detach",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "enumerate with unstarted replacement store", err)
	if res.Incomplete || len(res.Rows) != 1 || res.Rows[0].Name != "DetachedSym" {
		t.Fatalf("enumerate with replacement store = %+v", res)
	}

	replacement.mu.Lock()
	started := replacement.building || replacement.status.State != ""
	replacement.mu.Unlock()
	if started {
		t.Fatal("passive openReadyIndex started background work on replacement indexStore")
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - walksBefore; got != 0 {
		t.Fatalf("replacement store tree-index walks delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("replacement store catalog_write_admissions delta = %d, want 0", got)
	}
}

func TestPassiveOpenReadyIndexIndependentCatalogDiscoveryBeforeAndAfter(t *testing.T) {
	ctx := t.Context()

	t.Run("declaration lookups before OpenIndex and OpenPathCandidates", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-before")
		deliveries := startWatch()
		setup := deliveries.Begin()
		setup.Write(t, "pkg/alpha.go", []byte("DECL function Alpha\n"))
		setup.Write(t, "pkg/beta.go", []byte("DECL function Beta\n"))
		setup.Await(t)

		ext := &stubDeclExtractor{version: "passive-v1"}
		cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-before",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "cold enumerate before OpenIndex", err)
		if cold.Incomplete || len(cold.Rows) != 2 || indexStoreCount(cat) != 0 {
			t.Fatalf("cold before OpenIndex = incomplete=%v rows=%d stores=%d",
				cold.Incomplete, len(cold.Rows), indexStoreCount(cat))
		}

		// Independent catalog discovery starts and completes normally afterward.
		testutil.WaitFor(t, "OpenIndex completes after declaration lookups", func() bool {
			r, _, oErr := cat.Trees.OpenIndex(ctx, "p-before", root, testDeadlineWait(t))
			if oErr != nil || r == nil {
				return false
			}
			p, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
			_ = r.Close()
			return pErr == nil && p.Clean() && len(frontier) == 0
		})

		it, _, err := cat.Trees.OpenPathCandidates(ctx, "p-before", root, testDeadlineWait(t), PathCandidateQuery{
			Scope: FileScope{IncludeHidden: true},
			Kinds: []EntryKind{EntryKindRegular},
		})
		testutil.FailErr(t, "OpenPathCandidates after declaration lookups", err)
		defer func() { _ = it.Close() }()
		candidates := collectAllCandidates(t, ctx, it)
		if len(candidates) != 2 {
			t.Fatalf("OpenPathCandidates count = %d, want 2 (%+v)", len(candidates), candidates)
		}

		// Passive openReadyIndex now sees the ready store.
		r, ok := cat.Trees.openReadyIndex(ctx, "p-before", root)
		if !ok || r == nil {
			t.Fatal("openReadyIndex returned false after OpenIndex completed")
		}
		_ = r.Close()

		// Subsequent declaration lookup reuses persisted rows with zero tree walks and zero file scans.
		callsBefore := ext.calls.Load()
		warm, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-before",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Name:      "Alpha",
			Extractor: ext,
		})
		testutil.FailErr(t, "warm enumerate after OpenIndex", err)
		if warm.Incomplete || warm.TreeWalks != 0 || warm.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(warm.Rows) != 1 {
			t.Fatalf("warm after OpenIndex = incomplete=%v walks=%d scanned=%d callsDelta=%d rows=%+v",
				warm.Incomplete, warm.TreeWalks, warm.FilesScanned, ext.calls.Load()-callsBefore, warm.Rows)
		}
	})

	t.Run("OpenIndex before declaration lookups", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-after")
		deliveries := startWatch()
		setup := deliveries.Begin()
		setup.Write(t, "pkg/gamma.go", []byte("DECL function Gamma\n"))
		setup.Await(t)

		testutil.WaitFor(t, "OpenIndex completes before declaration lookups", func() bool {
			r, _, oErr := cat.Trees.OpenIndex(ctx, "p-after", root, testDeadlineWait(t))
			if oErr != nil || r == nil {
				return false
			}
			p, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
			_ = r.Close()
			return pErr == nil && p.Clean() && len(frontier) == 0
		})

		ext := &stubDeclExtractor{version: "passive-v1"}
		cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-after",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "cold enumerate with ready index", err)
		if cold.Incomplete || cold.TreeWalks != 0 || cold.FilesScanned != 1 || len(cold.Rows) != 1 {
			t.Fatalf("cold with ready index = incomplete=%v walks=%d scanned=%d rows=%+v",
				cold.Incomplete, cold.TreeWalks, cold.FilesScanned, cold.Rows)
		}

		it, _, err := cat.Trees.OpenPathCandidates(ctx, "p-after", root, testDeadlineWait(t), PathCandidateQuery{
			Scope: FileScope{IncludeHidden: true},
			Kinds: []EntryKind{EntryKindRegular},
		})
		testutil.FailErr(t, "OpenPathCandidates after ready declaration lookup", err)
		defer func() { _ = it.Close() }()
		candidates := collectAllCandidates(t, ctx, it)
		if len(candidates) != 1 || candidates[0].Path != "pkg/gamma.go" {
			t.Fatalf("OpenPathCandidates = %+v, want [pkg/gamma.go]", candidates)
		}
	})
}

type staticScopeProvider struct {
	scope *sourcescope.Scope
}

func (p staticScopeProvider) Catalog(context.Context, string) *sourcescope.Scope { return p.scope }

func TestPassiveOpenReadyIndexInvalidationRacingPublicationNeverResurrectsProof(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-race-pub")
	deliveries := startWatch()
	setup := deliveries.Begin()
	setup.Write(t, "a.go", []byte("DECL function InitialSym\n"))
	setup.Await(t)

	ctx := context.Background()
	store, err := cat.Trees.declarationStoreFor("p-race-pub", root)
	testutil.FailErr(t, "declarationStoreFor", err)

	// Race a real edit and explicit invalidation against publication. The
	// declindex store test separately isolates the guard at a fixed epoch.
	var fired atomic.Bool
	raced := deliveries.Begin()
	store.SetBeforeRecordWatched(func() {
		if fired.CompareAndSwap(false, true) {
			raced.Write(t, "a.go", []byte("DECL function RacedSym\n"))
			cat.InvalidateRoot(root.Path, "a.go")
		}
	})
	t.Cleanup(func() { store.SetBeforeRecordWatched(nil) })

	ext := &stubDeclExtractor{version: "passive-v1"}
	first, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "first enumerate with racing invalidation", err)
	if !fired.Load() {
		t.Fatal("beforeRecordWatched hook did not fire")
	}
	if first.Incomplete || len(first.Rows) != 1 || first.Rows[0].Name != "InitialSym" {
		t.Fatalf("first enumerate = %+v, want [InitialSym]", first)
	}

	// Because invalidation raced publication, no watched snapshot was stored.
	if snap, warmOK, wErr := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Initial",
		Extractor: ext,
	}, false, false); wErr != nil {
		testutil.FailErr(t, "warm summary after racing invalidation", wErr)
	} else if warmOK {
		snap.Close()
		t.Fatal("QueryWarmDeclarationsWithSummary succeeded despite invalidation racing publication")
	}

	// Only after rejection, let the real observer finish its own invalidation
	// before rebuilding. A later observer would correctly revoke recovery.
	raced.Await(t)
	// Next EnumerateDeclarations must NOT hit the fast warm path; it re-walks and sees RacedSym.
	second, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "second enumerate after racing invalidation", err)
	if second.TreeWalks != 1 || len(second.Rows) != 1 || second.Rows[0].Name != "RacedSym" {
		t.Fatalf("second enumerate = walks=%d rows=%+v, want walks=1 [RacedSym]", second.TreeWalks, second.Rows)
	}

	// Now warm summary succeeds, and a subsequent InvalidateRoot WITHOUT epoch advance
	// must atomically fail Revalidate under s.mu.
	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Raced",
		Extractor: ext,
	}, false, false)
	testutil.FailErr(t, "warm summary after recovery", err)
	if !warmOK {
		t.Fatal("expected warm summary after recovery")
	}
	defer snap.Close()
	if !snap.Revalidate(ctx) {
		t.Fatal("expected Revalidate=true before invalidation")
	}
	cat.InvalidateRoot(root.Path, "a.go")
	if snap.Revalidate(ctx) {
		t.Fatal("Revalidate returned true after racing InvalidateRoot without epoch advance")
	}
}

func TestPassiveOpenReadyIndexIgnoreAndBoundaryChangesWithoutSourceEdits(t *testing.T) {
	ctx := context.Background()

	t.Run("gitignore edit invalidates watched snapshot without source edits", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-gitignore")
		deliveries := startWatch()
		setup := deliveries.Begin()
		setup.Write(t, "a.go", []byte("DECL function KeepSym\n"))
		setup.Write(t, "gen/b.go", []byte("DECL function GenSym\n"))
		setup.Await(t)

		ext := &stubDeclExtractor{version: "passive-v1"}
		_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-gitignore",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "initial enumerate", err)

		snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
			ProjectID: "p-gitignore",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Prefix:    "Keep",
			Extractor: ext,
		}, false, false)
		testutil.FailErr(t, "warm summary before gitignore edit", err)
		if !warmOK {
			t.Fatal("expected warm summary before .gitignore edit")
		}
		defer snap.Close()

		// Edit .gitignore ONLY — do not touch a.go or gen/b.go.
		edit := deliveries.Begin()
		edit.Write(t, ".gitignore", []byte("gen/\n"))
		edit.Await(t)
		cat.InvalidateRoot(root.Path, ".gitignore")

		if snap.Revalidate(ctx) {
			t.Fatal("Revalidate returned true after .gitignore edit")
		}
		after, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-gitignore",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "enumerate after gitignore edit", err)
		if after.TreeWalks != 1 {
			t.Fatalf("after .gitignore edit TreeWalks = %d, want 1", after.TreeWalks)
		}
		if got := indexStoreCount(cat); got != 0 {
			t.Fatalf("gitignore invalidation created %d tree stores, want 0", got)
		}
	})

	t.Run("boundary policy change invalidates watched snapshot without filesystem edits", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-boundary")
		setup := startWatch().Begin()
		setup.Write(t, "a.go", []byte("DECL function KeepSym\n"))
		setup.Write(t, "gen/b.go", []byte("DECL function GenSym\n"))
		setup.Await(t)

		cfg, err := sourcescope.DefaultConfig()
		testutil.FailErr(t, "default sourcescope config", err)
		scopeAll := sourcescope.New(root.Path, sourcescope.Options{Plane: cfg.Catalog})
		drainAll := cat.SetScopes(staticScopeProvider{scope: scopeAll})
		t.Cleanup(func() { _ = drainAll(context.Background()) })

		ext := &stubDeclExtractor{version: "passive-v1"}
		first, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-boundary",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "enumerate under broad boundary", err)
		if len(first.Rows) != 2 {
			t.Fatalf("broad boundary rows = %+v, want 2", first.Rows)
		}

		snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
			ProjectID: "p-boundary",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Prefix:    "Gen",
			Extractor: ext,
		}, false, false)
		testutil.FailErr(t, "warm summary before boundary change", err)
		if !warmOK {
			t.Fatal("expected warm summary before boundary change")
		}
		defer snap.Close()

		// Change boundary policy in-memory to exclude gen/ with ZERO filesystem edits.
		planeOmitGen := cfg.Catalog
		planeOmitGen.BoundaryDirectories = append(append([]string(nil), cfg.Catalog.BoundaryDirectories...), "gen")
		scopeOmitGen := sourcescope.New(root.Path, sourcescope.Options{
			Plane: planeOmitGen,
		})
		drainOmit := cat.SetScopes(staticScopeProvider{scope: scopeOmitGen})
		t.Cleanup(func() { _ = drainOmit(context.Background()) })

		if snap.Revalidate(ctx) {
			t.Fatal("Revalidate returned true after boundary policy change")
		}

		after, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-boundary",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "enumerate after boundary change", err)
		if after.TreeWalks != 1 || len(after.Rows) != 1 || after.Rows[0].Name != "KeepSym" {
			t.Fatalf("after boundary change = walks=%d rows=%+v, want walks=1 [KeepSym]", after.TreeWalks, after.Rows)
		}
	})
}

func TestPassiveOpenReadyIndexInterleavedNarrowerAndBroaderAuthority(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-interleave")
	setup := startWatch().Begin()
	setup.Write(t, "public/a.go", []byte("DECL function PublicSym\n"))
	setup.Write(t, "secret/b.go", []byte("DECL function SecretSym\n"))
	setup.Await(t)

	ctx := context.Background()
	ext := &stubDeclExtractor{version: "passive-v1"}
	narrowAdmits := func(rel string) bool { return strings.HasPrefix(rel, "public/") }
	narrowAdmitsDir := func(rel string) bool { return rel == "public" || strings.HasPrefix(rel, "public/") }

	// 1. Cold narrower lookup skips secret/b.go -> records scoped watched snapshot (completeRoot=false).
	narrow1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-interleave",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         narrowAdmits,
		AdmitsDir:      narrowAdmitsDir,
		AdmitsCacheKey: "narrow",
	})
	testutil.FailErr(t, "narrow cold", err)
	if narrow1.TreeWalks != 1 || len(narrow1.Rows) != 1 || narrow1.Rows[0].Name != "PublicSym" {
		t.Fatalf("narrow1 = walks=%d rows=%+v", narrow1.TreeWalks, narrow1.Rows)
	}

	// 2. Repeated narrower lookup hits warm fast path (TreeWalks=0, FilesScanned=0).
	narrow2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-interleave",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Name:           "PublicSym",
		Extractor:      ext,
		Admits:         narrowAdmits,
		AdmitsDir:      narrowAdmitsDir,
		AdmitsCacheKey: "narrow",
	})
	testutil.FailErr(t, "narrow warm", err)
	if narrow2.TreeWalks != 0 || narrow2.FilesScanned != 0 || len(narrow2.Rows) != 1 {
		t.Fatalf("narrow2 = walks=%d scanned=%d rows=%+v", narrow2.TreeWalks, narrow2.FilesScanned, narrow2.Rows)
	}

	// 3. Interleaved broader lookup (Admits=nil) MUST NOT reuse the narrow snapshot:
	//    it walks, scans secret/b.go, returns both symbols, and upgrades to completeRoot=true.
	broad1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-interleave",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "broad interleaved", err)
	if broad1.TreeWalks != 1 || broad1.FilesScanned != 1 || len(broad1.Rows) != 2 {
		t.Fatalf("broad1 = walks=%d scanned=%d rows=%+v, want walks=1 scanned=1 rows=2",
			broad1.TreeWalks, broad1.FilesScanned, broad1.Rows)
	}

	// 4. Subsequent broader lookup AND narrower lookup BOTH hit the warm fast path
	//    with zero walks, zero scans, and zero leakage of SecretSym to narrow caller.
	callsBefore := ext.calls.Load()
	broad2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-interleave",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "SecretSym",
		Extractor: ext,
	})
	testutil.FailErr(t, "broad warm", err)
	if broad2.TreeWalks != 0 || broad2.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(broad2.Rows) != 1 {
		t.Fatalf("broad2 = walks=%d scanned=%d rows=%+v", broad2.TreeWalks, broad2.FilesScanned, broad2.Rows)
	}

	narrow3, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-interleave",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         narrowAdmits,
		AdmitsDir:      narrowAdmitsDir,
		AdmitsCacheKey: "narrow",
	})
	testutil.FailErr(t, "narrow warm after broad", err)
	if narrow3.TreeWalks != 0 || narrow3.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("narrow3 = walks=%d scanned=%d callsDelta=%d",
			narrow3.TreeWalks, narrow3.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(narrow3.Rows) != 1 || narrow3.Rows[0].Name != "PublicSym" {
		t.Fatalf("narrow3 leaked secret symbol: %+v", narrow3.Rows)
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("interleaved authority lookups created %d tree stores, want 0", got)
	}
}

type sequenceScopeProvider struct {
	calls  atomic.Int64
	first  *sourcescope.Scope
	others *sourcescope.Scope
}

func (p *sequenceScopeProvider) Catalog(context.Context, string) *sourcescope.Scope {
	if p.calls.Add(1) == 1 {
		return p.first
	}
	return p.others
}

func TestPassiveOpenReadyIndexPolicyExpansionBetweenToDeclQueryAndWatchState(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-policy-race")
	setup := startWatch().Begin()
	setup.Write(t, "a.go", []byte("DECL function KeepSym\n"))
	setup.Write(t, "gen/b.go", []byte("DECL function GenSym\n"))
	setup.Await(t)

	cfg, err := sourcescope.DefaultConfig()
	testutil.FailErr(t, "default sourcescope config", err)
	planeOmitGen := cfg.Catalog
	planeOmitGen.BoundaryDirectories = append(append([]string(nil), cfg.Catalog.BoundaryDirectories...), "gen")
	scopeOmitGen := sourcescope.New(root.Path, sourcescope.Options{
		Plane: planeOmitGen,
	})
	scopeAll := sourcescope.New(root.Path, sourcescope.Options{Plane: cfg.Catalog})

	// 1st Catalog() call (inside toDeclQuery) returns restrictive scopeOmitGen;
	// 2nd+ calls (inside WatchState and subsequent queries) return expanded scopeAll.
	provider := &sequenceScopeProvider{first: scopeOmitGen, others: scopeAll}
	drain := cat.SetScopes(provider)
	t.Cleanup(func() { _ = drain(context.Background()) })

	ctx := context.Background()
	ext := &stubDeclExtractor{version: "passive-v1"}

	// First call walks with restrictive Boundary (omitting gen/), while WatchState
	// observes expanded scopeAll -> WatchState must return Valid=false and MUST NOT
	// certify the incomplete walk under scopeAll.
	first, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-policy-race",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "first enumerate across policy expansion", err)
	if first.TreeWalks != 1 || len(first.Rows) != 1 || first.Rows[0].Name != "KeepSym" {
		t.Fatalf("first enumerate = walks=%d rows=%+v, want walks=1 [KeepSym]", first.TreeWalks, first.Rows)
	}

	// Fresh caller under expanded scopeAll must NOT reuse the incomplete snapshot;
	// it must walk, scan gen/b.go, and return both KeepSym and GenSym.
	second, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-policy-race",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "second enumerate under expanded policy", err)
	if second.TreeWalks != 1 || second.FilesScanned != 1 || len(second.Rows) != 2 {
		t.Fatalf("second enumerate = walks=%d scanned=%d rows=%+v, want walks=1 scanned=1 rows=2",
			second.TreeWalks, second.FilesScanned, second.Rows)
	}

	// Now that the expanded policy walk completed cleanly, the next lookup hits warm.
	callsBefore := ext.calls.Load()
	third, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-policy-race",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "GenSym",
		Extractor: ext,
	})
	testutil.FailErr(t, "third warm enumerate under expanded policy", err)
	if third.TreeWalks != 0 || third.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(third.Rows) != 1 {
		t.Fatalf("third enumerate = walks=%d scanned=%d callsDelta=%d rows=%+v",
			third.TreeWalks, third.FilesScanned, ext.calls.Load()-callsBefore, third.Rows)
	}
}

func TestPassiveNestedDeclarationProofTracksBothEpochs(t *testing.T) {
	t.Run("passive", func(t *testing.T) { checkNestedDeclarationProof(t, false) })
	t.Run("existing_catalog", func(t *testing.T) { checkNestedDeclarationProof(t, true) })
}

func checkNestedDeclarationProof(t *testing.T, existing bool) {
	cat, root, start := newTestCatalogWithWatch(t, "parent")
	deliveries := start()
	setup := deliveries.Begin()
	setup.Write(t, "nested/a.go", []byte("DECL function Initial\n"))
	setup.Await(t)
	// Exercise the real parent watcher before testing ordered epochs. Its
	// callbacks must drain before a lookup can assert a stable warm proof.
	before := repochange.CurrentEpoch(root.Path)
	edit := deliveries.Begin()
	edit.Write(t, "nested/a.go", []byte("DECL function Symbol\n"))
	edit.Await(t)
	if repochange.EpochCurrent(root.Path, before) {
		t.Fatalf("nested edit settled without advancing the parent epoch: before=%+v after=%+v", before, repochange.CurrentEpoch(root.Path))
	}
	inner := Root{ID: "nested", Path: filepath.Join(root.Path, "nested"), Within: root.Path}
	q := DeclarationQuery{Root: inner, ProjectID: "nested-project", Name: "Symbol", Extractor: &stubDeclExtractor{version: "nested-v1"}}
	if existing {
		testutil.WaitFor(t, "nested catalog ready", func() bool {
			idx, _, e := cat.Trees.OpenIndex(t.Context(), q.ProjectID, inner, testDeadlineWait(t))
			if idx == nil || e != nil {
				return false
			}
			defer func() { _ = idx.Close() }()
			return idx.Status.Complete
		})
		direct := inner
		direct.Within = ""
		if idx, ok := cat.Trees.openReadyIndex(t.Context(), q.ProjectID, direct); ok || idx != nil {
			if idx != nil {
				_ = idx.Close()
			}
			t.Fatal("attached query reused a scoped catalog from another watch root")
		}
	}
	wantLine := 1
	lookup := func(walks int) {
		t.Helper()
		r, err := cat.Trees.EnumerateDeclarations(t.Context(), q)
		testutil.FailErr(t, "nested lookup", err)
		if r.Incomplete || len(r.Rows) != 1 || r.Rows[0].Line != wantLine || r.TreeWalks != walks {
			t.Fatalf("nested result %+v, want %d walks", r, walks)
		}
	}
	lookup(1)
	// A parent change can advance the epoch first, then deliver its
	// observer invalidation after a new proof has already been published.
	// Each phase must revoke both the pinned summary and in-flight rows.
	for _, phase := range []struct {
		name       string
		invalidate func()
	}{
		{"parent advance", func() { repochangetest.Touch(t, root.Path) }},
		{"late parent delivery", func() { cat.InvalidateRoot(root.Path, "nested/a.go") }},
		{"nested advance", func() { repochangetest.Touch(t, inner.Path) }},
		{"late nested delivery", func() { cat.InvalidateRoot(inner.Path, "a.go") }},
	} {
		t.Log(phase.name)
		lookup(0)
		summaryQ := q
		summaryQ.Name, summaryQ.Prefix = "", "Sym"
		snap, ok, err := cat.Trees.QueryWarmDeclarationsWithSummary(t.Context(), summaryQ, true, true)
		testutil.FailErr(t, "nested summary", err)
		if !ok {
			t.Fatal("no nested warm summary")
		}
		if !snap.Revalidate(t.Context()) {
			snap.Close()
			t.Fatal("unexpected expired summary")
		}
		charges := 0
		q.RowBudget = func(int64) error {
			charges++
			phase.invalidate()
			return nil
		}
		r, err := cat.Trees.EnumerateDeclarations(t.Context(), q)
		current := snap.Revalidate(t.Context())
		snap.Close()
		if current {
			t.Fatal("nested summary survived invalidation")
		}
		if !errors.Is(err, pagedview.ErrExpired) || len(r.Rows) != 0 || charges != 1 {
			t.Fatalf("%s: rows=%v err=%v charges=%d", phase.name, r.Rows, err, charges)
		}
		q.RowBudget = nil
		lookup(1)
	}

	lookup(0)
	repochange.CloseRoot(root.Path)
	lookup(1)
	lookup(1)
	// A change in the unwatched interval must survive watch replacement.
	writeDeclFile(t, inner.Path, "a.go", "\nDECL function Symbol\n")
	wantLine = 2
	repochangetest.Watch(t, root.Path)
	repochangetest.SettleWatch(t, root.Path)
	lookup(1)
	lookup(0)
	// A nested root cannot borrow coverage from another attached watcher.
	wantLine = 1
	q.Root.Path = t.TempDir()
	writeDeclFile(t, q.Root.Path, "a.go", "DECL function Symbol\n")
	lookup(1)
	lookup(1)
}

func waitCatalogComplete(t *testing.T, cat *Catalog, projectID string, root Root) {
	t.Helper()
	var last TreeStatus
	testutil.WaitFor(t, "ready and complete declaration catalog", func() bool {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), projectID, root, 0)
		if status != last {
			t.Logf("warm catalog state: %+v", status)
			last = status
		}
		testutil.FailErr(t, "open warm catalog", err)
		if reader != nil {
			testutil.FailErr(t, "close warm reader", reader.Close())
		}
		if status.State == StateFailed || (!status.Refreshing && status.Error != "") {
			t.Fatalf("warm catalog failed: %+v", status)
		}
		return status.State == StateReady && status.Complete && !status.Refreshing
	})
}

func queryWarmSummaryForTest(
	t *testing.T,
	cat *Catalog,
	root Root,
	ext declindex.DeclarationExtractor,
	admits func(string) bool,
	cacheKey string,
) (declindex.WarmDeclarationPrefixResult, bool) {
	t.Helper()
	allowAll := func(string) bool { return true }
	res, ok, err := cat.Trees.QueryWarmDeclarationsWithSummary(context.Background(), DeclarationQuery{
		ProjectID:      "p1",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Prefix:         "Search",
		Admits:         admits,
		AdmitsDir:      allowAll,
		AdmitsCacheKey: cacheKey,
	}, true, true)
	testutil.FailErr(t, "warm summary "+cacheKey, err)
	if ok {
		res.Close()
	}
	return res, ok
}

func TestWarmDeclarationSummaryCacheIsolationAndPostEditInvalidation(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}

	writeDeclFile(t, rootDir, "pkg/a.go", "DECL function SearchOne\nDECL function HelperA\n")
	writeDeclFile(t, rootDir, "pkg/b.go", "DECL function SearchTwo\nDECL function HelperB\n")

	repochangetest.Acquire(t)
	repochangetest.Watch(t, rootDir)
	waitCatalogComplete(t, cat, "p1", root)

	ext := &stubDeclExtractor{version: "test-v1"}
	warm, err := cat.Trees.EnumerateDeclarations(context.Background(), DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "warm declarations", err)
	if warm.Incomplete || len(warm.Rows) != 4 {
		t.Fatalf("warm declarations = %+v, want complete with 4 rows", warm)
	}

	allowAll := func(string) bool { return true }
	denyB := func(rel string) bool { return rel != "pkg/b.go" }

	// 1. First warm summary populates the snapshot-keyed cache.
	res1, ok1 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !ok1 || res1.TotalRows != 4 || len(res1.Rows) != 2 {
		t.Fatalf("allow-all summary = (ok=%t total=%d rows=%d), want (true, 4, 2)", ok1, res1.TotalRows, len(res1.Rows))
	}

	// 2. Changed admission on the identical unchanged snapshot must not reuse
	// the cached allow-all admission proof (distinct key or empty key).
	if _, ok := queryWarmSummaryForTest(t, cat, root, ext, denyB, "deny-b"); ok {
		t.Fatalf("expected warm summary to decline when Admits denies pkg/b.go (distinct key)")
	}
	if _, ok := queryWarmSummaryForTest(t, cat, root, ext, denyB, ""); ok {
		t.Fatalf("expected warm summary to decline when Admits denies pkg/b.go (empty key)")
	}

	// 3. Repeated allow-all query on the unchanged snapshot matches exactly.
	res2, ok2 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !ok2 || res2.TotalRows != res1.TotalRows || res2.LogicalBytes != res1.LogicalBytes {
		t.Fatalf("repeat summary mismatch: got (ok=%t %d,%d) want (true %d,%d)", ok2, res2.TotalRows, res2.LogicalBytes, res1.TotalRows, res1.LogicalBytes)
	}

	// 4. Edit pkg/a.go, invalidate, verify stale cache rejection, then let the
	// OS watcher observe the edit and settle the catalog before rewarming so
	// delayed FSEvents delivery cannot bump RepoEpoch after rewarm.
	beforeEditEpoch := repochange.CurrentEpoch(rootDir)
	writeDeclFile(t, rootDir, "pkg/a.go", "DECL function SearchOne\nDECL function SearchThreeAdded\nDECL function HelperA\n")
	cat.InvalidateRoot(rootDir, "pkg/a.go")

	if _, ok := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all"); ok {
		t.Fatalf("expected stale summary cache to be rejected after edit/invalidation")
	}

	testutil.WaitFor(t, "watcher observed pkg/a.go edit", func() bool {
		return repochange.CurrentEpoch(rootDir).Value > beforeEditEpoch.Value
	})
	waitCatalogComplete(t, cat, "p1", root)
	rewarm, err := cat.Trees.EnumerateDeclarations(context.Background(), DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "rewarm declarations after edit", err)
	if rewarm.Incomplete || len(rewarm.Rows) != 5 {
		t.Fatalf("rewarm declarations = %+v, want complete with 5 rows", rewarm)
	}

	resAfter1, okAfter1 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !okAfter1 || resAfter1.TotalRows != 5 || len(resAfter1.Rows) != 3 || resAfter1.LogicalBytes <= res1.LogicalBytes {
		t.Fatalf("post-edit summary #1 = (ok=%t total=%d rows=%d bytes=%d), want (true, 5, 3, >%d)",
			okAfter1, resAfter1.TotalRows, len(resAfter1.Rows), resAfter1.LogicalBytes, res1.LogicalBytes)
	}

	resAfter2, okAfter2 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !okAfter2 || resAfter2.TotalRows != resAfter1.TotalRows || resAfter2.LogicalBytes != resAfter1.LogicalBytes || len(resAfter2.Rows) != 3 {
		t.Fatalf("post-edit summary #2 mismatch: got (ok=%t %d,%d,%d) want (true %d,%d,3)",
			okAfter2, resAfter2.TotalRows, resAfter2.LogicalBytes, len(resAfter2.Rows), resAfter1.TotalRows, resAfter1.LogicalBytes)
	}
}
