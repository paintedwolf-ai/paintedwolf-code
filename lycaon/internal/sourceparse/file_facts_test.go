package sourceparse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

func fileFacts(t *testing.T, files workspace, path string) *filefacts.File {
	t.Helper()
	facts := New().Facts(t.Context(), path, []byte(files[path]))
	if facts == nil || facts.Problem != "" {
		t.Fatalf("%s has no facts: %+v", path, facts)
	}
	return facts
}

func factDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, err := catalogdb.OpenCatalog("file:" + t.TempDir() + "/facts.db?_txlock=immediate")
	testutil.FailErr(t, "open database", err)
	t.Cleanup(func() { testutil.FailErr(t, "close database", db.Close()) })
	_, err = db.ExecContext(t.Context(), filefacts.Schema)
	testutil.FailErr(t, "create tables", err)
	return db
}

// factStore keeps the facts of a workspace as the declaration index does.
func factStore(t *testing.T, files workspace) *sql.Tx {
	t.Helper()
	db := factDatabase(t)
	tx, err := db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	t.Cleanup(func() { _ = tx.Rollback() })
	w := filefacts.NewWriter(t.Context(), tx)
	for path, text := range files {
		if facts := New().Facts(t.Context(), path, []byte(text)); facts != nil {
			testutil.FailErr(t, "store "+path, w.Put(facts))
		}
	}
	testutil.FailErr(t, "close writer", w.Close())
	return tx
}

var storedTables = []string{"calls", "imports", "definitions", "unresolved_calls", "call_candidates"}

func answer(t *testing.T, stored *graph.Stored, q relation.Question, tables ...string) map[string][][]any {
	t.Helper()
	all := map[string][][]any{}
	testutil.FailErr(t, "answer "+fmt.Sprint(q, tables), stored.Answer(q, tables, func(part map[string][][]any) error {
		for table, rows := range part {
			all[table] = append(all[table], rows...)
		}
		return nil
	}))
	return all
}

// openStored opens the facts of a workspace for one question.
func openStored(t *testing.T, files workspace) *graph.Stored {
	t.Helper()
	listed, err := files.Files(t.Context(), nil)
	testutil.FailErr(t, "list files", err)
	r := filefacts.NewReader(t.Context(), factStore(t, files))
	t.Cleanup(func() { testutil.FailErr(t, "close reader", r.Close()) })
	stored, err := factSource(t, files).NewStored(t.Context(), r, listed, false)
	testutil.FailErr(t, "open facts", err)
	return stored
}

// factView is a listing that has the facts of its files.
type factView struct {
	prefixView
	facts *sql.Tx
}

func storedView(t *testing.T, view prefixView) factView {
	t.Helper()
	return factView{view, factStore(t, view.workspace)}
}

// ReadFacts leaves a question to the other ways when the listing is cut short
// and lacks files that the question means.
func (v factView) ReadFacts(ctx context.Context, q graph.FactQuestion, read func([]graph.File, bool, *filefacts.Reader) error) (bool, error) {
	files, err := v.Files(ctx, nil)
	if err != nil && !errors.Is(err, graph.ErrInventoryPartial) {
		return false, err
	}
	if err != nil {
		whole, err := v.workspace.Files(ctx, nil)
		if err != nil {
			return false, err
		}
		meant := func(f graph.File) bool {
			return q.Path != "" && f.Path == q.Path || q.Prefix != "" && relation.MatchesPrefix(f.Path, q.Prefix)
		}
		if slices.ContainsFunc(whole, func(f graph.File) bool { return meant(f) && !slices.Contains(files, f) }) {
			return false, nil
		}
	}
	r := filefacts.NewReader(ctx, v.facts)
	return true, errors.Join(read(files, err != nil, r), r.Close())
}

