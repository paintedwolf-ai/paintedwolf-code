package sourceparse

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// prefixView wraps a workspace with PrefixInventory and PathInventory support
// and an optional MaxFiles cap so tests can exercise both complete and partial
// whole-root inventories.
type prefixView struct {
	workspace
	rootID   string
	snapID   string
	maxFiles int
	partial  bool
}

func (v prefixView) Identity() graph.Identity {
	id := v.workspace.Identity()
	if v.rootID != "" {
		id.RootID = v.rootID
	}
	if v.snapID != "" {
		id.SnapshotID = v.snapID
	}
	return id
}

func (v prefixView) Files(ctx context.Context) ([]graph.File, error) {
	all, err := v.workspace.Files(ctx)
	if err != nil {
		return nil, err
	}
	if v.maxFiles > 0 && len(all) > v.maxFiles {
		return all[:v.maxFiles], graph.ErrInventoryPartial
	}
	if v.partial {
		return all, graph.ErrInventoryPartial
	}
	return all, nil
}

func (v prefixView) FilesAt(ctx context.Context, p string) ([]graph.File, error) {
	all, err := v.workspace.Files(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range all {
		if f.Path == p {
			return []graph.File{f}, nil
		}
	}
	return nil, nil
}

func (v prefixView) FilesUnder(ctx context.Context, prefix string) ([]graph.File, error) {
	all, err := v.workspace.Files(ctx)
	if err != nil {
		return nil, err
	}
	var matched []graph.File
	for _, f := range all {
		if relation.MatchesPrefix(f.Path, prefix) {
			matched = append(matched, f)
		}
	}
	if v.maxFiles > 0 && len(matched) > v.maxFiles {
		return matched[:v.maxFiles], graph.ErrInventoryPartial
	}
	return matched, nil
}

type prefixSession struct {
	t        *testing.T
	cache    *graph.Cache
	parser   *Parser
	broker   shell.Broker
	budget   *capped
	maxFiles int
	close    func()
}

func openPrefixSession(t *testing.T, view prefixView) *prefixSession {
	t.Helper()
	s := &prefixSession{
		t:        t,
		cache:    graph.NewCacheWithBudget(&capped{limit: 1 << 40}),
		parser:   New(),
		maxFiles: view.maxFiles,
	}
	r := inventory{area.Inventory{
		Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"},
		Roots: []area.Root{{ID: "fixture", Label: "sample", Visible: true, Authority: "visible"}},
	}}
	directory := area.NewDirectory(filepath.Join(t.TempDir(), "private"), func() error {
		t.Error("attempted persistence")
		return graph.ErrRevoked
	})
	f, err := directory.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture inventory", err)
	s.broker, err = f.StoredBroker("/db", false, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		v := view
		v.rootID = key
		v.snapID = "1"
		src := graph.NewSourceWithBudget(s.cache, v, s.parser, s.budget)
		src.MaxFiles = s.maxFiles
		return src, src, nil
	})
	testutil.FailErr(t, "workspace broker", err)
	s.close = func() {
		for _, entry := range f.Entries() {
			s.cache.Revoke(entry.Key)
		}
		testutil.FailErr(t, "release directory", directory.Close())
	}
	return s
}

func (s *prefixSession) run(limit int64, statements ...string) statement {
	s.t.Helper()
	s.budget = &capped{limit: limit}
	var out, diagnostics bytes.Buffer
	res, err := shell.Run(s.t.Context(), shell.Invocation{
		Args:        []string{"/db/sample.db", strings.Join(statements, mark)},
		Stdout:      &out,
		Stderr:      &diagnostics,
		Broker:      s.broker,
		Budget:      s.budget,
		OperationID: "1",
	})
	if s.budget.held != 0 {
		s.t.Fatalf("invocation left %d bytes charged", s.budget.held)
	}
	ans := statement{
		status:       res.Status,
		incomplete:   res.IncompleteEvidence,
		kind:         shell.Kind(err),
		peak:         s.budget.peak,
		limitedFiles: res.LimitedFiles,
		narrows:      res.PrefixNarrows(),
	}
	text := out.String()
	if i := strings.LastIndex(text, "statement\n"); i >= 0 {
		text = text[i+len("statement\n"):]
	}
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			ans.rows = append(ans.rows, trimmed)
		}
	}
	return ans
}

