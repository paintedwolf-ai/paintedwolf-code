package sourceparse

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A path prefix predicate narrows which files are analyzed, for every
// relation whose rows belong to the file they name. The scoped statement
// returns exactly the rows the unscoped one keeps, analyzes only matching
// files, and answers the same within the room it needed.
func TestPathPrefixAnalyzesOnlyMatchingFiles(t *testing.T) {
	const files, inside = 24, 6
	tables := prefixTables(t)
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

// A call into a module outside the prefix resolves through the whole-inventory
// export index identically to the full answer; when the export index is
// unavailable, it stays unresolved with outside_scope and keeps the scoped
// answer incomplete.
func TestPathPrefixLeavesCallsOutOfScopeUnresolved(t *testing.T) {
	for _, m := range grammar.ImportForms {
		if m.Form != "module" || !importBinds(t, m) {
			continue
		}
		t.Run(m.Lang, func(t *testing.T) {
			w := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText}
			stem := strings.TrimSuffix(m.Caller, path.Ext(m.Caller))
			if strings.HasPrefix(strings.ToLower(m.Provider), strings.ToLower(stem)) {
				t.Fatalf("provider %s shares the caller's stem %s", m.Provider, stem)
			}
			qFull := fmt.Sprintf("SELECT count(*) FROM calls WHERE path = '%s';", m.Caller)
			qScoped := fmt.Sprintf("SELECT count(*) FROM calls WHERE path LIKE '%s%%';", stem)
			qUnres := fmt.Sprintf("SELECT DISTINCT reason FROM unresolved_calls WHERE path LIKE '%s%%' ORDER BY 1;", stem)

			full := runWithin(t, w, 1<<40, qFull)
			scoped := runWithin(t, w, 1<<40, qScoped)
			if !slices.Equal(full.rows, []string{"1"}) || !slices.Equal(scoped.rows, full.rows) {
				t.Fatalf("with export index: full %+v, scoped %+v", full, scoped)
			}

			refused := openIndexRefusedSession(t, prefixView{workspace: w})
			defer refused.close()
			noIdx := refused.run(1<<40, qScoped)
			noIdxUnres := refused.run(1<<40, qUnres)
			if !slices.Equal(noIdx.rows, []string{"0"}) || noIdx.status != 3 || !noIdx.incomplete {
				t.Fatalf("without export index: got %+v, want rows=[0] status=3 incomplete=true", noIdx)
			}
			if !slices.Equal(noIdxUnres.rows, []string{"outside_scope"}) {
				t.Fatalf("without export index unresolved reason: got %v, want [outside_scope]", noIdxUnres.rows)
			}
		})
	}
}