// assertStoredRows compares the answers from stored facts, which are bound file
// by file, with the analysis that holds the syntax of every file at once.
func assertStoredRows(t *testing.T, files workspace) {
	t.Helper()
	lines := func(rows [][]any) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = fmt.Sprint(row...)
		}
		slices.Sort(out)
		return out
	}
	gaps := schemaCols(t, "diagnostics")
	// One row of the stored facts stands for several calls.
	single := func(rows [][]any) (out [][]any) {
		for _, row := range rows {
			one := slices.Clone(row)
			one[gaps["sites"]] = int64(1)
			out = append(out, slices.Repeat([][]any{one}, int(row[gaps["sites"]].(int64)))...)
		}
		return out
	}
	stored, want := openStored(t, files), loadTables(t, files, storedTables...).Tables
	got := answer(t, stored, relation.Question{}, storedTables...)
	got["diagnostics"] = single(got["diagnostics"])
	for _, table := range []string{"definitions", "imports", "calls", "unresolved_calls", "call_candidates", "diagnostics", "coverage"} {
		if a, b := lines(want[table]), lines(got[table]); !slices.Equal(a, b) {
			t.Errorf("%s from stored facts:\n%s\nwant\n%s", table, strings.Join(b, "\n"), strings.Join(a, "\n"))
		}
	}
	// A question by name binds fewer calls and gives the same answer, as does
	// one about a file. It leaves the same open: any call that nothing is proven
	// for can run the asked declaration.
	calls, defs := schemaCols(t, "calls"), schemaCols(t, "definitions")
	missing := func(rows [][]any) []string {
		out := []string{}
		for _, row := range rows {
			if row[gaps["relation"]] == "calls" && row[gaps["reason"]] != "unknown_result_use" {
				out = append(out, fmt.Sprint(row[gaps["reason"]], row[gaps["stage"]], row[gaps["path"]], row[gaps["detail"]]))
			}
		}
		slices.Sort(out)
		return out
	}
	open := missing(want["diagnostics"])
	names, byName := map[string]string{}, map[string][][]any{}
	for _, row := range want["definitions"] {
		name := reqString(t, row, defs, "qualified_name")
		names[reqString(t, row, defs, "id")], byName[name] = name, nil
	}
	for _, row := range want["calls"] {
		name := names[reqString(t, row, calls, "callee_id")]
		byName[name] = append(byName[name], row)
	}
	for name, rows := range byName {
		found := answer(t, stored, relation.Question{Callee: name}, "calls")
		if a, b := lines(rows), lines(found["calls"]); !slices.Equal(a, b) {
			t.Errorf("calls to %s:\n%s\nwant\n%s", name, strings.Join(b, "\n"), strings.Join(a, "\n"))
		}
		if left := missing(single(found["diagnostics"])); !slices.Equal(left, open) {
			t.Errorf("calls to %s leave open:\n%s\nwant\n%s", name, strings.Join(left, "\n"), strings.Join(open, "\n"))
		}
	}
	about := func(q relation.Question, held func(path string) bool) {
		found := answer(t, stored, q, "calls", "definitions", "imports", "unresolved_calls")
		for _, table := range []string{"calls", "definitions", "imports", "unresolved_calls"} {
			at, rows := schemaCols(t, table)["path"], [][]any{}
			for _, row := range want[table] {
				if held(row[at].(string)) {
					rows = append(rows, row)
				}
			}
			if a, b := lines(rows), lines(found[table]); !slices.Equal(a, b) {
				t.Errorf("%s of %+v:\n%s\nwant\n%s", table, q, strings.Join(b, "\n"), strings.Join(a, "\n"))
			}
		}
	}
	for path := range files {
		about(relation.Question{Path: path}, func(p string) bool { return p == path })
	}
	for _, prefix := range prefixesOf(files) {
		about(relation.Question{Prefix: prefix}, func(p string) bool { return relation.MatchesPrefix(p, prefix) })
	}
}

// callProjects has, for each language and each way it writes a callee, a file
// with such calls beside a copy of itself.
func callProjects() map[string]workspace {
	paths, out := map[string]string{}, map[string]workspace{}
	add := func(kind, lang, path, text string) { out[kind+"/"+lang] = workspace{path: text, "again/" + path: text} }
	for _, s := range grammar.Samples {
		paths[s.Lang] = s.Path
	}
	for lang, text := range grammar.Calls {
		add("calls", lang, paths[lang], text)
	}
	for lang, s := range grammar.Computed {
		add("computed", lang, s.Path, s.Text)
	}
	for lang, s := range grammar.Punctuated {
		add("punctuated", lang, s.Path, s.Text)
	}
	for lang, s := range grammar.Receivers {
		add("receiver", lang, s.Path, s.Text)
	}
	return out
}