// indexRefusedBudget rejects the summaryFileChargeBytes*len(inventory)
// reservation so pass-1 export index construction fails with ErrLimit while
// leaving room for the prefix subset's own full analysis.
type indexRefusedBudget struct {
	inner          relation.Budget
	wholeFileCount int64
}

func (b *indexRefusedBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if n == 1088*b.wholeFileCount {
		return nil, graph.ErrLimit
	}
	return b.inner.Reserve(ctx, root, n)
}

func openIndexRefusedSession(t *testing.T, view prefixView) *prefixSession {
	t.Helper()
	s := &prefixSession{
		t:        t,
		cache:    graph.NewCacheWithBudget(&capped{limit: 1 << 40}),
		parser:   New(),
		maxFiles: view.maxFiles,
	}
	r := inventory{area.Inventory{
		Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"},
		Roots: []area.Root{{ID: "fixture", Label: "sample", Visible: true, Authority: "visible"}},
	}}
	directory := area.NewDirectory(filepath.Join(t.TempDir(), "private"), func() error {
		t.Error("attempted persistence")
		return graph.ErrRevoked
	})
	f, err := directory.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture inventory", err)
	fileCount := int64(len(view.workspace))
	s.broker, err = f.StoredBroker("/db", false, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		v := view
		v.rootID = key
		v.snapID = "1"
		b := &indexRefusedBudget{inner: s.budget, wholeFileCount: fileCount}
		src := graph.NewSourceWithBudget(s.cache, v, s.parser, b)
		src.MaxFiles = s.maxFiles
		return src, src, nil
	})
	testutil.FailErr(t, "workspace broker", err)
	s.close = func() {
		for _, entry := range f.Entries() {
			s.cache.Revoke(entry.Key)
		}
		testutil.FailErr(t, "release directory", directory.Close())
	}
	return s
}

func filterRowsByPrefix(rows [][]any, pathCol int, prefix string) []string {
	var out []string
	for _, r := range rows {
		p, _ := r[pathCol].(string)
		if relation.MatchesPrefix(p, prefix) {
			parts := make([]string, len(r))
			for i, v := range r {
				parts[i] = fmt.Sprint(v)
			}
			out = append(out, strings.Join(parts, "|"))
		}
	}
	slices.Sort(out)
	return out
}

