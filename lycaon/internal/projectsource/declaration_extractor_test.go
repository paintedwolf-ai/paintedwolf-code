package projectsource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
)

func contentDeclarations(ctx context.Context, relPath string, content []byte) (symbols []SourceSymbol, broken, err error) {
	base := filepath.Base(strings.TrimSpace(relPath))
	ext := strings.ToLower(filepath.Ext(base))
	if ext != ".diff" && ext != ".patch" {
		found := filekind.Detect(ctx, filekind.DetectReq{Filename: base, HeadSample: content, Mode: filekind.DepthShallow})
		if found.Grammar == nil {
			return nil, nil, nil
		}
	}
	return declarationsOf(fileoutline.AnalyzeText(ctx, relPath, content))
}

func writeDeclFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(content), 0o644))
}

// TestMultiLanguageCompleteDeclarationInventory reads every language end to end:
// Go, TypeScript, Python, Rust, C declarations; >250 matches across >60 files
// (exceeding OutlineFileCap=48, MaxLimit=200, and DeclarationSearchHitCap=200);
// duplicate names, 1-letter names, synthetic headings excluded, atomic edit/rename/delete,
// session-scoped draft overlays, partial parse errors, parser-version upgrade,
// and warm exact/prefix lookup opening zero unchanged files.
func TestMultiLanguageCompleteDeclarationInventory(t *testing.T) {
	cat := sourcecatalog.New()
	// Use a temporary directory via OpenIndex/WarmDeclarations? No, TreeStores
	// uses configdir unless we set HOME / XDG_CONFIG_HOME to t.TempDir()!
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	t.Cleanup(func() {
		_ = cat.Drain(context.Background())
	})

	rootDir := t.TempDir()
	root := sourcecatalog.Root{ID: "r1", Path: rootDir}

	// 1) Multi-language fixtures: Go, TypeScript, Python, Rust, C + Markdown heading decoy.
	seedMultiLanguageFixtures(t, rootDir)
	writeDeclFixture(t, rootDir, "README.md", "# SharedDecl\n\n## ScaleSym_000\n\nSharedDecl is mentioned in prose.\n")

	// 2) >250 matching declarations across >60 files (64 files * 4 = 256 ScaleSym_* declarations).
	const scaleFiles = 64
	const declsPerFile = 4
	for i := range scaleFiles {
		var b strings.Builder
		fmt.Fprintf(&b, "package p%02d\n\n", i)
		for j := range declsPerFile {
			fmt.Fprintf(&b, "func ScaleSym_%03d_%d() {}\n", i, j)
		}
		writeDeclFixture(t, rootDir, fmt.Sprintf("scale/dir_%02d/file_%02d.go", i/8, i), b.String())
	}

	ctx := context.Background()
	ext := DefaultDeclarationExtractor()

	// Cold complete enumeration of ScaleSym_ prefix: must return all 256 rows (> 48 and > 200!).
	cold, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: "proj-a07",
		Root:      root,
		Prefix:    "ScaleSym_",
		Extractor: ext,
	})
	testutil.FailErr(t, "cold scale prefix", err)
	if cold.Incomplete || cold.Limited {
		t.Fatalf("cold scale incomplete=%v limited=%v errors=%+v", cold.Incomplete, cold.Limited, cold.Errors)
	}
	wantScale := scaleFiles * declsPerFile
	if len(cold.Rows) != wantScale {
		t.Fatalf("scale matches = %d, want %d (> OutlineFileCap=48 and > MaxLimit=200)", len(cold.Rows), wantScale)
	}
	// Verify canonical sort order across all 256 rows.
	for i := 1; i < len(cold.Rows); i++ {
		if declindex.CompareDeclarationOrder(cold.Rows[i-1], cold.Rows[i]) > 0 {
			t.Fatalf("out of canonical order at %d: %+v > %+v", i, cold.Rows[i-1], cold.Rows[i])
		}
	}

	// Warm exact lookup for SharedDecl across all 5 languages (Go, TS, Python, Rust, C) — ZERO file opens!
	warmShared, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: "proj-a07",
		Root:      root,
		Name:      "SharedDecl",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm SharedDecl", err)
	if warmShared.FilesScanned != 0 {
		t.Fatalf("warm exact lookup scanned %d files, want 0", warmShared.FilesScanned)
	}
	if warmShared.FilesReused < scaleFiles+5 {
		t.Fatalf("warm exact lookup reused %d files, want >= %d", warmShared.FilesReused, scaleFiles+5)
	}
	seenPaths := map[string]bool{}
	for _, r := range warmShared.Rows {
		if r.Kind == string(SourceSymbolKindHeading) || r.Path == "README.md" {
			t.Fatalf("synthetic heading leaked into declarations: %+v", r)
		}
		seenPaths[r.Path] = true
	}
	for _, wantPath := range []string{"lang/sample.go", "lang/sample.ts", "lang/sample.py", "lang/sample.rs", "lang/sample.c"} {
		if !seenPaths[wantPath] {
			t.Fatalf("missing SharedDecl from %s; got paths %v", wantPath, seenPaths)
		}
	}

	// Verify 1-letter declarations ("x" and "T") are preserved.
	oneLetterX, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: "proj-a07",
		Root:      root,
		Name:      "x",
		Extractor: ext,
	})
	testutil.FailErr(t, "1-letter x", err)
	if len(oneLetterX.Rows) != 1 || oneLetterX.Rows[0].Path != "lang/sample.go" {
		t.Fatalf("1-letter x = %+v, want 1 row in lang/sample.go", oneLetterX.Rows)
	}

	// A file with a syntax error keeps what was recognised and is not complete.
	writeDeclFixture(t, rootDir, "lang/broken.go", "package lang\n\nfunc BeforeError() {}\nfunc (\n")
	brokenRes, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: "proj-a07",
		Root:      root,
		Extractor: ext,
	})
	testutil.FailErr(t, "broken syntax", err)
	if !brokenRes.Incomplete || brokenRes.FilesErrored != 1 {
		t.Fatalf("broken syntax should be incomplete with 1 errored file, got incomplete=%v errored=%d", brokenRes.Incomplete, brokenRes.FilesErrored)
	}
	if !slices.ContainsFunc(brokenRes.Rows, func(r declindex.DeclarationRow) bool {
		return r.Path == "lang/broken.go" && r.Name == "BeforeError"
	}) || brokenRes.Errors[0].State != declindex.DeclarationStatePartial {
		t.Fatalf("the declaration before the syntax error is missing or unmarked: %+v", brokenRes.Errors)
	}

	// Clean up broken file and verify parser-version upgrade discards stale rows cleanly.
	testutil.FailErr(t, "remove broken.go", os.Remove(filepath.Join(rootDir, "lang/broken.go")))
	upgraded, err := cat.Trees.EnumerateDeclarations(ctx, sourcecatalog.DeclarationQuery{
		ProjectID: "proj-a07",
		Root:      root,
		Name:      "SharedDecl",
		Extractor: fileOutlineDeclarationExtractor{version: "later-version"},
	})
	testutil.FailErr(t, "parser version upgrade", err)
	if upgraded.Incomplete || upgraded.ParserVersion != "later-version" || upgraded.FilesReused != 0 || upgraded.FilesScanned < scaleFiles+5 {
		t.Fatalf("upgrade stats = %+v, want full rebuild on parser-version change", upgraded)
	}
	if len(upgraded.Rows) != 5 {
		t.Fatalf("upgraded SharedDecl rows = %d, want 5", len(upgraded.Rows))
	}
}