func TestStoredFactsAnswerAsTheAnalysisDoes(t *testing.T) {
	t.Parallel()
	for _, s := range grammar.Samples {
		t.Run("sample/"+s.Lang, func(t *testing.T) {
			t.Parallel()
			assertStoredRows(t, workspace{s.Path: s.Text})
		})
	}
	for name, files := range callProjects() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertStoredRows(t, files)
			for path, text := range files {
				broken := maps.Clone(files)
				broken[path] = text + "\n)(\n" + text
				assertStoredRows(t, broken)
			}
		})
	}
	for _, fx := range originRouteFixtures {
		broken := maps.Clone(fx.files)
		if fx.malformedDecl != "" {
			broken[fx.declaringFile] = fx.malformedDecl
		}
		for name, files := range map[string]workspace{
			"files": fx.files, "alias": fx.aliasFiles, "member": fx.memberFiles, "not_exported": fx.nonExportFiles,
			"competing": fx.competing, "unrelated": fx.unrelated, "duplicate": fx.duplicate, "broken": broken,
		} {
			if len(files) == 0 {
				continue
			}
			t.Run(fx.route+"/"+fx.lang+"/"+name, func(t *testing.T) {
				t.Parallel()
				assertStoredRows(t, files)
			})
		}
	}
	for name, files := range map[string]workspace{
		"python_layout":  {"src/pkg/__init__.py": "", "src/pkg/a.py": "def f(): pass\n", "src/pkg/b.py": "from .a import f\nfrom . import a\nf()\na.f()\n", "app.py": "import pkg.a\npkg.a.f()\n"},
		"rust_crate":     {"x/src/lib.rs": "mod a;\nmod b;\n", "x/src/a.rs": "pub fn f() {}\n", "x/src/b.rs": "use crate::a;\nuse crate::a::f;\nfn g() { a::f(); f(); }\n"},
		"rust_module":    {"src/lib.rs": "mod a;\nmod user;\n", "src/a.rs": "pub mod b;\n", "src/a/b.rs": "pub fn f() {}\n", "src/user.rs": "use crate::a::b;\nfn g() { b::f(); }\n"},
		"rust_ambiguous": {"src/lib.rs": "mod a;\nmod user;\n", "src/a.rs": "pub mod b;\n", "src/a/b.rs": "pub fn f() {}\n", "src/a/b/mod.rs": "pub fn f() {}\n", "src/user.rs": "use crate::a::b;\nfn g() { b::f(); b(); }\n"},
		"rust_broken":    {"src/lib.rs": "mod a;\nmod user;\n", "src/a.rs": "pub mod b;\n", "src/a/b.rs": "pub fn f() {}\nuse crate::) ] = } ;\n", "src/user.rs": "use crate::a::b;\nfn g() { b::f(); }\n"},
		"proto_import":   {"a.proto": "syntax = \"proto3\";\nimport \"b.proto\";\nimport \"gone.proto\";\nmessage A {}\n", "b.proto": "syntax = \"proto3\";\nmessage B {}\n"},
		"web_forward":    {"a.ts": "export function f() {}\n", "b.ts": "export { f as g } from './a'\n", "c.ts": "import { g } from './b'\ng()\n"},
		"unread_grammar": {"a.go": "package a\nfunc f() { f() }\n", "b.unknown": "text\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertStoredRows(t, files)
		})
	}
}

