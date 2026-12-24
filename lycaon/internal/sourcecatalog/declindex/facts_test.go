package declindex

import (
	"context"
	"maps"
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

func (factExtractor) Provides(context.Context, string, []byte) bool { return true }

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
	check := func(step, version string, drafts map[string][]byte, want map[string]string) {
		t.Helper()
		got := map[string]string{}
		_, err := mgr.ReadFacts(t.Context(), "p|r", Query{ProjectID: "p", RootID: "r", RootPath: dir, Extractor: factExtractor{version}}, FactQuery{Drafts: drafts}, func(s FactSnapshot) error {
			listed := map[string]bool{}
			for _, f := range s.Files {
				listed[f.Path] = true
			}
			heads, err := s.Reader.Heads()
			testutil.FailErr(t, "list "+step, err)
			for _, h := range heads {
				decls, err := s.Reader.Decls(h.ID)
				testutil.FailErr(t, "read "+step, err)
				if len(decls) != 1 || !listed[h.Path] {
					t.Errorf("%s: %s has %d declarations, listed=%t", step, h.Path, len(decls), listed[h.Path])
				} else {
					got[h.Path] = decls[0].Name
				}
			}
			return nil
		})
		testutil.FailErr(t, "read facts "+step, err)
		if !maps.Equal(got, want) {
			t.Errorf("%s: stored facts are %v, want %v", step, got, want)
		}
	}

	write("a.go", "one")
	write("b.go", "two")
	write("c.go", "broken")
	check("fill", "1", nil, map[string]string{"a.go": "one", "b.go": "two", "c.go": "broken"})
	check("unsaved text", "1", map[string][]byte{"b.go": []byte("typed"), "d.go": []byte("new")},
		map[string]string{"a.go": "one", "b.go": "typed", "c.go": "broken", "d.go": "new"})
	check("without it", "1", nil, map[string]string{"a.go": "one", "b.go": "two", "c.go": "broken"})
	write("a.go", "other")
	write("c.go", "mended")
	testutil.FailErr(t, "remove", os.Remove(filepath.Join(dir, "b.go")))
	check("change", "1", nil, map[string]string{"a.go": "other", "c.go": "mended"})
	check("new version", "2", nil, map[string]string{"a.go": "other", "c.go": "mended"})
}
