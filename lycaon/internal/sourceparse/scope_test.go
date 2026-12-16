package sourceparse

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A path prefix predicate narrows which files are analyzed, for every
// relation whose rows belong to the file they name. The scoped statement
// returns exactly the rows the unscoped one keeps, analyzes only matching
// files, and answers the same within the room it needed.
func TestPathPrefixAnalyzesOnlyMatchingFiles(t *testing.T) {
	const files, inside = 24, 6
	objects, err := schema.Objects()
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for _, o := range objects {
		if o.Kind == schema.Graph && relation.PrefixLocal(o.Name) {
			tables = append(tables, o.Name)
		}
	}
	checked := map[string]int{}
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := workspace{}
			for i := range files {
				dir := "out"
				if i < inside {
					dir = "In"
				}
				w[fmt.Sprintf("%s/m%02d/%s", dir, i, s.Path)] = s.Text
			}
			run := func(limit int64, sql string) statement {
				session := openSession(t, w)
				defer session.close()
				r := session.run(limit, sql)
				slices.Sort(r.rows)
				return r
			}
			for _, table := range tables {
				// OR keeps the predicate in SQLite, so the whole tree is analyzed.
				full := run(1<<40, "SELECT * FROM "+table+" WHERE path LIKE 'in/%' OR 0;")
				if full.kind != "" || len(full.rows) == 0 {
					continue // this sample publishes no rows here
				}
				cost := fileCost(t, full.analysis, files)
				// SQLite LIKE folds ASCII case, so the scope must too.
				scoped := "SELECT * FROM " + table + " WHERE path LIKE 'in/%';"
				got := run(1<<40, scoped)
				if got.kind != "" || !slices.Equal(got.rows, full.rows) || got.analysis[cost] != inside {
					t.Fatalf("%s: scoped rows %d (want %d), %d files analyzed of %d inside: %+v", table, len(got.rows), len(full.rows), got.analysis[cost], inside, got)
				}
				// Room for the scoped files alone answers the scoped statement.
				tight := run(got.peak, scoped)
				if tight.kind != "" || tight.status != got.status || !slices.Equal(tight.rows, full.rows) {
					t.Fatalf("%s: scoped at its own need %d: %+v", table, got.peak, tight)
				}
				checked[table]++
			}
		})
	}
	t.Logf("grammars scoped per relation: %v", checked)
	for _, table := range []string{"calls", "definitions", "nodes"} {
		if checked[table] == 0 {
			t.Errorf("no grammar published %s rows", table)
		}
	}
}

// A call into a module outside the scope stays unresolved and keeps the
// scoped answer incomplete; it never resolves as if the module were absent.
func TestPathPrefixLeavesCallsOutOfScopeUnresolved(t *testing.T) {
	for _, m := range grammar.ModuleImports {
		t.Run(m.Lang, func(t *testing.T) {
			w := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText}
			stem := strings.TrimSuffix(m.Caller, path.Ext(m.Caller))
			if strings.HasPrefix(strings.ToLower(m.Provider), strings.ToLower(stem)) {
				t.Fatalf("provider %s shares the caller's stem %s", m.Provider, stem)
			}
			full := runWithin(t, w, 1<<40, fmt.Sprintf("SELECT count(*) FROM calls WHERE path = '%s';", m.Caller))
			scoped := runWithin(t, w, 1<<40, fmt.Sprintf("SELECT count(*) FROM calls WHERE path LIKE '%s%%';", stem))
			if !slices.Equal(full.rows, []string{"1"}) || !slices.Equal(scoped.rows, []string{"0"}) || scoped.status != 3 || !scoped.incomplete {
				t.Fatalf("full %+v, scoped %+v", full, scoped)
			}
		})
	}
}