// An answer that names no gap is the one that the whole project gives, whatever
// is wrong with one of its files.
func TestAnswersWithoutGapsMissNothing(t *testing.T) {
	t.Parallel()
	calls := schemaCols(t, "calls")
	defs := schemaCols(t, "definitions")
	// The files hold the same positions in both projects, but not the same ids.
	places := func(rows [][]any, except string) []string {
		out := []string{}
		for _, row := range rows {
			if path := reqString(t, row, calls, "path"); path != except {
				out = append(out, fmt.Sprint(path, row[calls["line"]], row[calls["column"]]))
			}
		}
		slices.Sort(out)
		return out
	}
	var complete atomic.Int64
	t.Cleanup(func() {
		if complete.Load() == 0 {
			t.Error("no answer was complete")
		}
	})
	check := func(t *testing.T, files workspace) {
		whole := openStored(t, files)
		want := map[string][][]any{}
		for _, row := range answer(t, whole, relation.Question{}, "definitions")["definitions"] {
			name := reqString(t, row, defs, "qualified_name")
			want[name] = answer(t, whole, relation.Question{Callee: name}, "calls")["calls"]
		}
		for path, text := range files {
			for i, damaged := range []string{text[:len(text)/2], text + "\n)(\n", "\x00"} {
				t.Run(fmt.Sprint(path, i), func(t *testing.T) {
					t.Parallel()
					changed := maps.Clone(files)
					changed[path] = damaged
					part := openStored(t, changed)
					for name, rows := range want {
						got := answer(t, part, relation.Question{Callee: name}, "calls")
						if slices.ContainsFunc(got["diagnostics"], func(d []any) bool { return d[2] == "calls" && d[0] != "unknown_result_use" }) {
							continue
						}
						complete.Add(1)
						if a, b := places(rows, path), places(got["calls"], path); !slices.Equal(a, b) {
							t.Errorf("calls to %s are %q, want %q", name, b, a)
						}
					}
				})
			}
		}
	}
	for name, files := range callProjects() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			check(t, files)
		})
	}
	for _, fx := range originRouteFixtures {
		for form, files := range map[string]workspace{"files": fx.files, "alias": fx.aliasFiles, "member": fx.memberFiles} {
			t.Run(fx.route+"/"+fx.lang+"/"+form, func(t *testing.T) {
				t.Parallel()
				check(t, files)
			})
		}
	}
}

// selections are the questions that a column of a table can ask by value.
var selections = []struct {
	table, column string
	ask           func(value string) relation.Question
}{
	{"definitions", "name", func(v string) relation.Question { return relation.Question{Name: v} }},
	{"definitions", "qualified_name", func(v string) relation.Question { return relation.Question{Qualified: v} }},
	{"imports", "module", func(v string) relation.Question { return relation.Question{Module: v} }},
	{"calls", "callee", func(v string) relation.Question { return relation.Question{Callee: v} }},
}

// eachSelection gives every value of those columns with the rows that have it.
func eachSelection(t *testing.T, whole *graph.Stored, visit func(table string, q relation.Question, rows [][]any)) {
	t.Helper()
	for _, sel := range selections {
		at := schemaCols(t, sel.table)[sel.column]
		rows := map[string][][]any{}
		for _, row := range answer(t, whole, relation.Question{}, sel.table)[sel.table] {
			rows[row[at].(string)] = append(rows[row[at].(string)], row)
		}
		for value, found := range rows {
			visit(sel.table, sel.ask(value), found)
		}
	}
}

// putFacts replaces what the store holds of a file.
func putFacts(t *testing.T, tx *sql.Tx, path, text string) {
	t.Helper()
	w := filefacts.NewWriter(t.Context(), tx)
	if facts := New().Facts(t.Context(), path, []byte(text)); facts != nil {
		testutil.FailErr(t, "store "+path, w.Put(facts))
	}
	testutil.FailErr(t, "close writer", w.Close())
}

// answerReading answers from a store whose rows are all out of date, and reads
// only the files that the question asks for. It also gives those left unread and
// how often it had to read more. The rows are nil when the question needs every
// file.
func answerReading(t *testing.T, tx *sql.Tx, files workspace, q relation.Question, tables ...string) (rows map[string][][]any, left []string, rounds int) {
	t.Helper()
	paths := slices.Sorted(maps.Keys(files))
	unread := filefacts.NewUnread(len(files), paths)
	for i, path := range paths {
		putFacts(t, tx, path, files[paths[(i+1)%len(paths)]])
	}
	for ; ; rounds++ {
		listed, err := files.Files(t.Context(), nil)
		testutil.FailErr(t, "list files", err)
		r := filefacts.NewReader(t.Context(), tx)
		r.Unread = unread
		stored, err := factSource(t, files).NewStored(t.Context(), r, listed, false)
		testutil.FailErr(t, "open facts", err)
		all := map[string][][]any{}
		err = stored.Answer(q, tables, func(part map[string][][]any) error {
			for table, rows := range part {
				all[table] = append(all[table], rows...)
			}
			return nil
		})
		testutil.FailErr(t, "close reader", r.Close())
		if err == nil {
			return all, unread.Paths(), rounds
		}
		if filling := (*relation.Filling)(nil); errors.As(err, &filling) {
			return nil, unread.Paths(), rounds
		}
		if !errors.Is(err, filefacts.ErrUnread) {
			t.Fatalf("answer %v with %q unread: %v", q, unread.Paths(), err)
		}
		next := unread.Next(func(paths []string, of map[string]bool) map[string]map[string]bool {
			held := map[string]map[string]bool{}
			for _, path := range paths {
				held[path] = filefacts.WordsOf(files[path], of)
			}
			return held
		})
		for _, path := range next {
			putFacts(t, tx, path, files[path])
		}
	}
}