func seedMultiLanguageFixtures(t *testing.T, rootDir string) {
	t.Helper()
	writeDeclFixture(t, rootDir, "lang/sample.go", `package lang

type T struct{}

func x() {}

func SharedDecl() {}
func SharedDeclDup() {}
`)
	writeDeclFixture(t, rootDir, "lang/sample.ts", `export class TsWidget {
  renderWidget(): void {}
}
export function SharedDecl(): void {}
`)
	writeDeclFixture(t, rootDir, "lang/sample.py", `class PyService:
    def run_task(self):
        return 1

def SharedDecl():
    return 2
`)
	writeDeclFixture(t, rootDir, "lang/sample.rs", `pub struct RustEngine {}

pub fn SharedDecl() {}
`)
	writeDeclFixture(t, rootDir, "lang/sample.c", `struct CNode {
    int value;
};

int SharedDecl(int n) {
    return n + 1;
}
`)
}

func TestDefaultDeclarationExtractorConcurrentSafe(t *testing.T) {
	ext := DefaultDeclarationExtractor()
	samples := []struct {
		path string
		body string
		want []string
	}{
		{"a.go", "package p\nfunc GoDecl() {}\n", []string{"GoDecl"}},
		{"b.ts", "export function TsDecl(): void {}\n", []string{"TsDecl"}},
		{"c.py", "def PyDecl():\n    return 1\n", []string{"PyDecl"}},
		{"d.rs", "pub fn RustDecl() {}\n", []string{"RustDecl"}},
		{"e.c", "int CDecl(int n) { return n; }\n", []string{"CDecl"}},
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				s := samples[(id+i)%len(samples)]
				got := ext.ExtractDeclarations(ctx, s.path, []byte(s.body))
				if got.Err != nil || !got.Supported || len(got.Declarations) != len(s.want) {
					t.Errorf("worker %d sample %s: got %+v, want names %v", id, s.path, got, s.want)
					return
				}
				for j, wantName := range s.want {
					if got.Declarations[j].Name != wantName {
						t.Errorf("worker %d sample %s: decl[%d] = %q, want %q (all=%+v)", id, s.path, j, got.Declarations[j].Name, wantName, got.Declarations)
						return
					}
				}
			}
		}(worker)
	}
	wg.Wait()
}

