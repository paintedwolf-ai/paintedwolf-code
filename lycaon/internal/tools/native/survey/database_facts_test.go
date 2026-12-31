package survey

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// Stored facts list the files, languages and declarations that reading the
// project again gives, for files on disk and unsaved ones.
func TestStoredFactsListWhatTheProjectLists(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
	tc.Source.EditorDocuments = docs
	writeSurveyFixtureFile(t, root, ".gitignore", []byte("gen/\nmade.py\n"))
	for _, f := range selectionFiles {
		writeSurveyFixtureFile(t, root, f.path, []byte(f.text))
	}
	writeSurveyFixtureFile(t, root, "build/step.py", []byte("from lib import price\ndef step(): return price(1)\n"))
	writeSurveyFixtureFile(t, root, "go.mod", []byte("module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.2.3\n"))
	writeSurveyFixtureFile(t, root, "app.go", []byte("package app\nimport \"example.org/lib\"\nfunc Price() int { return lib.Price() }\n"))
	writeSurveyFixtureFile(t, root, "lib.py", []byte("def price(n): return n\n"))
	writeSurveyFixtureFile(t, root, "src/broken.py", []byte("def whole(): return price(2)\ndef cut(:\n"))

	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema", err)
	pathColumn := map[string]int{}
	for _, o := range objects {
		pathColumn[o.Name] = o.Position("path")
	}
	lines := func(rows [][]any) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = fmt.Sprintf("%#v", row)
		}
		slices.Sort(out)
		return out
	}
	compare := func(step string) {
		t.Helper()
		for _, table := range []string{"files", "definitions", "imports", "calls", "unresolved_calls", "call_candidates"} {
			for _, q := range []relation.Question{{}, {Prefix: "src/"}, {Prefix: "build/"}, {Path: "lib.py"}} {
				if table == "call_candidates" && q != (relation.Question{}) {
					continue // Candidates belong to sites and have no path column.
				}
				stored, source, _ := scopedSource(t, root, tc)
				stored.Catalog = catalog
				got, ok, err := source.LoadQuestion(t.Context(), []string{table}, q)
				testutil.FailErr(t, "stored "+table, err)
				if !ok {
					t.Fatalf("%s: stored facts do not answer %s for %+v", step, table, q)
				}
				_, reading, _ := scopedSource(t, root, tc)
				want, err := reading.Load(t.Context(), []string{table, "packages"})
				testutil.FailErr(t, "read "+table, err)
				if table == "imports" && q == (relation.Question{}) {
					checkImportPackages(t, got.Tables[table], want.Tables["packages"])
				}
				column := pathColumn[table]
				rows := slices.DeleteFunc(slices.Clone(want.Tables[table]), func(row []any) bool {
					if q == (relation.Question{}) {
						return false
					}
					path := row[column].(string)
					return q.Path != "" && path != q.Path || !relation.MatchesPrefix(path, q.Prefix)
				})
				if a, b := lines(rows), lines(got.Tables[table]); !slices.Equal(a, b) {
					t.Errorf("%s: %s for %+v is\n%q\nwant\n%q", step, table, q, b, a)
				}
			}
		}
	}
	compare("saved")
	docs.drafts["lib.py"] = tools.EditorDocumentText{ID: "lib", Path: "lib.py", RootID: "r1", Revision: 1, Text: "def cost(n): return n\n", Dirty: true}
	docs.drafts["src/new.py"] = tools.EditorDocumentText{ID: "new", Path: "src/new.py", RootID: "r1", Revision: 1, Text: "from lib import cost\ncost(3)\n", Dirty: true, Absent: true}
	compare("unsaved")
	clear(docs.drafts)
	writeSurveyFixtureFile(t, root, "build/step.py", []byte("import lib\ndef step(): return 1\n"))
	compare("changed")
}

// A question that ends while a project is read for the first time says how far
// the reading is, whether it is refused or stopped.
func TestFirstReadingSaysHowFarItIs(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	total := maxUnreadFacts + 1
	for i := range total {
		writeSurveyFixtureFile(t, root, fmt.Sprintf("part%d.py", i), []byte("import lib\ndef step(): return 1\n"))
	}
	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	view, _, _ := scopedSource(t, root, tc)
	view.Catalog = catalog
	ctx, stop := context.WithCancel(t.Context())
	_, err := view.ReadFacts(ctx, graph.FactQuestion{}, func([]graph.File, bool, *filefacts.Reader) error {
		stop()
		return ctx.Err()
	})
	var filling *relation.Filling
	if !errors.As(err, &filling) || !errors.Is(err, context.Canceled) {
		t.Fatalf("a stopped question ends with %v", err)
	}
	if filling.Read < 0 || filling.Read >= filling.Total || filling.Total != total {
		t.Errorf("%d of %d files read, want fewer than all of %d", filling.Read, filling.Total, total)
	}
}