// TestPrefixDeclaredPackageNoFalseResolution verifies that a declared-package
// caller under src/ calling a name declared in src/ and again in lib/ reports
// ambiguous_target with the export index (matching the full answer) and
// outside_scope when the export index is refused or the whole inventory is
// partial. Never falsely resolves to the src/ declaration.
func TestPrefixDeclaredPackageNoFalseResolution(t *testing.T) {
	cases := []struct {
		name  string
		files workspace
	}{
		{
			name: "java",
			files: workspace{
				"src/Caller.java": "package demo;\nimport static demo.Api.ping;\nclass Caller { void go() { ping(); } }\n",
				"src/ApiA.java":   "package demo;\nclass Api { static void ping() {} }\n",
				"lib/ApiB.java":   "package demo;\nclass Api { static void ping() {} }\n",
			},
		},
		{
			name: "kotlin",
			files: workspace{
				"src/Caller.kt": "package demo\nimport demo.ping\nfun go() { ping() }\n",
				"src/ApiA.kt":   "package demo\nfun ping() {}\n",
				"lib/ApiB.kt":   "package demo\nfun ping() {}\n",
			},
		},
		{
			name: "c_sharp",
			files: workspace{
				"src/Caller.cs": "using X = Api;\nclass Caller { int Go() => X.Ping(); }\n",
				"src/ApiA.cs":   "class Api { public static int Ping() => 1; }\n",
				"lib/ApiB.cs":   "class Api { public static int Ping() => 2; }\n",
			},
		},
	}

	const qCalls = "SELECT caller, callee, path, line FROM calls WHERE path LIKE 'src/%' ORDER BY 1,2,3,4;"
	const qCTE = "WITH c AS (SELECT caller, callee, path, line FROM calls) SELECT caller, callee, path, line FROM c WHERE path LIKE 'src/%' ORDER BY 1,2,3,4;"
	const qUnresolved = "SELECT path, spelling, reason FROM unresolved_calls WHERE path LIKE 'src/%' ORDER BY 1,2,3;"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Full answer baseline and CTE equivalence, plus both statement orders.
			s := openPrefixSession(t, prefixView{workspace: tc.files})
			defer s.close()

			cteCalls := s.run(1<<40, qCTE)
			if len(cteCalls.rows) != 0 {
				t.Fatalf("full CTE should be ambiguous (0 resolved calls), got %v", cteCalls.rows)
			}

			// Prefix statement builds export index itself.
			builtCalls := s.run(1<<40, qCalls)
			builtUnres := s.run(1<<40, qUnresolved)
			if len(builtCalls.rows) != 0 {
				t.Fatalf("prefix calls with built index falsely resolved: %v", builtCalls.rows)
			}
			if len(builtUnres.rows) != 1 || !strings.HasSuffix(builtUnres.rows[0], "|ambiguous_target") {
				t.Fatalf("prefix unresolved with built index: got %v, want ambiguous_target", builtUnres.rows)
			}

			// Earlier full statement holds export index; prefix statement reuses it.
			heldCalls := s.run(1<<40, "SELECT count(*) FROM calls;", qCalls)
			heldUnres := s.run(1<<40, "SELECT count(*) FROM calls;", qUnresolved)
			if !slices.Equal(heldCalls.rows, builtCalls.rows) || !slices.Equal(heldUnres.rows, builtUnres.rows) {
				t.Fatalf("held index differed from built: calls=%v/%v unres=%v/%v", heldCalls.rows, builtCalls.rows, heldUnres.rows, builtUnres.rows)
			}

			// Reverse order: prefix first, then full statement.
			revFull := s.run(1<<40, qCalls, qCTE)
			if !slices.Equal(revFull.rows, cteCalls.rows) {
				t.Fatalf("reverse order full differed: %v vs %v", revFull.rows, cteCalls.rows)
			}

			// Export index refused by budget -> unresolved outside_scope, never resolved.
			refused := openIndexRefusedSession(t, prefixView{workspace: tc.files})
			defer refused.close()
			refCalls := refused.run(1<<40, qCalls)
			refUnres := refused.run(1<<40, qUnresolved)
			if len(refCalls.rows) != 0 {
				t.Fatalf("refused index falsely resolved calls: %v", refCalls.rows)
			}
			if !refCalls.incomplete {
				t.Fatalf("refused index must be incomplete, never a proven absence")
			}
			if len(refUnres.rows) != 1 || !strings.HasSuffix(refUnres.rows[0], "|outside_scope") {
				t.Fatalf("refused index unresolved: got %v, want outside_scope", refUnres.rows)
			}

			// Whole inventory partial -> unresolved outside_scope, never resolved.
			partial := openPrefixSession(t, prefixView{workspace: tc.files, partial: true})
			defer partial.close()
			partCalls := partial.run(1<<40, qCalls)
			partUnres := partial.run(1<<40, qUnresolved)
			if len(partCalls.rows) != 0 || !partCalls.incomplete {
				t.Fatalf("partial whole inventory calls: rows=%v incomplete=%v", partCalls.rows, partCalls.incomplete)
			}
			if len(partUnres.rows) != 1 || !strings.HasSuffix(partUnres.rows[0], "|outside_scope") {
				t.Fatalf("partial whole inventory unresolved: got %v, want outside_scope", partUnres.rows)
			}
		})
	}
}

