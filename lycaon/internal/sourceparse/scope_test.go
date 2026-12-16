package sourceparse

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A path prefix predicate narrows which files are analyzed. The scoped
// statement returns exactly the rows the unscoped one returns for matching
// paths, analyzes only matching files, and fits where the whole tree does
// not.
func TestPathPrefixAnalyzesOnlyMatchingFiles(t *testing.T) {
	const files, inside = 24, 6
	const rows = "SELECT caller_id,callee_id,path,line,col FROM calls%s ORDER BY 1,2,3,4,5;"
	scoped := 0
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
			probe := openSession(t, w)
			full := probe.run(1<<40, fmt.Sprintf(rows, ""))
			probe.close()
			if full.kind != "" || len(full.rows) == 0 {
				return // this grammar's sample publishes no call rows
			}
			var want []string
			for _, row := range full.rows {
				if strings.Contains(row, "|In/") {
					want = append(want, row)
				}
			}
			cost := fileCost(t, full.analysis, files)
			session := openSession(t, w)
			// SQLite LIKE folds ASCII case, so the scope must too.
			got := session.run(1<<40, fmt.Sprintf(rows, " WHERE path LIKE 'in/%'"))
			session.close()
			if got.kind != "" || !slices.Equal(got.rows, want) || got.analysis[cost] != inside {
				t.Fatalf("scoped rows %d (want %d), %d files analyzed of %d inside: %+v", len(got.rows), len(want), got.analysis[cost], inside, got)
			}
			// Room for the scoped files alone answers the scoped statement.
			session = openSession(t, w)
			tight := session.run(got.peak, fmt.Sprintf(rows, " WHERE path LIKE 'in/%'"))
			session.close()
			if tight.kind != "" || tight.status != got.status || !slices.Equal(tight.rows, want) || got.peak >= full.peak {
				t.Fatalf("scoped at its own need %d (whole tree %d): %+v", got.peak, full.peak, tight)
			}
			scoped++
		})
	}
	t.Logf("%d of %d grammars publish call rows and were scoped", scoped, len(grammar.Samples))
	if scoped == 0 {
		t.Error("no grammar published scoped call rows")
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
