package declindex

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/testutil"
)

// factExtractor gives every file one fact that follows from its bytes, and
// reports files that hold "broken" as unparsed.
type factExtractor struct{ version string }

func (e factExtractor) ParserVersion() string { return e.version }

func (e factExtractor) ExtractDeclarations(_ context.Context, path string, content []byte) DeclarationExtraction {
	text := string(content)
	facts := &filefacts.File{Path: path, Lang: "go", Size: int64(len(content)), Decls: []filefacts.Decl{{Name: text}}}
	if text == "broken" {
		return DeclarationExtraction{Supported: true, SyntaxError: true, Err: os.ErrInvalid, Facts: facts}
	}
	return DeclarationExtraction{Supported: true, Facts: facts, Declarations: []ExtractedDeclaration{{Name: text, Kind: "function", Line: 1}}}
}

func TestFactsFollowTheContentOfEachFile(t *testing.T) {
	mgr, dir := newTestManager(t), t.TempDir()
	write := func(path, text string) {
		t.Helper()
		testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(dir, path), []byte(text), 0o644))
	}
	check := func(step, version string, want map[string]string) {
		t.Helper()
		_, err := mgr.Enumerate(t.Context(), "p|r", Query{ProjectID: "p", RootID: "r", RootPath: dir, Extractor: factExtractor{version}})
		testutil.FailErr(t, "enumerate "+step, err)
		store, err := mgr.StoreFor("p|r", "p", "r", dir)
		testutil.FailErr(t, "store "+step, err)
		db, _, release, err := store.acquireDB(t.Context(), version)
		testutil.FailErr(t, "open "+step, err)
		defer release()
		tx, err := db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin "+step, err)
		defer func() { _ = tx.Rollback() }()
		r := filefacts.NewReader(t.Context(), tx)
		defer func() { testutil.FailErr(t, "close reader", r.Close()) }()
		heads, err := r.Heads()
		testutil.FailErr(t, "list "+step, err)
		if len(heads) != len(want) {
			t.Errorf("%s: %d files have facts, want %d", step, len(heads), len(want))
		}
		for _, h := range heads {
			decls, err := r.Decls(h.ID)
			testutil.FailErr(t, "read "+step, err)
			if len(decls) != 1 || decls[0].Name != want[h.Path] {
				t.Errorf("%s: %s holds %+v, want %q", step, h.Path, decls, want[h.Path])
			}
		}
	}

	write("a.go", "one")
	write("b.go", "two")
	write("c.go", "broken")
	check("fill", "1", map[string]string{"a.go": "one", "b.go": "two", "c.go": "broken"})
	write("a.go", "other")
	write("c.go", "mended")
	testutil.FailErr(t, "remove", os.Remove(filepath.Join(dir, "b.go")))
	check("change", "1", map[string]string{"a.go": "other", "c.go": "mended"})
	check("new version", "2", map[string]string{"a.go": "other", "c.go": "mended"})
}
