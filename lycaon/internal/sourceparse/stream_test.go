package sourceparse

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Calls follow every edit of a file that they lead to, and the same project
// gives the same answer again without a parse.
func TestCallsFollowEdits(t *testing.T) {
	w := workspace{"app.py": "from lib import f as h\ndef g(): return h()\ndef shadow(h): return h()\n", "lib.py": "def f(): return 1\n", "pkg/m.py": "def f(): return 2\ndef local(): return f()\n"}
	c := managed(t, w)
	const query = "SELECT caller,callee,line,col,returned FROM calls WHERE callee='lib.f';"
	const target = "app.g|lib.f|2|17|1\n"
	other := "pkg/m.py"
	for _, step := range []struct{ path, text, want string }{
		{"lib.py", w["lib.py"], target},
		{other, "def local(): return 42\n", target},
		{"lib.py", "def other(): return 1\n", ""},
		{"lib.py", "def f(): return 1\ndef f(): return 2\n", ""},
		{"lib.py", "def f(): return 1\nf=other\n", ""},
		{"lib.py", "def f(): return 1\nfrom other import f\n", ""},
		{"lib.py", "def f(): return 1\ninvalid = (\n", target},
		{"lib.py", "def f(): return 1\ndef f(: return 2\n", ""},
		{"lib.py", w["lib.py"], target},
		{other, w[other], target},
	} {
		w[step.path] = step.text
		for repeat := range 2 {
			before := c.parses.Load()
			if got := c.query(t, query, 3); got != step.want {
				t.Errorf("%s as %q: %q, want %q", step.path, step.text, got, step.want)
			}
			if parsed := c.parses.Load() - before; repeat > 0 && parsed != 0 {
				t.Errorf("%s as %q: the second answer parses %d files", step.path, step.text, parsed)
			}
		}
	}
}

func TestCallDemandParityAcrossOrder(t *testing.T) {
	const size = 8
	for _, partial := range []bool{false, true} {
		w := workspace{"app.py": "from lib import f as h\ndef g(): return h()\n", "lib.py": "def f(): return 1\n", "lib.json": "{}", "a.go": "package a\nfunc f(){}\nfunc g(){f()}\n"}
		status := 0
		if partial {
			w["app.py"] += "def other(h): return h()\n"
			status = 3
		}
		for i := 2; i < size; i++ {
			w[fmt.Sprintf("f%d.py", i)] = "# irrelevant\n"
		}
		c := managed(t, w)
		for _, sql := range []string{
			"SELECT caller FROM calls WHERE callee='lib.f';",
			"SELECT caller FROM calls WHERE callee IN ('lib.f');",
			"SELECT c.caller FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.qualified_name='lib.f';",
			"SELECT caller FROM calls WHERE callee='lib.f'; SELECT count(*) FROM nodes; SELECT caller FROM calls WHERE callee='lib.f';",
			"SELECT count(*) FROM nodes; SELECT caller FROM calls WHERE callee='lib.f';",
		} {
			got := c.query(t, sql, status)
			count := strings.Count(got, "app.g\n")
			if rows := strings.Count(got, "\n"); rows != strings.Count(sql, "SELECT ") {
				t.Fatalf("partial=%t %q yielded %d rows, want one for each query: %q", partial, sql, rows, got)
			}
			if count != strings.Count(sql, "SELECT caller")+strings.Count(sql, "SELECT c.caller") || c.parses.Load() != uint64(len(w)) {
				t.Fatalf("partial=%t %q yielded %q stats=%+v", partial, sql, got, c.cache.Stats())
			}
		}
		reader, err := shell.OpenReader(t.Context(), shell.Invocation{Broker: c.broker, Budget: c, Args: []string{"/db/sample.db"}})
		testutil.FailErr(t, "reader", err)
		cursor, err := reader.Execute("SELECT caller FROM calls WHERE callee=?", shell.Parameters{Positional: []any{"lib.f"}})
		if partial {
			if !errors.Is(err, shell.ErrPartial) {
				t.Fatalf("missing partial evidence on bound request: %v", err)
			}
		} else {
			testutil.FailErr(t, "bound request", err)
			row, err := cursor.Next()
			testutil.FailErr(t, "read", err)
			if !reflect.DeepEqual(row, []any{"app.g"}) {
				t.Fatalf("bound call lost: %v", row)
			}
			testutil.FailErr(t, "close cursor", cursor.Close())
		}
		testutil.FailErr(t, "close reader", reader.Close())
	}
}

func TestDefinitionIdentityAtPathAcrossGrammars(t *testing.T) {
	for _, sample := range grammar.Samples {
		t.Run(sample.Lang, func(t *testing.T) {
			p := New()
			cache := graph.NewCacheWithBudget(nil)
			defer cache.Close()
			path := "pkg/" + sample.Path
			w := workspace{path: sample.Text, "other/" + sample.Path: sample.Text}
			s := graph.NewSourceWithBudget(cache, w, p, nil)
			defer s.Close()
			tables := []string{"definitions"}
			for pass := range 2 {
				narrow, err := s.LoadPath(t.Context(), tables, path)
				testutil.FailErr(t, "load path", err)
				if pass == 0 && cache.Stats().Misses != 1 {
					t.Fatalf("unrelated parse: %+v", cache.Stats())
				}
				full, err := s.Load(t.Context(), tables)
				testutil.FailErr(t, "enumerate declarations", err)
				if full.ID != narrow.ID || len(narrow.Tables["definitions"]) == 0 {
					t.Fatalf("missing module identity for %q", path)
				}
				for table, col := range map[string]int{"definitions": 4, "coverage": 0, "diagnostics": 4} {
					atPath := func(rows [][]any) [][]any {
						var selected [][]any
						for _, row := range rows {
							if row[col] == path {
								selected = append(selected, row)
							}
						}
						return selected
					}
					if got, want := atPath(narrow.Tables[table]), atPath(full.Tables[table]); !reflect.DeepEqual(got, want) {
						t.Fatalf("path-only %s differs: got %v want %v", table, got, want)
					}
				}
			}
		})
	}
}

func TestMaskedPythonExportCannotResolveThroughImport(t *testing.T) {
	for _, tail := range []string{"f = callback\n", "from other import f\n"} {
		w := workspace{"lib.py": "def f(): return 1\n" + tail, "app.py": "from lib import f\ndef run(): return f()\n"}
		c := managed(t, w)
		if got := c.query(t, "SELECT count(*) FROM calls;", 3); got != "0\n" {
			t.Fatalf("overwritten export retained for %q: %q", tail, got)
		}
	}
}

func TestModuleScopeResolvesRelativeImports(t *testing.T) {
	w := workspace{
		"pkg/lib.py":      "def f(): return 1\n",
		"pkg/use.py":      "from .lib import f\nclass C:\n def f(self): return 2\n def run(self): return f()\n",
		"pkg/invalid.py":  "from ..lib import f\ndef bad(): return f()\n",
		"pkg/masked.py":   "def f(): return 4\nfrom .external import *\ndef bad(): return f()\n",
		"pkg/importer.py": "from .masked import f\ndef bad(): return f()\n",
		"lib.py":          "def f(): return 3\n",
	}
	c := managed(t, w)
	const sql = "SELECT caller,callee FROM calls ORDER BY 1;"
	for range 2 {
		if got := c.query(t, sql, 3); got != "pkg.use.C.run|pkg.lib.f\n" {
			t.Fatalf("calls %q", got)
		}
	}
}
