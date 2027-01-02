package testcorpus_test

import (
	"go/parser"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/testcorpus"
)

func TestCorpusSelectionAndLookup(t *testing.T) {
	root := fixtureTree(t)
	corpus, err := testcorpus.Load(root, testcorpus.Options{Extensions: []string{"go", ".ts"}})
	testutil.FailErr(t, "load corpus", err)

	files := corpus.Files()
	got := make([]string, 0, len(files))
	for _, file := range files {
		got = append(got, file.Rel)
	}
	want := []string{"a.go", "nested/b_test.go", "nested/c.ts"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	file, ok := corpus.File("./nested/b_test.go")
	if !ok || file.Text() != "package nested\n" {
		t.Fatalf("lookup = (%q, %v)", file.Text(), ok)
	}
	under := corpus.Under("nested")
	if len(under) != 2 {
		t.Fatalf("under nested = %d files, want 2", len(under))
	}
}

func TestCorpusUsesDefaultAndExplicitDirectorySkips(t *testing.T) {
	root := fixtureTree(t)
	writeFixture(t, root, "vendor/skipped.go", "package skipped\n")
	writeFixture(t, root, "custom/skipped.go", "package skipped\n")

	defaults, err := testcorpus.Load(root, testcorpus.Options{Extensions: []string{".go"}})
	testutil.FailErr(t, "load default corpus", err)
	if _, ok := defaults.File("vendor/skipped.go"); ok {
		t.Fatal("default corpus included vendor")
	}
	explicit, err := testcorpus.Load(root, testcorpus.Options{
		Extensions:      []string{".go"},
		SkipDirectories: []string{"custom"},
	})
	testutil.FailErr(t, "load explicit corpus", err)
	if _, ok := explicit.File("vendor/skipped.go"); !ok {
		t.Fatal("explicit skip set unexpectedly retained defaults")
	}
	if _, ok := explicit.File("custom/skipped.go"); ok {
		t.Fatal("explicit corpus included custom skip directory")
	}
}

func TestGoCorpusSharesSourceAndPositions(t *testing.T) {
	root := fixtureTree(t)
	corpus, err := testcorpus.LoadGo(root, testcorpus.Options{}, parser.ParseComments|parser.SkipObjectResolution)
	testutil.FailErr(t, "load Go corpus", err)
	if got := len(corpus.Files()); got != 2 {
		t.Fatalf("Go files = %d, want 2", got)
	}
	if got := len(corpus.Production()); got != 1 {
		t.Fatalf("production files = %d, want 1", got)
	}
	if got := len(corpus.Tests()); got != 1 {
		t.Fatalf("test files = %d, want 1", got)
	}
	for _, file := range corpus.Files() {
		if corpus.Fset.Position(file.AST.Pos()).Filename != file.Path {
			t.Fatalf("position filename does not match %s", file.Path)
		}
		if len(file.Bytes()) == 0 {
			t.Fatalf("source bytes missing for %s", file.Rel)
		}
	}
}

func TestLoaderCachesNormalizedOptions(t *testing.T) {
	root := fixtureTree(t)
	var loader testcorpus.Loader
	first, err := loader.Load(root, testcorpus.Options{Extensions: []string{"go", ".ts"}})
	testutil.FailErr(t, "first load", err)
	second, err := loader.Load(root, testcorpus.Options{Extensions: []string{".ts", ".go", ".go"}})
	testutil.FailErr(t, "second load", err)
	if first != second {
		t.Fatal("normalized equivalent options did not share a corpus")
	}
}

func TestGoLoaderCachesParserMode(t *testing.T) {
	root := fixtureTree(t)
	var loader testcorpus.GoLoader
	first, err := loader.Load(root, testcorpus.Options{}, parser.SkipObjectResolution)
	testutil.FailErr(t, "first Go load", err)
	second, err := loader.Load(root, testcorpus.Options{}, parser.SkipObjectResolution)
	testutil.FailErr(t, "second Go load", err)
	if first != second {
		t.Fatal("equivalent Go loads did not share a corpus")
	}
	withComments, err := loader.Load(root, testcorpus.Options{}, parser.ParseComments|parser.SkipObjectResolution)
	testutil.FailErr(t, "Go load with comments", err)
	if first == withComments {
		t.Fatal("different parser modes shared a corpus")
	}
}

func TestLoadRejectsFileRoot(t *testing.T) {
	root := fixtureTree(t)
	if _, err := testcorpus.Load(filepath.Join(root, "a.go"), testcorpus.Options{}); err == nil {
		t.Fatal("Load accepted a file as its root")
	}
}

func TestCorpusIsASnapshot(t *testing.T) {
	root := fixtureTree(t)
	var loader testcorpus.Loader
	corpus, err := loader.Load(root, testcorpus.Options{Extensions: []string{".go"}})
	testutil.FailErr(t, "load snapshot", err)
	writeFixture(t, root, "a.go", "package changed\n")
	writeFixture(t, root, "later.go", "package later\n")

	file, ok := corpus.File("a.go")
	if !ok || file.Text() != "package root\n" {
		t.Fatalf("cached source = (%q, %v), want original snapshot", file.Text(), ok)
	}
	if _, ok := corpus.File("later.go"); ok {
		t.Fatal("cached corpus changed after a file was added")
	}
	bytes := file.Bytes()
	bytes[0] = 'X'
	if file.Text() != "package root\n" {
		t.Fatal("mutating returned bytes changed the cached snapshot")
	}
}

func TestLoaderCoalescesConcurrentLoads(t *testing.T) {
	root := fixtureTree(t)
	var loader testcorpus.Loader
	const workers = 32
	results := make(chan *testcorpus.Corpus, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			corpus, err := loader.Load(root, testcorpus.Options{Extensions: []string{"go", ".ts"}})
			results <- corpus
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		testutil.FailErr(t, "concurrent load", err)
	}
	var first *testcorpus.Corpus
	for corpus := range results {
		if first == nil {
			first = corpus
			continue
		}
		if corpus != first {
			t.Fatal("concurrent equivalent loads returned different snapshots")
		}
	}
}

func TestLoadGoReportsTheSourcePath(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "broken.go", "package")
	_, err := testcorpus.LoadGo(root, testcorpus.Options{}, parser.SkipObjectResolution)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(root, "broken.go")) {
		t.Fatalf("parse error = %v, want source path", err)
	}
}

