package sourceparse

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

func fileFacts(t *testing.T, files workspace, path string) *filefacts.File {
	t.Helper()
	listed, err := files.Files(t.Context())
	testutil.FailErr(t, "list files", err)
	i := slices.IndexFunc(listed, func(f graph.File) bool { return f.Path == path })
	if i < 0 {
		t.Fatalf("%s is not listed", path)
	}
	p, src := New(), []byte(files[path])
	syn, err := p.Parse(t.Context(), listed[i], src)
	testutil.FailErr(t, "parse "+path, err)
	facts, err := graph.FileFacts(t.Context(), listed[i], src, syn)
	testutil.FailErr(t, "read facts of "+path, err)
	return facts
}

// Every call of a file is one stored site. The file settles the same calls as
// the analysis of it does, and leaves the same ones open for the same reason.
func TestFileFactsHoldEveryDeclarationAndCall(t *testing.T) {
	t.Parallel()
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			t.Parallel()
			files := workspace{s.Path: s.Text}
			facts := fileFacts(t, files, s.Path)
			snap := loadTables(t, files, "calls", "unresolved_calls", "definitions")
			if got, want := len(facts.Decls), len(snap.Tables["definitions"]); got != want {
				t.Errorf("%d declarations, want %d", got, want)
			}
			place := func(line, col int64) string { return fmt.Sprintf("%d:%d", line, col) }
			want := map[string]string{}
			cols := schemaCols(t, "calls")
			for _, row := range snap.Tables["calls"] {
				want[place(reqInt64(t, row, cols, "line"), reqInt64(t, row, cols, "col"))] = ""
			}
			cols = schemaCols(t, "unresolved_calls")
			for _, row := range snap.Tables["unresolved_calls"] {
				want[place(reqInt64(t, row, cols, "line"), reqInt64(t, row, cols, "col"))] = reqString(t, row, cols, "reason") + " " + optString(t, row, cols, "spelling")
			}
			for _, site := range facts.Sites {
				at := place(int64(site.Line), int64(site.Column))
				reason, ok := want[at]
				delete(want, at)
				switch {
				case !ok:
					t.Errorf("the site at %s is no call", at)
				case site.Reference != nil:
				case (site.Reason == "") != (reason == ""), site.Reason != "" && site.Reason+" "+site.Spelling != reason:
					t.Errorf("the call at %s is left as %q %q, want %q", at, site.Reason, site.Spelling, reason)
				}
			}
			if len(want) != 0 {
				t.Errorf("calls without a site: %v", want)
			}
		})
	}
}

func TestFileFactsSurviveTheDatabase(t *testing.T) {
	t.Parallel()
	db, err := catalogdb.OpenCatalog("file:" + t.TempDir() + "/facts.db?_txlock=immediate")
	testutil.FailErr(t, "open database", err)
	defer func() { testutil.FailErr(t, "close database", db.Close()) }()
	_, err = db.ExecContext(t.Context(), filefacts.Schema)
	testutil.FailErr(t, "create tables", err)

	put := func(change func(*filefacts.Writer) error) {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin", err)
		w := filefacts.NewWriter(t.Context(), tx)
		testutil.FailErr(t, "write facts", change(w))
		testutil.FailErr(t, "close writer", w.Close())
		testutil.FailErr(t, "commit", tx.Commit())
	}
	check := func(path string, want *filefacts.File) {
		t.Helper()
		got, err := filefacts.Load(t.Context(), db, path)
		testutil.FailErr(t, "load "+path, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s came back as\n%+v\nwant\n%+v", path, got, want)
		}
	}
	all := map[string]*filefacts.File{}
	for _, s := range grammar.Samples {
		path := s.Lang + "/" + s.Path
		all[path] = fileFacts(t, workspace{path: s.Text}, path)
	}
	for lang, text := range map[string]string{"broken.py": "def f(:\n  g(\nimport x\n", "wide.ex": "defmodule B do\n  import C, only: [f: 0]\n  def g(a, b \\\\ 1) when a, do: a |> f()\nend\n"} {
		all[lang] = fileFacts(t, workspace{lang: text}, lang)
	}
	put(func(w *filefacts.Writer) error {
		for _, f := range all {
			if err := w.Put(f); err != nil {
				return err
			}
		}
		return nil
	})
	for path, f := range all {
		check(path, f)
	}

	// Replacing one file and removing another leaves the rest as it was.
	changed := fileFacts(t, workspace{"broken.py": "def f(): g()\n"}, "broken.py")
	put(func(w *filefacts.Writer) error {
		if err := w.Remove("wide.ex"); err != nil {
			return err
		}
		return w.Put(changed)
	})
	all["broken.py"], all["wide.ex"] = changed, nil
	for path, f := range all {
		check(path, f)
	}
}