// A question about a path has the whole answer before the rest of the project
// is read. One by name has each row that the whole table has with it, and names
// every file that it did not need as a gap.
func TestQuestionsReadWhatTheyNeed(t *testing.T) {
	t.Parallel()
	gaps := schemaCols(t, "diagnostics")
	lines := func(rows [][]any) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = fmt.Sprint(row...)
		}
		slices.Sort(out)
		return out
	}
	var spared atomic.Int64
	t.Cleanup(func() {
		if spared.Load() == 0 {
			t.Error("every question read every file")
		}
	})
	check := func(t *testing.T, files workspace) {
		whole, tx := openStored(t, files), factStore(t, nil)
		for path := range files {
			q := relation.Question{Path: path}
			got, unread, _ := answerReading(t, tx, files, q, storedTables...)
			spared.Add(int64(len(unread)))
			for table, rows := range answer(t, whole, q, storedTables...) {
				if a, b := lines(rows), lines(got[table]); table != "coverage" && !slices.Equal(a, b) {
					t.Errorf("%s of %s with %q unread:\n%s\nwant\n%s", table, path, unread, strings.Join(b, "\n"), strings.Join(a, "\n"))
				}
			}
		}
		eachSelection(t, whole, func(table string, q relation.Question, rows [][]any) {
			if a, b := lines(rows), lines(answer(t, whole, q, table)[table]); !slices.Equal(a, b) {
				t.Errorf("%s of %+v:\n%s\nwant\n%s", table, q, strings.Join(b, "\n"), strings.Join(a, "\n"))
			}
			got, unread, _ := answerReading(t, tx, files, q, table)
			if got == nil {
				for path, text := range files {
					if strings.Contains(text, q.Name) {
						t.Errorf("%s of %+v waits for every file, but %s says the name", table, q, path)
					}
				}
				return
			}
			spared.Add(int64(len(unread)))
			if a, b := lines(rows), lines(got[table]); !slices.Equal(a, b) {
				t.Errorf("%s of %+v with %q unread:\n%s\nwant\n%s", table, q, unread, strings.Join(b, "\n"), strings.Join(a, "\n"))
			}
			for _, path := range unread {
				if !slices.ContainsFunc(got["diagnostics"], func(d []any) bool { return d[gaps["path"]] == path && d[gaps["relation"]] == table }) {
					t.Errorf("%s of %+v do not say that %s is unread", table, q, path)
				}
			}
		})
	}
	for name, files := range callProjects() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			check(t, files)
		})
	}
	for _, fx := range originRouteFixtures {
		for form, files := range map[string]workspace{"files": fx.files, "alias": fx.aliasFiles, "member": fx.memberFiles, "competing": fx.competing, "unrelated": fx.unrelated, "duplicate": fx.duplicate} {
			if len(files) > 0 {
				t.Run(fx.route+"/"+fx.lang+"/"+form, func(t *testing.T) {
					t.Parallel()
					check(t, files)
				})
			}
		}
	}
}

// Each time that a question reads more it goes over the whole project again.
// How often depends on what the files refer to, not on how many lie together.
func TestNeighboursAreReadTogether(t *testing.T) {
	t.Parallel()
	const neighbours = 5
	for _, fx := range originRouteFixtures {
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			t.Parallel()
			crowded := maps.Clone(fx.files)
			for name := range fx.files {
				dir, ext := path.Dir(name), path.Ext(name)
				for i := range neighbours {
					crowded[path.Join(dir, fmt.Sprintf("neighbour%d%s", i, ext))] = fx.files[name][:strings.Index(fx.files[name], "\n")+1]
				}
			}
			tx := factStore(t, nil)
			_, _, alone := answerReading(t, tx, fx.files, relation.Question{Path: fx.callerFile}, "calls")
			_, _, among := answerReading(t, tx, crowded, relation.Question{Path: fx.callerFile}, "calls")
			if among > alone+1 {
				t.Errorf("%d neighbours of each file raise the rounds of reading from %d to %d", neighbours, alone, among)
			}
		})
	}
}

