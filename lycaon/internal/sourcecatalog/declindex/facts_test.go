package declindex

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/testutil"
)

// factExtractor gives every file one fact that follows from its bytes, and
// reports files that hold "broken" as unparsed. It fails on "unreadable".
type factExtractor struct{ version string }

func (e factExtractor) ParserVersion() string { return e.version }

func (factExtractor) Provides(context.Context, string, []byte) bool { return true }

func (e factExtractor) ExtractDeclarations(_ context.Context, path string, content []byte) DeclarationExtraction {
	text := string(content)
	if text == "unreadable" {
		return DeclarationExtraction{Supported: true, Err: os.ErrDeadlineExceeded}
	}
	facts := &filefacts.File{Path: path, Lang: "go", Size: int64(len(content)), Decls: []filefacts.Decl{{Node: filefacts.Node{Index: 1}, Name: text}}}
	if text == "broken" {
		return DeclarationExtraction{Supported: true, Final: true, Err: os.ErrInvalid, Facts: facts}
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

// Unsaved text is in the state that the same text has once it is saved.
func TestUnsavedTextIsNoMoreCertainThanSavedText(t *testing.T) {
	mgr, dir := newTestManager(t), t.TempDir()
	texts := map[string]string{"whole.go": "one", "broken.go": "broken", "unreadable.go": "unreadable"}
	states := func(drafts map[string][]byte) map[string]DeclarationState {
		got := map[string]DeclarationState{}
		_, err := mgr.ReadFacts(t.Context(), "p|r", Query{ProjectID: "p", RootID: "r", RootPath: dir, Extractor: factExtractor{"1"}}, FactQuery{Drafts: drafts}, func(s FactSnapshot) error {
			heads, err := s.Reader.Heads()
			for _, f := range s.Files {
				got[f.Path] = f.State
				if known := slices.ContainsFunc(heads, func(h filefacts.Head) bool { return h.Path == f.Path }); known == (f.State == DeclarationStateError) {
					t.Errorf("%s has facts=%t in state %s", f.Path, known, f.State)
				}
			}
			return err
		})
		testutil.FailErr(t, "read facts", err)
		return got
	}
	drafts := map[string][]byte{}
	for path, text := range texts {
		drafts[path] = []byte(text)
	}
	unsaved := states(drafts)
	for path, text := range texts {
		testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(dir, path), []byte(text), 0o644))
	}
	if saved := states(nil); len(saved) != len(texts) || !maps.Equal(saved, unsaved) {
		t.Errorf("unsaved text is %v, saved text %v", unsaved, saved)
	}
}

// With too many files to read first, a question gets the files that it asks for
// in their current state, and the rest stay out of its facts until they are read.
func TestAQuestionIsGivenTheFilesThatItAsksFor(t *testing.T) {
	mgr, dir := newTestManager(t), t.TempDir()
	texts := map[string]string{"a.go": "one", "b.go": "two", "c.go": "three", "d.go": "broken", "large.go": strings.Repeat(" ", int(MaxFileBytes)+1)}
	write := func(state string) {
		for path, text := range texts {
			testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(dir, path), []byte(text+state), 0o644))
		}
	}
	q := Query{ProjectID: "p", RootID: "r", RootPath: dir, Extractor: factExtractor{"1"}}
	for _, state := range []string{"", " again"} {
		write(state)
		var partial []bool
		for path, text := range texts {
			if path == "large.go" {
				continue
			}
			asked := false
			_, err := mgr.ReadFacts(t.Context(), "p|r", q, FactQuery{MaxUnread: 1}, func(s FactSnapshot) error {
				if len(s.Files) != len(texts) {
					t.Errorf("%d of %d files are listed", len(s.Files), len(texts))
				}
				heads, err := s.Reader.Heads()
				testutil.FailErr(t, "list", err)
				partial = append(partial, s.Partial)
				if !asked && s.Reader.Unread.Left() > 0 {
					asked = true
					s.Reader.Unread.Search("", text, s.Reader.Unread.Paths())
					return filefacts.ErrUnread
				}
				if s.Reader.Unread.Has(path) {
					t.Errorf("%s is unread after a search for %q", path, text)
				}
				for _, h := range heads {
					if h.Path == "large.go" {
						continue
					}
					decls, err := s.Reader.Decls(h.ID)
					testutil.FailErr(t, "read", err)
					if !s.Reader.Unread.Has(h.Path) && (len(decls) != 1 || decls[0].Name != texts[h.Path]+state) {
						t.Errorf("%s has the facts %+v in state %q", h.Path, decls, state)
					}
				}
				return nil
			})
			testutil.FailErr(t, "ask", err)
		}
		_, err := mgr.ReadFacts(t.Context(), "p|r", q, FactQuery{}, func(s FactSnapshot) error {
			if slices.Contains(partial, !s.Partial) {
				t.Errorf("unread files change whether the listing is partial: %t, then %t", partial, s.Partial)
			}
			return nil
		})
		testutil.FailErr(t, "read the rest", err)
		again, err := mgr.ReadFacts(t.Context(), "p|r", q, FactQuery{MaxUnread: 1}, func(s FactSnapshot) error {
			if left := s.Reader.Unread.Paths(); len(left) > 0 {
				t.Errorf("%q are unread after all were read", left)
			}
			return nil
		})
		testutil.FailErr(t, "ask again", err)
		if again.FilesScanned != 0 {
			t.Errorf("%d files are read twice", again.FilesScanned)
		}
	}
}

func TestDraftDeclarationsWhileTheDiskInventoryIsFilling(t *testing.T) {
	mgr, dir := newTestManager(t), t.TempDir()
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte("original"), 0o600))
	}
	q := Query{RootPath: dir, ProjectID: "p", RootID: "r", Extractor: factExtractor{"1"}}
	for _, step := range []struct {
		query FactQuery
		want  string
		left  int
	}{
		{FactQuery{MaxUnread: 1, Drafts: map[string][]byte{"a.go": []byte("edited")}}, "edited", 2},
		{FactQuery{}, "original", 0},
		{FactQuery{Drafts: map[string][]byte{"a.go": []byte("other")}}, "other", 0},
		{FactQuery{}, "original", 0},
	} {
		_, err := mgr.ReadFacts(t.Context(), "p|r", q, step.query, func(s FactSnapshot) error {
			if s.Reader.Unread.Has("a.go") || s.Reader.Unread.Left() != step.left {
				t.Errorf("reading %s left %v unread", step.want, s.Reader.Unread.Paths())
			}
			heads, err := s.Reader.Heads()
			testutil.FailErr(t, "read paths", err)
			i := slices.IndexFunc(heads, func(h filefacts.Head) bool { return h.Path == "a.go" })
			if i < 0 {
				t.Fatalf("missing a.go for %s", step.want)
			}
			byPath, err := s.Reader.Decls(heads[i].ID)
			testutil.FailErr(t, "lookup by path", err)
			byName, err := s.Reader.Named(step.want)
			testutil.FailErr(t, "lookup by name", err)
			if len(byPath) != 1 || byPath[0].Name != step.want || !slices.ContainsFunc(byName, func(d filefacts.Placed) bool { return d.File == heads[i].ID }) {
				t.Errorf("looking up %s by name %v, by path %v", step.want, byName, byPath)
			}
			return nil
		})
		testutil.FailErr(t, "query "+step.want, err)
	}
}