func TestLoadDoesNotFollowSymlinkedFiles(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.go")
	writeFixture(t, filepath.Dir(outside), filepath.Base(outside), "package outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "linked.go")); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	corpus, err := testcorpus.Load(root, testcorpus.Options{Extensions: []string{".go"}})
	testutil.FailErr(t, "load corpus with symlink", err)
	if len(corpus.Files()) != 0 {
		t.Fatalf("symlinked source escaped corpus root: %+v", corpus.Files())
	}
}

func TestLoadFollowsSymlinkedRootWithoutFollowingNestedSymlinks(t *testing.T) {
	target := fixtureTree(t)
	writeFixture(t, target, "vendor/skipped.go", "package skipped\n")

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.go")
	writeFixture(t, outsideDir, "outside.go", "package outside\n")
	if err := os.Symlink(outsideFile, filepath.Join(target, "nested", "linked_file.go")); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(target, "nested", "linked_dir")); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}

	linkParent := t.TempDir()
	linkedRoot := filepath.Join(linkParent, "corpus-link")
	if err := os.Symlink(target, linkedRoot); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}

	corpus, err := testcorpus.Load(linkedRoot, testcorpus.Options{Extensions: []string{"go", ".ts"}})
	testutil.FailErr(t, "load corpus through symlinked root", err)

	got := make([]string, 0, len(corpus.Files()))
	for _, file := range corpus.Files() {
		got = append(got, file.Rel)
		wantPath := filepath.Join(linkedRoot, filepath.FromSlash(file.Rel))
		if file.Path != wantPath {
			t.Fatalf("file.Path = %q, want %q", file.Path, wantPath)
		}
	}
	want := []string{"a.go", "nested/b_test.go", "nested/c.ts"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("symlinked root files = %v, want %v", got, want)
	}

	goCorpus, err := testcorpus.LoadGo(linkedRoot, testcorpus.Options{}, parser.SkipObjectResolution)
	testutil.FailErr(t, "load Go corpus through symlinked root", err)
	goGot := make([]string, 0, len(goCorpus.Files()))
	for _, file := range goCorpus.Files() {
		goGot = append(goGot, file.Rel)
	}
	if !reflect.DeepEqual(goGot, []string{"a.go", "nested/b_test.go"}) {
		t.Fatalf("symlinked root Go files = %v, want [a.go nested/b_test.go]", goGot)
	}
	sub, err := goCorpus.Sub(filepath.Join(linkedRoot, "nested"))
	testutil.FailErr(t, "sub under symlinked root", err)
	if files := sub.Files(); len(files) != 1 || files[0].Rel != "b_test.go" {
		t.Fatalf("sub under symlinked root = %+v, want [b_test.go]", files)
	}

	linkedFileRoot := filepath.Join(linkParent, "file-link.go")
	if err := os.Symlink(filepath.Join(target, "a.go"), linkedFileRoot); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	if _, err := testcorpus.Load(linkedFileRoot, testcorpus.Options{}); err == nil {
		t.Fatal("Load accepted a symlink to a regular file as its root")
	}
}

func TestGoCorpusSubReusesParsedASTs(t *testing.T) {
	root := fixtureTree(t)
	full, err := testcorpus.LoadGo(root, testcorpus.Options{}, parser.ParseComments|parser.SkipObjectResolution)
	testutil.FailErr(t, "load full Go corpus", err)

	same, err := full.Sub(root)
	testutil.FailErr(t, "sub self", err)
	if same != full {
		t.Fatal("Sub(root) did not return the original corpus")
	}

	nestedDir := filepath.Join(root, "nested")
	sub, err := full.Sub(nestedDir)
	testutil.FailErr(t, "sub nested", err)
	if sub.Fset != full.Fset {
		t.Fatal("Sub did not reuse parent FileSet")
	}
	files := sub.Files()
	if len(files) != 1 || files[0].Rel != "b_test.go" {
		t.Fatalf("Sub files = %+v, want [b_test.go]", files)
	}
	if files[0].AST != full.Under("nested")[0].AST {
		t.Fatal("Sub did not reuse parent AST pointer")
	}

	if _, err := full.Sub(t.TempDir()); err == nil {
		t.Fatal("Sub accepted directory outside corpus root")
	}
}

func fixtureTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFixture(t, root, "a.go", "package root\n")
	writeFixture(t, root, "nested/b_test.go", "package nested\n")
	writeFixture(t, root, "nested/c.ts", "export const c = true\n")
	writeFixture(t, root, "nested/d.txt", "ignored\n")
	return root
}

func writeFixture(t *testing.T, root, rel, data string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		testutil.FailErr(t, "create fixture directory", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		testutil.FailErr(t, "write fixture", err)
	}
}