// TestPrefixPathNamedModulesAndConfinedSets verifies Python, Go, JavaScript,
// TypeScript, Rust, and Dart prefix queries with the export index and without
// it (both refused by budget and partial whole inventory), including sets
// confined to the prefix that still resolve without the index.
func TestPrefixPathNamedModulesAndConfinedSets(t *testing.T) {
	t.Run("python_outside_import_and_mutation", func(t *testing.T) {
		w := workspace{
			"src/app.py":  "from lib.util import helper\n\ndef run():\n    return helper()\n",
			"lib/util.py": "def helper():\n    return 1\n",
		}
		const qCalls = "SELECT caller, callee, path FROM calls WHERE path LIKE 'src/%' ORDER BY 1,2,3;"
		const qCTE = "WITH c AS (SELECT caller, callee, path FROM calls) SELECT caller, callee, path FROM c WHERE path LIKE 'src/%' ORDER BY 1,2,3;"
		const qUnres = "SELECT path, spelling, reason FROM unresolved_calls WHERE path LIKE 'src/%' ORDER BY 1,2,3;"

		s := openPrefixSession(t, prefixView{workspace: w})
		defer s.close()
		want := s.run(1<<40, qCTE)
		got := s.run(1<<40, qCalls)
		if len(want.rows) != 1 || !slices.Equal(got.rows, want.rows) {
			t.Fatalf("with index: got=%v want=%v", got.rows, want.rows)
		}

		// Refused index -> outside_scope, never resolved and never a proven absence.
		refused := openIndexRefusedSession(t, prefixView{workspace: w})
		defer refused.close()
		rCalls := refused.run(1<<40, qCalls)
		rUnres := refused.run(1<<40, qUnres)
		if len(rCalls.rows) != 0 || !rCalls.incomplete || rCalls.status != 3 {
			t.Fatalf("refused Python calls must be empty and incomplete (status 3): rows=%v incomplete=%v status=%d", rCalls.rows, rCalls.incomplete, rCalls.status)
		}
		if len(rUnres.rows) != 1 || !strings.HasSuffix(rUnres.rows[0], "|outside_scope") {
			t.Fatalf("refused Python unresolved: got %v, want outside_scope", rUnres.rows)
		}
	})

	t.Run("go_sibling_outside_filename_prefix_vs_confined_dir", func(t *testing.T) {
		w := workspace{
			"src/acall.go": "package demo\nfunc Run() { Helper() }\n",
			"src/bdecl.go": "package demo\nfunc Helper() {}\n",
		}
		// File-name prefix src/a excludes sibling src/bdecl.go in the same Go dir.
		const qSplit = "SELECT caller, callee, path FROM calls WHERE path LIKE 'src/a%' ORDER BY 1,2,3;"
		const qSplitUnres = "SELECT path, spelling, reason FROM unresolved_calls WHERE path LIKE 'src/a%' ORDER BY 1,2,3;"
		// Directory prefix src/ confines the whole Go directory src.
		const qDir = "SELECT caller, callee, path FROM calls WHERE path LIKE 'src/%' ORDER BY 1,2,3;"

		s := openPrefixSession(t, prefixView{workspace: w})
		defer s.close()
		gotSplit := s.run(1<<40, qSplit)
		if len(gotSplit.rows) != 1 || !strings.Contains(gotSplit.rows[0], "Helper") {
			t.Fatalf("Go file-name prefix with index: got %v, want Helper edge", gotSplit.rows)
		}

		refused := openIndexRefusedSession(t, prefixView{workspace: w})
		defer refused.close()
		refSplit := refused.run(1<<40, qSplit)
		refSplitUnres := refused.run(1<<40, qSplitUnres)
		if len(refSplit.rows) != 0 || !refSplit.incomplete {
			t.Fatalf("Go split prefix without index must be empty and incomplete: rows=%v incomplete=%v", refSplit.rows, refSplit.incomplete)
		}
		if len(refSplitUnres.rows) != 1 || !strings.HasSuffix(refSplitUnres.rows[0], "|outside_scope") {
			t.Fatalf("Go split prefix without index unresolved: got %v, want outside_scope", refSplitUnres.rows)
		}

		// Directory prefix src/ confines the entire Go directory src, so it still
		// resolves even without the export index.
		refDir := refused.run(1<<40, qDir)
		if !slices.Equal(refDir.rows, gotSplit.rows) {
			t.Fatalf("Go confined dir prefix without index: got %v, want %v", refDir.rows, gotSplit.rows)
		}
	})

	t.Run("js_confined_module_resolves_while_outside_is_outside_scope", func(t *testing.T) {
		w := workspace{
			"src/app.js":    "import { localFn } from './local.js';\nimport { extFn } from '../lib/ext.js';\nfunction run() { localFn(); extFn(); }\n",
			"src/local.js":  "export function localFn() { return 1; }\n",
			"lib/ext.js":    "export { realFn as extFn } from './target.js';\n",
			"lib/target.js": "export function realFn() { return 2; }\n",
		}
		// Prefix 'src' (without trailing '/') provably confines every path that
		// dotted() maps to 'src.local' (both src/local.js and src.local.js),
		// while 'lib.ext' remains outside scope.
		const qCalls = "SELECT caller, callee, path FROM calls WHERE path LIKE 'src%' ORDER BY 1,2,3;"
		const qUnres = "SELECT path, spelling, reason FROM unresolved_calls WHERE path LIKE 'src%' ORDER BY 1,2,3;"

		s := openPrefixSession(t, prefixView{workspace: w})
		defer s.close()
		withIdx := s.run(1<<40, qCalls)
		if len(withIdx.rows) != 2 {
			t.Fatalf("JS with index: got %v, want 2 edges (localFn + realFn)", withIdx.rows)
		}

		refused := openIndexRefusedSession(t, prefixView{workspace: w})
		defer refused.close()
		noIdxCalls := refused.run(1<<40, qCalls)
		noIdxUnres := refused.run(1<<40, qUnres)
		if len(noIdxCalls.rows) != 1 || !strings.Contains(noIdxCalls.rows[0], "localFn") {
			t.Fatalf("JS without index should still resolve provably confined src.local under 'src%%': got %v", noIdxCalls.rows)
		}
		if len(noIdxUnres.rows) != 1 || !strings.HasSuffix(noIdxUnres.rows[0], "|outside_scope") {
			t.Fatalf("JS without index outside import should be outside_scope: got %v", noIdxUnres.rows)
		}
	})
}