func loadFileFacts(t *testing.T, db *sql.DB, target string) *filefacts.File {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin read tx", err)
	defer func() { _ = tx.Rollback() }()
	r := filefacts.NewReader(t.Context(), tx)
	defer func() { _ = r.Close() }()
	heads, err := r.Heads()
	testutil.FailErr(t, "read heads", err)
	var found *filefacts.Head
	for i := range heads {
		if heads[i].Path == target {
			found = &heads[i]
			break
		}
	}
	if found == nil {
		return nil
	}
	id, f := found.ID, found.File
	placed, err := r.Decls(id)
	testutil.FailErr(t, "read decls", err)
	for _, p := range placed {
		f.Decls = append(f.Decls, p.Decl)
	}
	f.Sites, err = r.Sites(id)
	testutil.FailErr(t, "read sites", err)
	f.References, err = r.References(id)
	testutil.FailErr(t, "read references", err)
	f.Imports, err = r.Imports(id)
	testutil.FailErr(t, "read imports", err)
	scan := func(query string, each func(*sql.Rows) error) {
		t.Helper()
		rows, err := r.QueryContext(t.Context(), query, id)
		testutil.FailErr(t, "query", err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			testutil.FailErr(t, "scan", each(rows))
		}
		testutil.FailErr(t, "rows err", rows.Err())
	}
	scan(`SELECT r.scope, a.name, m.name, n.name, r.invalid, r.reach FROM fact_forwards r
 JOIN fact_names a ON a.id=r.alias JOIN fact_names m ON m.id=r.module JOIN fact_names n ON n.id=r.name WHERE r.file=? ORDER BY r.ord`, func(rows *sql.Rows) error {
		var fw filefacts.Forward
		if err := rows.Scan(&fw.Scope, &fw.Alias, &fw.Module, &fw.Name, &fw.Invalid, &fw.Reach); err != nil {
			return err
		}
		f.Forwards = append(f.Forwards, fw)
		return nil
	})
	scan("SELECT n.name, p.slot FROM fact_packages p JOIN fact_names n ON n.id=p.name WHERE p.file=? ORDER BY p.ord", func(rows *sql.Rows) error {
		var p filefacts.Package
		if err := rows.Scan(&p.Name, &p.Decl); err != nil {
			return err
		}
		f.Packages = append(f.Packages, p)
		return nil
	})
	scan("SELECT n.name, p.name, g.slot FROM fact_go_functions g JOIN fact_names n ON n.id=g.name JOIN fact_names p ON p.id=g.package WHERE g.file=? ORDER BY g.ord", func(rows *sql.Rows) error {
		var g filefacts.GoFunction
		if err := rows.Scan(&g.Name, &g.Package, &g.Decl); err != nil {
			return err
		}
		f.GoFunctions = append(f.GoFunctions, g)
		return nil
	})
	scan("SELECT n.name, c.anchor, c.own FROM fact_changed_modules c JOIN fact_names n ON n.id=c.module WHERE c.file=? ORDER BY c.ord", func(rows *sql.Rows) error {
		var m filefacts.Module
		if err := rows.Scan(&m.Name, &m.From, &m.Own); err != nil {
			return err
		}
		f.Changed = append(f.Changed, m)
		return nil
	})
	return &f
}

func TestFileFactsSurviveTheDatabase(t *testing.T) {
	t.Parallel()
	db := factDatabase(t)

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
		got := loadFileFacts(t, db, path)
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

func factSource(t *testing.T, files workspace) *graph.Source {
	cache := graph.NewCacheWithBudget(nil)
	src := graph.NewSourceWithBudget(cache, files, New(), nil)
	t.Cleanup(func() {
		_ = src.Close()
		_ = cache.Close()
	})
	return src
}