// What TestLateReportsRefuseNothing says of files that are read holds for
// stored facts: a late report refuses nothing, and a changed file refuses every
// statement but the first, which reads again.
func TestLateReportsKeepStoredFacts(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for _, notify := range []bool{false, true} {
		for _, reported := range []string{"first statement", "between statements", "later statement"} {
			for _, changed := range []bool{false, true} {
				t.Run(fmt.Sprintf("notify=%v/%s/changed=%v", notify, reported, changed), func(t *testing.T) {
					root := t.TempDir()
					writeSurveyFixtureFile(t, root, "a.py", []byte("def old(): return 1\n"))
					writeSurveyFixtureFile(t, root, "b.py", []byte("def kept(): return 1\n"))
					repochangetest.Watch(t, root)
					tc := testfixture.Context(root)
					tc.Identity.ProjectID = "p"
					v, _, _ := scopedSource(t, root, tc)
					v.Catalog = sourcecatalog.New()
					t.Cleanup(func() { testutil.FailErr(t, "drain catalog", v.Catalog.Drain(context.Background())) })
					report := func() {
						if changed {
							writeSurveyFixtureFile(t, root, "a.py", []byte("def new(): return 1\n"))
						}
						if !notify {
							return
						}
						repochange.Notify(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher})
					}
					ask := func(during bool) ([]string, error) {
						var names []string
						answered, err := v.ReadFacts(t.Context(), graph.FactQuestion{All: true}, func(_ []graph.File, _ bool, facts *filefacts.Reader) error {
							names = nil
							heads, err := facts.Heads()
							for _, h := range heads {
								decls, declErr := facts.Decls(h.ID)
								err = errors.Join(err, declErr)
								for _, d := range decls {
									if d.Name != h.Path { // The file as a module.
										names = append(names, d.Name)
									}
								}
							}
							if during {
								report()
							}
							return err
						})
						if err == nil && !answered {
							err = errors.New("stored facts gave no answer")
						}
						return names, err
					}
					want := []string{"old", "kept"}
					got, err := ask(reported == "first statement")
					testutil.FailErr(t, "first statement", err)
					if reported == "first statement" && changed {
						want[0] = "new"
					}
					if !slices.Equal(got, want) {
						t.Fatalf("first statement has %q, want %q", got, want)
					}
					if reported == "between statements" {
						report()
					}
					got, err = ask(reported == "later statement")
					if refused := changed && reported != "first statement"; errors.Is(err, graph.ErrRevoked) != refused || !refused && (err != nil || !slices.Equal(got, want)) {
						t.Fatalf("later statement has %q, %v, want %q or refused %v", got, err, want, refused)
					}
				})
			}
		}
	}
}

func checkImportPackages(t *testing.T, imports, packages [][]any) {
	t.Helper()
	var requirement any
	for _, p := range packages {
		if p[3] == "requires" && p[5] == "example.org/lib" {
			requirement = p[0]
		}
	}
	if requirement == nil {
		t.Fatal("missing Go requirement")
	}
	var goImport, pythonImport bool
	for _, row := range imports {
		switch row[1] {
		case "app.go":
			goImport = row[7] == requirement
		case "build/step.py":
			pythonImport = row[7] == nil
		}
	}
	if !goImport || !pythonImport {
		t.Fatalf("imports %v disagree with packages %v", imports, packages)
	}
}

// Reading stored declarations, a live path and a cached answer in one command
// must keep the same file identities even without a watcher.
func TestStoredAndLiveQuestionsKeepOneGeneration(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for _, storedFirst := range []bool{true, false} {
		for _, change := range []string{"none", "rewrite", "remove", "add"} {
			t.Run(fmt.Sprintf("storedFirst=%t/%s", storedFirst, change), func(t *testing.T) {
				root := t.TempDir()
				tc := testfixture.Context(root)
				tc.Identity.ProjectID = "p"
				const name = "lib.py"
				if change != "add" {
					writeSurveyFixtureFile(t, root, name, []byte("def old(): return 1\n"))
				}
				writeSurveyFixtureFile(t, root, "keep.py", []byte("def keep(): return 2\n"))
				view, source, _ := scopedSource(t, root, tc)
				view.Catalog = sourcecatalog.New()
				t.Cleanup(func() { testutil.FailErr(t, "drain catalog", view.Catalog.Drain(context.Background())) })
				ask := func(stored bool) error {
					tables := []string{"files"}
					var snap relation.Snapshot
					var err error
					if stored {
						var ok bool
						snap, ok, err = source.LoadQuestion(t.Context(), tables, relation.Question{})
						if err == nil && !ok {
							t.Fatal("the stored listing was unavailable")
						}
					} else {
						snap, err = source.LoadPath(t.Context(), tables, name)
					}
					if err != nil {
						return err
					}
					found := slices.ContainsFunc(snap.Tables["files"], func(row []any) bool { return row[0] == name })
					if found != (change != "add") {
						t.Fatalf("inconsistent listing: %v", snap.Tables["files"])
					}
					return nil
				}
				testutil.FailErr(t, "first statement", ask(storedFirst))
				switch change {
				case "rewrite", "add":
					writeSurveyFixtureFile(t, root, name, []byte("def new(): return 1\n"))
				case "remove":
					testutil.FailErr(t, "remove file", os.Remove(filepath.Join(root, name)))
				}
				err := ask(!storedFirst)
				if change != "none" {
					if !errors.Is(err, graph.ErrRevoked) {
						t.Fatalf("mixed file generations accepted or misclassified: %v", err)
					}
					return
				}
				testutil.FailErr(t, "other reader", err)
				testutil.FailErr(t, "repeat first reader", ask(storedFirst))
			})
		}
	}
}