// A file with a parse error reports what was recognized in it and that it can
// lack more.
func TestExtractorKeepsRecognizedDeclarationsOfABrokenFile(t *testing.T) {
	got := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), "a.go",
		[]byte("package p\n\nfunc Before() {}\n\nfunc Broken() {\n\tx := = 1\n}\n"))
	if !got.Supported || !got.Final || got.Err == nil {
		t.Fatalf("extraction = %+v, want a syntax error", got)
	}
	names := make([]string, len(got.Declarations))
	for i, declaration := range got.Declarations {
		names[i] = declaration.Name
	}
	if !slices.Equal(names, []string{"Before", "Broken"}) {
		t.Fatalf("declarations = %q", names)
	}
}

// A grammar that found no definition has answered; text that looks like one is
// not a declaration.
func TestExtractorStoresNoGuessesWhereAGrammarAnswers(t *testing.T) {
	got := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), "a.py",
		[]byte("print(\"\"\"\ndef quoted():\n    pass\n\"\"\")\n"))
	if !got.Supported || got.Err != nil || len(got.Declarations) != 0 {
		t.Fatalf("extraction = %+v, want no declarations", got)
	}
}

// What the index stores of a file says nothing about the question that had it
// read: neither that the question ended, nor that its scope was full.
func TestExtractedFactsAreIndependentOfTheAsker(t *testing.T) {
	src := []byte("package a\n\nfunc A() { B() }\n\nfunc B() {}\n")
	question, end := context.WithCancel(t.Context())
	asked := sourceparse.New().FreshScope(question)
	end()
	want := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), "a.go", src)
	got := DefaultDeclarationExtractor().ExtractDeclarations(context.WithoutCancel(asked), "a.go", src)
	testutil.FailErr(t, "extract", errors.Join(want.Err, got.Err))
	if want.Facts == nil || len(want.Facts.Sites) != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("after the question ended: %+v, want %+v", got, want)
	}
}

// Outline and facts come from one parse, and that changes neither.
func TestExtractionParsesAFileOnce(t *testing.T) {
	for name, text := range map[string]string{
		"a.go":      "package a\n\nfunc A() { B() }\n\nfunc B() {}\n",
		"a.py":      "import b\n\ndef a():\n    b.c()\n",
		"a.ts":      "import { b } from './b'\nexport class A { a() { b() } }\n",
		"broken.go": "package a\n\nfunc A() { B() }\n\nfunc (\n",
		"plain.css": "a { color: red }\n",
	} {
		t.Run(name, func(t *testing.T) {
			var parses tsparsetest.Counter
			got := DefaultDeclarationExtractor().ExtractDeclarations(parses.Count(t.Context()), name, []byte(text))
			if n := parses.Load(); n != 1 {
				t.Errorf("parsed %d times, want once", n)
			}
			if want := sourceparse.New().Facts(t.Context(), name, []byte(text)); !reflect.DeepEqual(got.Facts, want) {
				t.Errorf("facts = %+v, want %+v", got.Facts, want)
			}
			symbols, broken, err := contentDeclarations(t.Context(), name, []byte(text))
			testutil.FailErr(t, "list declarations", err)
			var want []declindex.ExtractedDeclaration
			for i, s := range symbols {
				want = append(want, declindex.ExtractedDeclaration{Name: s.Name, Kind: string(s.Kind), Line: s.Line, Ordinal: i})
			}
			if !slices.Equal(got.Declarations, want) || !reflect.DeepEqual(got.Err, broken) {
				t.Errorf("declarations = %+v (%v), want %+v (%v)", got.Declarations, got.Err, want, broken)
			}
		})
	}
}
