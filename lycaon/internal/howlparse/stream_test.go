package howlparse

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/graph"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howlparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStreamedCallsRebindImports(t *testing.T) {
	w := workspace{"app.py": "from lib import f as h\ndef g(): return h()\ndef shadow(h): return h()\n", "lib.py": "def f(): return 1\n"}
	for i := range 64 {
		w[fmt.Sprintf("pkg/m%d.py", i)] = "def f(): return 2\ndef local(): return f()\n"
	}
	c := managed(t, w)
	const query = "SELECT caller,callee,line,col,returned FROM calls WHERE callee='lib.f';"
	for _, step := range []struct {
		text, want string
		parses     uint64
	}{
		{w["lib.py"], "app.g|lib.f|2|17|1\n", 66},
		{"def other(): return 1\n", "", 67},
		{"def f(): return 1\ndef f(): return 2\n", "", 68},
		{"def f(): return 1\nf=other\n", "", 69},
		{"def f(): return 1\nfrom other import f\n", "", 70},
		{"def f(): return 1\ninvalid = (\n", "", 71},
		{w["lib.py"], "app.g|lib.f|2|17|1\n", 71},
	} {
		w["lib.py"] = step.text
		for range 2 {
			if got := c.query(t, query, 3); got != step.want || c.p.ParseCount() != step.parses {
				t.Fatalf("stale imported call %q parses=%d stats=%+v", got, c.p.ParseCount(), c.cache.Stats())
			}
		}
	}
	if c.cache.Stats().ModuleHits < 64*8 {
		t.Fatalf("streamed summaries rebuilt: %+v", c.cache.Stats())
	}
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	src := graph.NewSourceWithBudget(cache, w, New(), nil)
	defer src.Close()
	tables := []string{"calls"}
	for _, target := range []string{"lib.f", "pkg.m0.f", "lib.f"} {
		subset, err := src.LoadCallee(t.Context(), tables, target)
		testutil.FailErr(t, "project target", err)
		full, err := src.Load(t.Context(), tables)
		testutil.FailErr(t, "full graph", err)
		hit := false
		for _, row := range full.Tables["calls"] {
			if row[1] != target {
				continue
			}
			if hit || len(subset.Tables["calls"]) != 1 || !reflect.DeepEqual(row, subset.Tables["calls"][0]) {
				t.Fatalf("projection mismatch %v %v", row, subset.Tables["calls"])
			}
			hit = true
		}
		if !hit || full.ID != subset.ID {
			t.Fatalf("lost scope %s", target)
		}
	}
}

func TestCallDemandParityAcrossThresholdAndOrder(t *testing.T) {
	for _, size := range []int{31, 32, 33} {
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
				if count != strings.Count(sql, "SELECT caller")+strings.Count(sql, "SELECT c.caller") || c.p.ParseCount() != uint64(len(w)) {
					t.Fatalf("size=%d partial=%t %q yielded %q stats=%+v", size, partial, sql, got, c.cache.Stats())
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
}

func TestRepeatedTargetLookupDoesNotAccumulate(t *testing.T) {
	w := workspace{"lib.py": "def f(): return 1\ndef g(): return f()\n"}
	for i := range 32 {
		w[fmt.Sprintf("empty%d.py", i)] = "# unrelated\n"
	}
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	s := graph.NewSourceWithBudget(cache, w, New(), nil)
	defer s.Close()
	load := func(ctx context.Context, name string) error {
		_, err := s.LoadCallee(ctx, []string{"calls"}, name)
		return err
	}
	testutil.FailErr(t, "cold", load(t.Context(), "lib.f"))
	baseline := cache.Stats()
	for i := range 128 {
		testutil.FailErr(t, "hit", load(t.Context(), "lib.f"))
		testutil.FailErr(t, "miss", load(t.Context(), fmt.Sprintf("unknown.%d", i)))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := load(ctx, "lib.f"); !errors.Is(err, context.Canceled) {
		t.Fatalf("served canceled target: %v", err)
	}
	if after := cache.Stats(); after != baseline {
		t.Fatalf("unbounded work: %+v -> %+v", baseline, after)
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
					atPath := func(rows [][]driver.Value) [][]driver.Value {
						var selected [][]driver.Value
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

func TestModuleScopeAcrossCompactAndFullLowering(t *testing.T) {
	for _, extra := range []int{0, 32} {
		w := workspace{
			"pkg/lib.py":      "def f(): return 1\n",
			"pkg/use.py":      "from .lib import f\nclass C:\n def f(self): return 2\n def run(self): return f()\n",
			"pkg/invalid.py":  "from ..lib import f\ndef bad(): return f()\n",
			"pkg/masked.py":   "def f(): return 4\nfrom .external import *\ndef bad(): return f()\n",
			"pkg/importer.py": "from .masked import f\ndef bad(): return f()\n",
			"lib.py":          "def f(): return 3\n",
		}
		for i := range extra {
			w[fmt.Sprintf("padding%d.py", i)] = "# No declarations\n"
		}
		c := managed(t, w)
		const sql = "SELECT caller,callee FROM calls ORDER BY 1;"
		for range 2 {
			if got := c.query(t, sql, 3); got != "pkg.use.C.run|pkg.lib.f\n" {
				t.Fatalf("calls with %d extra files: %q", extra, got)
			}
		}
	}
}