// TestPrefixDottedPathCollisionPreservesUncertainty verifies that when dotted()
// collapses '/' and literal '.' to the same module name (for example src/lib.js
// and src.lib.js both indexing as src.lib), a 'src/' prefix never falsely
// assumes confinement without a complete export index, across every applicable
// path-named catalog provider.
func TestPrefixDottedPathCollisionPreservesUncertainty(t *testing.T) {
	cases := []struct {
		lang            string
		base            workspace
		competingPath   string
		competingText   string
		wantAmbigReason string
		wantCallee      string
	}{
		{
			lang: "javascript",
			base: workspace{
				"src/app.js": "import { ping } from './lib.js';\nfunction run() { return ping(); }\n",
				"src/lib.js": "export function ping() { return 1; }\n",
			},
			competingPath:   "src.lib.js",
			competingText:   "export function ping() { return 2; }\n",
			wantAmbigReason: "ambiguous_module",
			wantCallee:      "src.lib.ping",
		},
		{
			lang: "typescript",
			base: workspace{
				"src/app.ts": "import { ping } from './lib.ts';\nfunction run(): number { return ping(); }\n",
				"src/lib.ts": "export function ping(): number { return 1; }\n",
			},
			competingPath:   "src.lib.ts",
			competingText:   "export function ping(): number { return 2; }\n",
			wantAmbigReason: "ambiguous_module",
			wantCallee:      "src.lib.ping",
		},
		{
			lang: "go",
			base: workspace{
				"src/app/main.go": "package app\nimport \"src/lib\"\nfunc Run() { lib.Ping() }\n",
				"src/lib/a.go":    "package lib\nfunc Ping() {}\n",
			},
			competingPath:   "src.lib/b.go",
			competingText:   "package lib\nfunc Ping() {}\n",
			wantAmbigReason: "ambiguous_import",
			wantCallee:      "src.lib.Ping",
		},
		{
			lang: "rust",
			base: workspace{
				"src/app.rs": "use src::lib::ping;\nfn run() { ping(); }\n",
				"src/lib.rs": "pub fn ping() {}\n",
			},
			competingPath:   "src.lib.rs",
			competingText:   "pub fn ping() {}\n",
			wantAmbigReason: "ambiguous_import",
			wantCallee:      "src.lib.ping",
		},
		{
			lang: "dart",
			base: workspace{
				"src/app.dart": "import 'lib.dart' show ping;\nvoid run() { ping(); }\n",
				"src/lib.dart": "void ping() {}\n",
			},
			competingPath:   "src.lib.dart",
			competingText:   "void ping() {}\n",
			wantAmbigReason: "ambiguous_import",
			wantCallee:      "src.lib.ping",
		},
	}

	const qSlashCalls = "SELECT caller, callee, callee_id, path FROM calls WHERE path LIKE 'src/%' ORDER BY 1,2,3,4;"
	const qSlashCTE = "WITH c AS (SELECT caller, callee, callee_id, path FROM calls) SELECT caller, callee, callee_id, path FROM c WHERE path LIKE 'src/%' ORDER BY 1,2,3,4;"
	const qSlashUnres = "SELECT path, reason FROM unresolved_calls WHERE path LIKE 'src/%' ORDER BY 1,2;"
	const qNoSlashCalls = "SELECT caller, callee, callee_id, path FROM calls WHERE path LIKE 'src%' ORDER BY 1,2,3,4;"

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			colliding := workspace{}
			for k, v := range tc.base {
				colliding[k] = v
			}
			colliding[tc.competingPath] = tc.competingText

			// 1. Complete inventory with competing outside file + export index:
			// pushed prefix matches full CTE (ambiguous, 0 resolved calls).
			fullSess := openPrefixSession(t, prefixView{workspace: colliding})
			defer fullSess.close()
			cteColl := fullSess.run(1<<40, qSlashCTE)
			idxColl := fullSess.run(1<<40, qSlashCalls)
			idxUnres := fullSess.run(1<<40, qSlashUnres)
			if len(cteColl.rows) != 0 || len(idxColl.rows) != 0 {
				t.Fatalf("complete colliding inventory should have 0 resolved calls: cte=%v idx=%v", cteColl.rows, idxColl.rows)
			}
			if len(idxUnres.rows) != 1 || !strings.HasSuffix(idxUnres.rows[0], "|"+tc.wantAmbigReason) {
				t.Fatalf("complete colliding inventory unresolved: got %v, want %s", idxUnres.rows, tc.wantAmbigReason)
			}

			// 2. Complete inventory with competing outside file + index refused:
			// 'src/' must report outside_scope, never falsely resolving to src/lib.
			refColl := openIndexRefusedSession(t, prefixView{workspace: colliding})
			defer refColl.close()
			refCalls := refColl.run(1<<40, qSlashCalls)
			refUnres := refColl.run(1<<40, qSlashUnres)
			if len(refCalls.rows) != 0 || !refCalls.incomplete || refCalls.status != 3 {
				t.Fatalf("refused colliding calls must be empty and incomplete: rows=%v incomplete=%v status=%d", refCalls.rows, refCalls.incomplete, refCalls.status)
			}
			if len(refUnres.rows) != 1 || !strings.HasSuffix(refUnres.rows[0], "|outside_scope") {
				t.Fatalf("refused colliding unresolved: got %v, want outside_scope", refUnres.rows)
			}

			// 3. Partial whole inventory (prefix 'src/' itself is fully listed):
			// 'src/' must still report outside_scope, never falsely resolving.
			partColl := openPrefixSession(t, prefixView{workspace: colliding, partial: true})
			defer partColl.close()
			partCalls := partColl.run(1<<40, qSlashCalls)
			partUnres := partColl.run(1<<40, qSlashUnres)
			if len(partCalls.rows) != 0 || !partCalls.incomplete || partCalls.status != 3 {
				t.Fatalf("partial colliding calls must be empty and incomplete: rows=%v incomplete=%v status=%d", partCalls.rows, partCalls.incomplete, partCalls.status)
			}
			if len(partUnres.rows) != 1 || !strings.HasSuffix(partUnres.rows[0], "|outside_scope") {
				t.Fatalf("partial colliding unresolved: got %v, want outside_scope", partUnres.rows)
			}

			// 4. Complete inventory without competing file:
			// with export index, 'src/' resolves to the exact full callee_id;
			// without index, 'src/' is outside_scope (cannot rule out src.lib.*),
			// while 'src%' (which provably covers both src/lib.* and src.lib.*)
			// still resolves to the exact same callee_id.
			cleanSess := openPrefixSession(t, prefixView{workspace: tc.base})
			defer cleanSess.close()
			wantClean := cleanSess.run(1<<40, qSlashCTE)
			gotClean := cleanSess.run(1<<40, qSlashCalls)
			if len(wantClean.rows) != 1 || !strings.Contains(wantClean.rows[0], "|"+tc.wantCallee+"|") || !slices.Equal(gotClean.rows, wantClean.rows) {
				t.Fatalf("clean with index: got=%v want=%v (callee %s)", gotClean.rows, wantClean.rows, tc.wantCallee)
			}

			refClean := openIndexRefusedSession(t, prefixView{workspace: tc.base})
			defer refClean.close()
			refSlash := refClean.run(1<<40, qSlashCalls)
			refSlashUnres := refClean.run(1<<40, qSlashUnres)
			if len(refSlash.rows) != 0 || !refSlash.incomplete || len(refSlashUnres.rows) != 1 || !strings.HasSuffix(refSlashUnres.rows[0], "|outside_scope") {
				t.Fatalf("clean refused 'src/': calls=%v incomplete=%v unres=%v, want outside_scope", refSlash.rows, refSlash.incomplete, refSlashUnres.rows)
			}
			refConfined := refClean.run(1<<40, qNoSlashCalls)
			if !slices.Equal(refConfined.rows, wantClean.rows) {
				t.Fatalf("clean refused 'src%%' (provably confined): got=%v want=%v", refConfined.rows, wantClean.rows)
			}
		})
	}
}

// TestPrefixExportIndexMatchesFullAnswerWithLeftOutOutsideFile verifies that an
// oversized file outside the prefix produces the exact same origin_left_out
// reason and diagnostic in a pushed prefix query as in a full query.
func TestPrefixExportIndexMatchesFullAnswerWithLeftOutOutsideFile(t *testing.T) {
	oversized := "def big():\n" + strings.Repeat("# padding\n", 450000)
	if int64(len(oversized)) <= graph.MaxFileBytes {
		t.Fatalf("test setup error: oversized len %d <= MaxFileBytes %d", len(oversized), graph.MaxFileBytes)
	}
	w := workspace{
		"src/app.py":  "from lib.util import helper\n\ndef run():\n    return helper()\n",
		"lib/util.py": "def helper():\n    return 1\n",
		"lib/big.py":  oversized,
	}

	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	src := graph.NewSourceWithBudget(cache, prefixView{workspace: w, rootID: "leftout", snapID: "1"}, New(), nil)
	defer src.Close()

	fullSnap, err := src.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "full load", err)
	prefSnap, err := src.LoadPrefix(t.Context(), []string{"calls"}, "src/")
	testutil.FailErr(t, "prefix load", err)

	wantUnres := filterRowsByPrefix(fullSnap.Tables["unresolved_calls"], 3, "src/")
	gotUnres := filterRowsByPrefix(prefSnap.Tables["unresolved_calls"], 3, "src/")
	if len(wantUnres) != 1 || !strings.Contains(wantUnres[0], "origin_left_out") {
		t.Fatalf("expected full answer to report origin_left_out, got %v", wantUnres)
	}
	if !slices.Equal(gotUnres, wantUnres) {
		t.Fatalf("prefix unresolved_calls differed from full:\ngot:  %v\nwant: %v", gotUnres, wantUnres)
	}

	hasLeftOutDiag := func(snap relation.Snapshot) bool {
		for _, r := range snap.Tables["diagnostics"] {
			if r[0] == "origin_left_out" && r[3] == "python" {
				return true
			}
		}
		return false
	}
	if !hasLeftOutDiag(prefSnap) {
		t.Fatalf("prefix snapshot missing origin_left_out diagnostic: %v", prefSnap.Tables["diagnostics"])
	}
}

// TestPrefixBeyondWholeRootCapSQL verifies A10 end-to-end through SQL: with
// MaxFiles = N and 3N files in a/, b/, c/, path LIKE 'c/%' and path = 'c/...'
// return all rows under c/ identically before and after a full listing.
func TestPrefixBeyondWholeRootCapSQL(t *testing.T) {
	const capN = 4
	w := workspace{}
	for _, dir := range []string{"a", "b", "c"} {
		for i := range capN {
			w[fmt.Sprintf("%s/%02d.py", dir, i)] = fmt.Sprintf("def fn_%s_%d():\n    return %d\n", dir, i, i)
		}
	}

	const qPrefix = "SELECT path, name FROM definitions WHERE path LIKE 'c/%' ORDER BY 1,2;"
	const qExact = "SELECT path, name FROM definitions WHERE path = 'c/03.py' ORDER BY 1,2;"

	s := openPrefixSession(t, prefixView{workspace: w, maxFiles: capN})
	defer s.close()

	prefBefore := s.run(1<<40, qPrefix)
	prefAfter := s.run(1<<40, "SELECT count(*) FROM files;", qPrefix)
	if prefBefore.incomplete || len(prefBefore.rows) != capN*2 {
		t.Fatalf("prefix before full listing: incomplete=%v rows=%d (%v)", prefBefore.incomplete, len(prefBefore.rows), prefBefore.rows)
	}
	if !slices.Equal(prefAfter.rows, prefBefore.rows) {
		t.Fatalf("prefix after full listing differed: rows=%v want=%v", prefAfter.rows, prefBefore.rows)
	}

	exactBefore := s.run(1<<40, qExact)
	exactAfter := s.run(1<<40, "SELECT count(*) FROM files;", qExact)
	if exactBefore.incomplete || len(exactBefore.rows) != 2 {
		t.Fatalf("exact before full listing: incomplete=%v rows=%v", exactBefore.incomplete, exactBefore.rows)
	}
	if !slices.Equal(exactAfter.rows, exactBefore.rows) {
		t.Fatalf("exact after full listing differed: rows=%v want=%v", exactAfter.rows, exactBefore.rows)
	}
}

// TestPrefixIndependenceWithBuiltAndHeldExportIndex verifies A4 across the
// 32-file summary threshold: a prefix statement gives the same answer when it
// builds the export index itself, when an earlier summary-answered statement
// already held the export index, and when evaluated unscoped through a CTE.
// Also records the handoff metrics (files fully analyzed, peak with index built
// vs held).
func TestPrefixIndependenceWithBuiltAndHeldExportIndex(t *testing.T) {
	const totalFiles, insideFiles = 34, 4
	const qPrefix = "SELECT caller, callee, path, line FROM calls WHERE path LIKE 'in/%' ORDER BY 1,2,3,4;"
	const qCTE = "WITH c AS (SELECT caller, callee, path, line FROM calls) SELECT caller, callee, path, line FROM c WHERE path LIKE 'in/%' ORDER BY 1,2,3,4;"

	for _, sample := range grammar.Samples {
		t.Run(sample.Lang, func(t *testing.T) {
			w := workspace{}
			for i := range totalFiles {
				dir := "out"
				if i < insideFiles {
					dir = "in"
				}
				w[fmt.Sprintf("%s/m%02d/%s", dir, i, sample.Path)] = sample.Text
			}

			s := openPrefixSession(t, prefixView{workspace: w})
			defer s.close()

			cte := s.run(1<<40, qCTE)
			built := s.run(1<<40, qPrefix)
			held := s.run(1<<40, "SELECT count(*) FROM calls;", qPrefix)
			if !slices.Equal(built.rows, cte.rows) {
				t.Fatalf("built prefix rows != CTE:\nbuilt: %v\ncte:   %v", built.rows, cte.rows)
			}
			if !slices.Equal(held.rows, built.rows) {
				t.Fatalf("held prefix rows != built:\nheld:  %v\nbuilt: %v", held.rows, built.rows)
			}
			if sample.Lang == "python" {
				t.Logf("handoff fixture (%s, %d total, %d under in/): built_peak=%d held_peak=%d cte_peak=%d",
					sample.Lang, totalFiles, insideFiles, built.peak, held.peak, cte.peak)
			}
		})
	}
}

// TestPrefixOnlyFullyAnalyzesMatchingFiles verifies that a prefix calls query
// on a PrefixInventory view fully parses/analyzes only the files under the
// prefix (outside files contribute exports via pass 1 summaries alone).
func TestPrefixOnlyFullyAnalyzesMatchingFiles(t *testing.T) {
	w := workspace{
		"src/app.py":  "from lib.util import helper\n\ndef run():\n    return helper()\n",
		"lib/util.py": "def helper():\n    return 1\n",
	}
	for i := range 32 {
		w[fmt.Sprintf("lib/pad%02d.py", i)] = fmt.Sprintf("def pad_%d():\n    return %d\n", i, i)
	}
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	budget := &peakBudget{}
	src := graph.NewSourceWithBudget(cache, prefixView{workspace: w, rootID: "full-vs-prefix", snapID: "1"}, New(), budget)
	defer src.Close()

	snap, err := src.LoadPrefix(t.Context(), []string{"calls"}, "src/")
	testutil.FailErr(t, "load prefix calls", err)
	if len(snap.Tables["calls"]) != 1 {
		t.Fatalf("expected 1 cross-prefix call row, got %d", len(snap.Tables["calls"]))
	}
	var coveredPaths []string
	for _, row := range snap.Tables["coverage"] {
		if p, _ := row[0].(string); p != "" && row[1] == "calls" {
			coveredPaths = append(coveredPaths, p)
		}
	}
	if !slices.Equal(coveredPaths, []string{"src/app.py"}) {
		t.Fatalf("expected only src/app.py fully analyzed, got coverage paths %v", coveredPaths)
	}
	stats := cache.Stats()
	if stats.ModulePinned != 0 {
		t.Fatalf("expected 0 pinned summaries after prefix load, got %d", stats.ModulePinned)
	}
	if stats.ModuleMisses != uint64(len(w)) {
		t.Fatalf("expected %d pass-1 summary builds, got %d (stats=%+v)", len(w), stats.ModuleMisses, stats)
	}
	held, peak := budget.snapshot()
	t.Logf("handoff metrics (34 files, 1 under src/): covered_files=%d summary_misses=%d held=%d peak=%d",
		len(coveredPaths), stats.ModuleMisses, held, peak)
	testutil.FailErr(t, "close source", src.Close())
	if heldAfter, _ := budget.snapshot(); heldAfter != 0 {
		t.Fatalf("budget leaked after close: %d", heldAfter)
	}
}
