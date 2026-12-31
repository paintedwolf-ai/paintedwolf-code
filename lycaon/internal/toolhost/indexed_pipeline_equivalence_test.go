//go:build darwin || linux

package toolhost

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/search"
)

func findTreeDBPath(t *testing.T, cfgDir string) string {
	t.Helper()
	var found string
	err := filepath.WalkDir(cfgDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".db") {
			found = path
		}
		return nil
	})
	testutil.FailErr(t, "walk catalog config dir", err)
	if found == "" {
		t.Fatalf("no catalog .db file found under %s", cfgDir)
	}
	return found
}

func markCatalogRowsUnknownKind(t *testing.T, dbPath string, existingPaths []string, deletedPaths []string) {
	t.Helper()
	db, err := catalogdb.OpenCatalog(dbPath)
	testutil.FailErr(t, "open catalog db", err)
	defer func() { testutil.FailErr(t, "close catalog db", db.Close()) }()
	for _, p := range existingPaths {
		res, err := db.ExecContext(t.Context(), `UPDATE nodes SET is_dir=0, symlink=0, regular=0, mode=0 WHERE path=?`, p)
		testutil.FailErr(t, "mark unknown kind "+p, err)
		n, err := res.RowsAffected()
		testutil.FailErr(t, "rows affected "+p, err)
		if n != 1 {
			t.Fatalf("expected 1 node row for %q, updated %d", p, n)
		}
	}
	for _, p := range deletedPaths {
		name := filepath.Base(p)
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO nodes(path, search_path, search_name, parent, name, depth, indexed, agent_metadata, first_listed, is_dir, symlink, regular, hidden, size, mode, modified, refused)
			SELECT ?, ?, ?, parent, ?, depth, 1, 0, 0, 0, 0, 0, 0, 0, 0, modified, ''
			FROM nodes WHERE path='unk_live.js'
		`, p, p, name, name)
		testutil.FailErr(t, "insert stale unknown-kind row "+p, err)
	}
}

type rgFzfEquivalenceFixture struct {
	cfgOn    string
	envOn    *pipeSemanticsEnv
	envOff   *pipeSemanticsEnv
	catOn    *sourcecatalog.Catalog
	observed pipelinePlans
}

func setupRgFzfEquivalenceFixture(t *testing.T) *rgFzfEquivalenceFixture {
	t.Helper()
	f := &rgFzfEquivalenceFixture{cfgOn: t.TempDir()}
	f.envOn = newPipeSemanticsEnv(t)
	f.catOn = testCatalog(t, f.cfgOn)
	ownerToolsOn := pipeSemanticsOwnerTools(f.envOn.Fixture)
	ownerToolsOn.catalog = f.catOn
	ownerToolsOn.searchPlanMode = search.PlanModeForceOn
	ownerToolsOn.onPipelinePlan = f.observed.record
	ownersOn, err := ownerToolsOn.compose(f.envOn.Recorder)
	testutil.FailErr(t, "compose indexed owners", err)
	f.envOn.Runtime.Owners = ownersOn

	f.envOff = newPipeSemanticsEnv(t)
	ownerToolsOff := pipeSemanticsOwnerTools(f.envOff.Fixture)
	ownerToolsOff.searchPlanMode = search.PlanModeForceOff
	ownersOff, err := ownerToolsOff.compose(f.envOff.Recorder)
	testutil.FailErr(t, "compose generic owners", err)
	f.envOff.Runtime.Owners = ownersOff

	// Subtree has NO .git frontier and NO additional read filter.
	seed := func(dir string) {
		files := map[string]string{
			"x.js":             "export const x = 1;\n",
			"x_keep.js":        "export const keep = 1;\n",
			"x_skip.js":        "export const skip = 1;\n",
			"x.go":             "package p\n",
			"x.go.bak":         "decoy backup\n",
			"x.txt":            "plain text\n",
			"unk_live.js":      "export const live = 1;\n",
			"link_target.txt":  "target\n",
			"noise_001.py":     "x = 1\n",
			"noise_002.rs":     "fn main() {}\n",
			"sub/x_nested.js":  "export const nested = 1;\n",
			"sub/x_nested.go":  "package sub\n",
			"sub/x.go.bak":     "nested decoy\n",
			"denied/x_hide.js": "export const hidden = 1;\n",
		}
		for rel, body := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
			testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o644))
		}
		testutil.FailErr(t, "mkdir unk_dir.js", os.Mkdir(filepath.Join(dir, "unk_dir.js"), 0o755))
		testutil.FailErr(t, "symlink unk_link.js", os.Symlink(filepath.Join(dir, "link_target.txt"), filepath.Join(dir, "unk_link.js")))
	}
	seed(f.envOn.Dir)
	seed(f.envOff.Dir)
	warmCatalogForEnv(t, f.catOn, f.envOn)
	return f
}

func TestIndexedRgFzfSelectionTypesGlobsDecoysAndUnknownKind(t *testing.T) {
	t.Parallel()
	f := setupRgFzfEquivalenceFixture(t)
	cfgOn, envOn, envOff, catOn, recordPlan := f.cfgOn, f.envOn, f.envOff, f.catOn, f.observed.record

	// 1. Positive types, negative types, decoys, and mixed globs under -uu with no .git and no read filter.
	selectionCases := []struct {
		name       string
		cmd        string
		wantSubstr string
		forbid     []string
	}{
		{
			name:       "positive type -t js under -uu with no git frontier",
			cmd:        `rg --files -uu -t js | fzf -f x`,
			wantSubstr: "x.js",
			forbid:     []string{"x.go", "x.go.bak", "x.txt"},
		},
		{
			name:       "positive type -t go rejects x.go.bak decoy",
			cmd:        `rg --files -uu -t go | fzf -f x`,
			wantSubstr: "x.go",
			forbid:     []string{"x.go.bak", "x.js", "x.txt"},
		},
		{
			name:       "negative type -T go alone",
			cmd:        `rg --files -uu -T go | fzf -f x`,
			wantSubstr: "x.go.bak",
			forbid:     []string{"x.go\n", "sub/x_nested.go"},
		},
		{
			name:       "mixed type and negative glob",
			cmd:        `rg --files -uu -t js -g '!*skip*' | fzf -f x`,
			wantSubstr: "x_keep.js",
			forbid:     []string{"x_skip.js", "x.go", "x.go.bak"},
		},
		{
			name:   "conflicting positive and negative type produces no matches",
			cmd:    `rg --files -uu -t go -T go | fzf -f x`,
			forbid: []string{"x.go", "x.js"},
		},
	}

	for _, tc := range selectionCases {
		t.Run(tc.name, func(t *testing.T) {
			f.observed.take()

			onRaw, err := envOn.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "indexed call "+tc.name, err)
			offRaw, err := envOff.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "generic call "+tc.name, err)

			resOn := decodePipeOutcome(t, onRaw)
			resOff := decodePipeOutcome(t, offRaw)
			if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
				t.Fatalf("parity mismatch for %s:\n  on:  status=%d stdout=%q stderr=%q\n  off: status=%d stdout=%q stderr=%q",
					tc.name, resOn.Status, resOn.Stdout, resOn.Stderr, resOff.Status, resOff.Stdout, resOff.Stderr)
			}
			if tc.wantSubstr != "" && !strings.Contains(resOn.Stdout, tc.wantSubstr) {
				t.Fatalf("expected %q in stdout, got %q", tc.wantSubstr, resOn.Stdout)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(resOn.Stdout, bad) {
					t.Fatalf("forbidden %q appeared in stdout %q", bad, resOn.Stdout)
				}
			}

			gotPlans := f.observed.take()
			if len(gotPlans) == 0 || gotPlans[0].Mode != "indexed_rg_fzf" {
				t.Fatalf("expected indexed_rg_fzf plan to actually run, got %+v", gotPlans)
			}
		})
	}

	// 2. Unknown-kind catalog rows require live regular-file validation:
	//    deleted, replaced-by-dir, and replaced-by-symlink entries cannot reach the sender.
	t.Run("unknown-kind rows validate live for deleted, replaced, and regular entries", func(t *testing.T) {
		dbPath := findTreeDBPath(t, cfgOn)
		markCatalogRowsUnknownKind(
			t,
			dbPath,
			[]string{"unk_live.js", "unk_dir.js", "unk_link.js"},
			[]string{"unk_deleted.js"},
		)

		f.observed.take()

		cmd := `rg --files -uu -t js | fzf -f unk`
		onRaw, err := envOn.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "indexed unknown-kind call", err)
		offRaw, err := envOff.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "generic unknown-kind call", err)

		resOn := decodePipeOutcome(t, onRaw)
		resOff := decodePipeOutcome(t, offRaw)
		if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
			t.Fatalf("unknown-kind parity mismatch:\n  on:  status=%d stdout=%q stderr=%q\n  off: status=%d stdout=%q stderr=%q",
				resOn.Status, resOn.Stdout, resOn.Stderr, resOff.Status, resOff.Stdout, resOff.Stderr)
		}
		if resOn.Stdout != "unk_live.js\n" {
			t.Fatalf("unknown-kind stdout = %q, want %q", resOn.Stdout, "unk_live.js\n")
		}
		gotPlans := f.observed.take()
		if len(gotPlans) == 0 || gotPlans[0].Mode != "indexed_rg_fzf" {
			t.Fatalf("expected indexed_rg_fzf plan on unknown-kind validation, got %+v", gotPlans)
		}
	})

	// 3. Read-scope / permission checks run independently of SQL narrowing.
	t.Run("read scope excludes denied subtree independently of SQL narrowing", func(t *testing.T) {
		toolsMap := map[string]bool{"command": true, "read": true, "grep": true, "find": true, "stat": true, "list_dir": true}
		applyScope := func(env *pipeSemanticsEnv) {
			b := sandbox.NewBoundary(sandbox.Config{
				ProjectRootRequired: true,
				RejectSymlinkEscape: true,
			}, []sandbox.ToolProfile{
				{ID: "fixture", Tools: toolsMap, ReadGlobs: []string{".", "x*", "sub", "sub/**"}},
			})
			env.Runtime.Boundary = b
			env.Boundary = b
		}
		applyScope(envOn)
		applyScope(envOff)

		// Re-compose owners so the updated boundary is bound into search revisions.
		scopedToolsOn := pipeSemanticsOwnerTools(envOn.Fixture)
		scopedToolsOn.catalog = catOn
		scopedToolsOn.searchPlanMode = search.PlanModeForceOn
		scopedToolsOn.onPipelinePlan = recordPlan
		scopedOwnersOn, err := scopedToolsOn.compose(envOn.Recorder)
		testutil.FailErr(t, "recompose scoped envOn", err)
		envOn.Runtime.Owners = scopedOwnersOn

		scopedToolsOff := pipeSemanticsOwnerTools(envOff.Fixture)
		scopedToolsOff.searchPlanMode = search.PlanModeForceOff
		scopedOwnersOff, err := scopedToolsOff.compose(envOff.Recorder)
		testutil.FailErr(t, "recompose scoped envOff", err)
		envOff.Runtime.Owners = scopedOwnersOff

		cmd := `rg --files -uu -t js | fzf -f x`
		onRaw, err := envOn.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "scoped indexed call", err)
		offRaw, err := envOff.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "scoped generic call", err)

		resOn := decodePipeOutcome(t, onRaw)
		resOff := decodePipeOutcome(t, offRaw)
		if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
			t.Fatalf("scoped parity mismatch:\n  on:  status=%d stdout=%q stderr=%q\n  off: status=%d stdout=%q stderr=%q",
				resOn.Status, resOn.Stdout, resOn.Stderr, resOff.Status, resOff.Stdout, resOff.Stderr)
		}
		if strings.Contains(resOn.Stdout, "denied/x_hide.js") {
			t.Fatalf("read-denied file leaked into stdout: %q", resOn.Stdout)
		}
	})
}

func TestIndexedReadtagsFzfAcceptNthOrdinalsAndWarmPruning(t *testing.T) {
	t.Parallel()
	var observed pipelinePlans
	recordPlan := observed.record

	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, recordPlan)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	// Nonmatches BEFORE (Alpha, Beta), BETWEEN (Gamma, MidNoise), and AFTER (Zeta),
	// plus ties and duplicate symbol names (FooSame in a.go and b.go) and mixed case (fooLower).
	seed := func(dir string) {
		var a strings.Builder
		a.WriteString("package p\n\n")
		a.WriteString("func AlphaBefore() {}\n")
		a.WriteString("func BetaBefore() {}\n")
		a.WriteString("func FooAlpha() {}\n")
		a.WriteString("func FooSame() {}\n")
		a.WriteString("func GammaBetween() {}\n")
		a.WriteString("func MidNoise() {}\n")
		a.WriteString("func fooLower() {}\n")
		a.WriteString("func ZetaAfter() {}\n")
		for i := range 20 {
			fmt.Fprintf(&a, "func AaaPad_%02d() {}\n", i)
		}
		testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte(a.String()), 0o644))
		testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(dir, "b.go"), []byte("package p\n\nfunc FooSame() {}\n"), 0o644))
		testutil.FailErr(t, "write accept-nth.opts", os.WriteFile(filepath.Join(dir, "accept-nth.opts"), []byte("--nth=1 --accept-nth='{n}'\n"), 0o644))
		testutil.FailErr(t, "write with-nth.opts", os.WriteFile(filepath.Join(dir, "with-nth.opts"), []byte("--with-nth=1,1\n"), 0o644))
	}
	seed(envOn.Dir)
	seed(envOff.Dir)
	warmCatalogForEnv(t, catOn, envOn)

	// Warm the declaration store so QueryWarmDeclarationsWithSummary is active.
	warmOut, err := envOn.Call(t, t.Context(), `readtags --project-tags -l`)
	testutil.FailErr(t, "warm declarations", err)
	if res := decodePipeOutcome(t, warmOut); res.Status != 0 {
		t.Fatalf("warm declarations failed: %+v", res)
	}

	// 1. Unaffected query without --accept-nth MUST still use warm SQLite prefix preload and prune.
	t.Run("unaffected query still uses warm preload and prunes", func(t *testing.T) {
		observed.take()

		cmd := `readtags --project-tags -l | fzf --nth 1 -f '^Foo'`
		onRaw, err := envOn.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "indexed unaffected call", err)
		offRaw, err := envOff.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "generic unaffected call", err)

		resOn := decodePipeOutcome(t, onRaw)
		resOff := decodePipeOutcome(t, offRaw)
		if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
			t.Fatalf("unaffected parity mismatch:\n  on:  %q\n  off: %q", resOn.Stdout, resOff.Stdout)
		}
		gotPlans := observed.take()
		if len(gotPlans) == 0 || gotPlans[0].Mode != "indexed_readtags_fzf" || gotPlans[0].Reason != "warm_declarations_index_prefix_pushdown" {
			t.Fatalf("expected warm_declarations_index_prefix_pushdown, got %+v", gotPlans)
		}
		if gotPlans[0].CandidateRecords >= gotPlans[0].TotalLogicalRecords {
			t.Fatalf("expected warm preload to prune candidates: %+v", gotPlans[0])
		}
	})

	// 2. --accept-nth '{n}' across argv, env, and option-file sources must preserve exact
	//    0-based stream ordinals, ordering, ties, duplicates, and logical work.
	ordinalCases := []struct {
		name string
		cmd  string
	}{
		{
			name: "argv accept-nth {n} case-sensitive ^Foo",
			cmd:  `readtags --project-tags -l | fzf --nth 1 --accept-nth '{n}' -f '^Foo'`,
		},
		{
			name: "argv accept-nth {n}:{1} case-insensitive ^foo with nonmatches between matches",
			cmd:  `readtags --project-tags -l | fzf --nth 1 --accept-nth '{n}:{1}' -f '^foo'`,
		},
		{
			name: "env FZF_DEFAULT_OPTS accept-nth {n}",
			cmd:  `readtags --project-tags -l | FZF_DEFAULT_OPTS='--nth=1 --accept-nth={n}' fzf -f '^Foo'`,
		},
		{
			name: "option-file FZF_DEFAULT_OPTS_FILE accept-nth {n}",
			cmd:  `readtags --project-tags -l | FZF_DEFAULT_OPTS_FILE=accept-nth.opts fzf -f '^Foo'`,
		},
	}

	for _, tc := range ordinalCases {
		t.Run(tc.name, func(t *testing.T) {
			observed.take()

			onRaw, err := envOn.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "indexed ordinal call "+tc.name, err)
			offRaw, err := envOff.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "generic ordinal call "+tc.name, err)

			resOn := decodePipeOutcome(t, onRaw)
			resOff := decodePipeOutcome(t, offRaw)
			if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
				t.Fatalf("ordinal parity mismatch for %s:\n  on:  status=%d stdout=%q stderr=%q\n  off: status=%d stdout=%q stderr=%q",
					tc.name, resOn.Status, resOn.Stdout, resOn.Stderr, resOff.Status, resOff.Stdout, resOff.Stderr)
			}
			if resOn.Status != 0 || strings.TrimSpace(resOn.Stdout) == "" {
				t.Fatalf("expected non-empty matched ordinals for %s, got status=%d stdout=%q", tc.name, resOn.Status, resOn.Stdout)
			}

			gotPlans := observed.take()
			if len(gotPlans) == 0 || gotPlans[0].Mode != "indexed_readtags_fzf" || gotPlans[0].Reason != "generated_tags_field1_pushdown" {
				t.Fatalf("expected generated_tags_field1_pushdown (declining warm preload), got %+v", gotPlans)
			}
			if gotPlans[0].TotalLogicalRecords < 28 || gotPlans[0].CandidateRecords >= gotPlans[0].TotalLogicalRecords {
				t.Fatalf("expected full logical record count with pruned candidates, got %+v", gotPlans[0])
			}
		})
	}

	// 3. Earlier --with-nth safeguard remains intact (declines all raw pruning).
	t.Run("with-nth still declines all raw pruning", func(t *testing.T) {
		observed.take()

		cmd := `readtags --project-tags -l | FZF_DEFAULT_OPTS_FILE=with-nth.opts fzf -f '^Foo'`
		onRaw, err := envOn.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "indexed with-nth call", err)
		offRaw, err := envOff.Call(t, t.Context(), cmd)
		testutil.FailErr(t, "generic with-nth call", err)

		resOn := decodePipeOutcome(t, onRaw)
		resOff := decodePipeOutcome(t, offRaw)
		if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
			t.Fatalf("with-nth parity mismatch:\n  on:  %q\n  off: %q", resOn.Stdout, resOff.Stdout)
		}
		gotPlans := observed.take()
		for _, p := range gotPlans {
			if p.Mode != "generic" {
				t.Fatalf("expected --with-nth to decline all raw pruning, got %+v", gotPlans)
			}
		}
	})
}

type ssotParityCase struct {
	name           string
	cmd            string
	wantHit        string
	wantPlanMode   string
	wantCandidates int64
	expectPruned   bool
}

type ssotParityFixture struct {
	envOn    *pipeSemanticsEnv
	envOff   *pipeSemanticsEnv
	observed pipelinePlans
}

func newSSOTParityFixture(t *testing.T) *ssotParityFixture {
	t.Helper()
	fx := &ssotParityFixture{}
	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, fx.observed.record)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)
	fx.envOn = envOn
	fx.envOff = envOff

	var decls strings.Builder
	decls.WriteString("package p\n\n")
	decls.WriteString("func ab() {}\n")
	decls.WriteString("func a_b_c() {}\n")
	decls.WriteString("func xx_abc_yy() {}\n")
	decls.WriteString("func AlphaTarget() {}\n")
	decls.WriteString("func alphaLower() {}\n")
	decls.WriteString("func Gamma_FOO() {}\n")
	decls.WriteString("func gamma_foo() {}\n")
	decls.WriteString("func zed_only() {}\n")
	for i := range 60 {
		fmt.Fprintf(&decls, "func noiseDecl_%03d() {}\n", i)
	}

	for _, dir := range []string{envOn.Dir, envOff.Dir} {
		testutil.FailErr(t, "write decls.go", os.WriteFile(filepath.Join(dir, "decls.go"), []byte(decls.String()), 0o644))
		testutil.FailErr(t, "write space file", os.WriteFile(filepath.Join(dir, "alpha beta.go"), []byte("package p\n"), 0o644))
		testutil.FailErr(t, "write zxq file", os.WriteFile(filepath.Join(dir, "zxq.go"), []byte("package p\n"), 0o644))
		testutil.FailErr(t, "write fzf opts file exact", os.WriteFile(filepath.Join(dir, "fzf-exact.opts"), []byte("--exact --nth=1\n"), 0o644))
		testutil.FailErr(t, "write fzf opts file prefix", os.WriteFile(filepath.Join(dir, "fzf-nth1.opts"), []byte("--nth=1\n"), 0o644))
		testutil.FailErr(t, "write fzf opts file with-nth", os.WriteFile(filepath.Join(dir, "fzf-withnth.opts"), []byte("--with-nth=1,1\n"), 0o644))
		for i := range 50 {
			name := fmt.Sprintf("pad_%03d.go", i)
			testutil.FailErr(t, "write pad file", os.WriteFile(filepath.Join(dir, name), []byte("package p\n"), 0o644))
		}
	}
	warmCatalogForEnv(t, catOn, envOn)
	return fx
}

func (fx *ssotParityFixture) runCases(t *testing.T, cases []ssotParityCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx.observed.take()

			outOn, err := fx.envOn.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "call negotiated", err)
			resOn := decodePipeOutcome(t, outOn)

			outOff, err := fx.envOff.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "call forced-generic", err)
			resOff := decodePipeOutcome(t, outOff)

			if resOn.Refusal != nil || resOff.Refusal != nil {
				t.Fatalf("unexpected refusal: on=%+v off=%+v", resOn.Refusal, resOff.Refusal)
			}
			if resOn.NativeGaps != 0 || resOff.NativeGaps != 0 {
				t.Fatalf("unexpected native gaps: on=%d off=%d", resOn.NativeGaps, resOff.NativeGaps)
			}
			if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout {
				t.Fatalf("negotiated vs forced-generic mismatch:\nstatus: on=%d off=%d\nstdout on:  %q\nstdout off: %q",
					resOn.Status, resOff.Status, resOn.Stdout, resOff.Stdout)
			}
			if tc.wantHit != "" && !strings.Contains(resOn.Stdout, tc.wantHit) {
				t.Fatalf("expected %q in stdout, got %q", tc.wantHit, resOn.Stdout)
			}

			gotPlans := fx.observed.take()
			assertSSOTPlanPruning(t, tc, gotPlans)
		})
	}
}

func assertSSOTPlanPruning(t *testing.T, tc ssotParityCase, gotPlans []commandprogram.TypedPipePlan) {
	t.Helper()
	if tc.wantPlanMode == "" {
		return
	}
	var matchedPlan *commandprogram.TypedPipePlan
	for i := range gotPlans {
		if gotPlans[i].Mode == tc.wantPlanMode {
			matchedPlan = &gotPlans[i]
			break
		}
	}
	if matchedPlan == nil {
		t.Fatalf("expected plan mode %q, got %+v", tc.wantPlanMode, gotPlans)
	}
	if tc.wantCandidates > 0 && matchedPlan.CandidateRecords != tc.wantCandidates {
		t.Fatalf("expected %d candidate records after pruning, got %+v", tc.wantCandidates, *matchedPlan)
	}
	if tc.expectPruned {
		if matchedPlan.TotalLogicalRecords <= 50 {
			t.Fatalf("expected >50 logical records in fixture, got %+v", *matchedPlan)
		}
		if matchedPlan.CandidateRecords >= matchedPlan.TotalLogicalRecords || matchedPlan.MaterializedBytes >= matchedPlan.LogicalBytes {
			t.Fatalf("expected deterministic pruning (candidates < total and materialized < logical), got %+v", *matchedPlan)
		}
	}
}

func TestIndexedPipelineSSOTCanonicalModeAndQueryParity(t *testing.T) {
	t.Parallel()
	fx := newSSOTParityFixture(t)
	fx.runCases(t, []ssotParityCase{
		{
			name:           "exact mode with quote flips to fuzzy and preserves a_b_c",
			cmd:            `readtags --project-tags -l -e -n | fzf --exact --nth=1 -f "'abc"`,
			wantHit:        "a_b_c\t",
			wantPlanMode:   "indexed_readtags_fzf",
			wantCandidates: 2,
			expectPruned:   true,
		},
		{
			name:           "exact mode unquoted prunes non-contiguous a_b_c and matches xx_abc_yy",
			cmd:            `readtags --project-tags -l -e -n | fzf --exact --nth=1 -f "abc"`,
			wantHit:        "xx_abc_yy\t",
			wantPlanMode:   "indexed_readtags_fzf",
			wantCandidates: 1,
			expectPruned:   true,
		},
		{
			name:           "fuzzy default with quote requires exact substring",
			cmd:            `readtags --project-tags -l -e -n | fzf --nth=1 -f "'abc"`,
			wantHit:        "xx_abc_yy\t",
			wantPlanMode:   "indexed_readtags_fzf",
			wantCandidates: 1,
			expectPruned:   true,
		},
		{
			name:    "no-extended exact treats quote literally via FZF_DEFAULT_OPTS",
			cmd:     `set -o pipefail; readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS='--no-extended --exact --nth=1' fzf -f "'abc"`,
			wantHit: "",
		},
		{
			name:         "escaped whitespace matches space filename in rg files",
			cmd:          `rg --files | fzf -f 'alpha\ beta'`,
			wantHit:      "alpha beta.go",
			wantPlanMode: "indexed_rg_fzf",
			expectPruned: true,
		},
		{
			name:    "escaped trailing whitespace in field1 leaves record for matcher",
			cmd:     `readtags --project-tags -l -e -n | fzf --nth=1 -f 'a_b_c\ '`,
			wantHit: "",
		},
		{
			name:    "negation only matches forced generic",
			cmd:     `readtags --project-tags -l -e -n | fzf --nth=1 -f '!noiseDecl'`,
			wantHit: "a_b_c\t",
		},
		{
			name:         "positive term with negation prunes and matches",
			cmd:          `readtags --project-tags -l -e -n | fzf --nth=1 -f '^alpha !Lower'`,
			wantHit:      "AlphaTarget\t",
			wantPlanMode: "indexed_readtags_fzf",
			expectPruned: true,
		},
		{
			name:    "OR query preserves both branches",
			cmd:     `readtags --project-tags -l -e -n | fzf --nth=1 -f '^a_b_c | ^zed_only'`,
			wantHit: "zed_only\t",
		},
		{
			name:         "ignore case matches upper and lower",
			cmd:          `readtags --project-tags -l -e -n | fzf -i --nth=1 -f '^ALPHA'`,
			wantHit:      "alphaLower\t",
			wantPlanMode: "indexed_readtags_fzf",
			expectPruned: true,
		},
		{
			name:         "case sensitive excludes wrong case",
			cmd:          `readtags --project-tags -l -e -n | fzf +i --nth=1 -f '^alpha'`,
			wantHit:      "alphaLower\t",
			wantPlanMode: "indexed_readtags_fzf",
			expectPruned: true,
		},
		{
			name:         "mixed smart case per term preserves Gamma_FOO",
			cmd:          `readtags --project-tags -l -e -n | fzf --nth=1 -f '^gamma FOO'`,
			wantHit:      "Gamma_FOO\t",
			wantPlanMode: "indexed_readtags_fzf",
			expectPruned: true,
		},
	})
}

func TestIndexedPipelineSSOTOptionSourceParity(t *testing.T) {
	t.Parallel()
	fx := newSSOTParityFixture(t)
	fx.runCases(t, []ssotParityCase{
		{
			name:         "FZF_DEFAULT_OPTS supplies --exact --nth=1 and preserves a_b_c",
			cmd:          `FZF_DEFAULT_OPTS='--exact --nth=1' readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS='--exact --nth=1' fzf -f "'abc"`,
			wantHit:      "a_b_c\t",
			wantPlanMode: "indexed_readtags_fzf",
			expectPruned: true,
		},
		{
			name:    "FZF_DEFAULT_OPTS non-tab delimiter disables tab-field1 narrowing",
			cmd:     `readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS='--nth=1 --delimiter=:' fzf -f 'decls.go'`,
			wantHit: "decls.go",
		},
		{
			name:         "FZF_DEFAULT_OPTS_FILE supplies --exact --nth=1 and preserves a_b_c",
			cmd:          `readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS_FILE=fzf-exact.opts fzf -f "'abc"`,
			wantHit:      "a_b_c\t",
			wantPlanMode: "indexed_readtags_fzf",
			expectPruned: true,
		},
		{
			name:           "FZF_DEFAULT_OPTS_FILE supplies --nth=1 for prefix pushdown",
			cmd:            `readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS_FILE=fzf-nth1.opts fzf -f '^AlphaTarget'`,
			wantHit:        "AlphaTarget\t",
			wantPlanMode:   "indexed_readtags_fzf",
			wantCandidates: 1,
			expectPruned:   true,
		},
	})
}

func TestIndexedPipelineSSOTWithNthTransformParity(t *testing.T) {
	t.Parallel()
	fx := newSSOTParityFixture(t)
	fx.runCases(t, []ssotParityCase{
		{
			name:    "readtags with-nth=1,1 doubles field1 without raw pruning loss",
			cmd:     `readtags --project-tags -l -e -n | fzf --with-nth=1,1 -f 'abab'`,
			wantHit: "ab\t",
		},
		{
			name:    "rg files with-nth=1,1 doubles filename without raw pruning loss",
			cmd:     `rg --files | fzf --with-nth=1,1 -f 'zxqzxq'`,
			wantHit: "zxq.go",
		},
		{
			name:    "readtags with-nth template synthesizes literal text without raw pruning loss",
			cmd:     `readtags --project-tags -l -e -n | fzf --with-nth='TAG:{1}' -f 'TAG:ab'`,
			wantHit: "ab\t",
		},
		{
			name:    "FZF_DEFAULT_OPTS supplies --with-nth=1,1 without raw pruning loss",
			cmd:     `readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS='--with-nth=1,1' fzf -f 'abab'`,
			wantHit: "ab\t",
		},
		{
			name:    "FZF_DEFAULT_OPTS_FILE supplies --with-nth=1,1 without raw pruning loss",
			cmd:     `readtags --project-tags -l -e -n | FZF_DEFAULT_OPTS_FILE=fzf-withnth.opts fzf -f 'abab'`,
			wantHit: "ab\t",
		},
	})
}

func TestReadtagsFzfPartialFileMatchesWithFastPathOnAndOff(t *testing.T) {
	t.Parallel()
	var observed pipelinePlans
	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, observed.record)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	seed := func(dir string) {
		testutil.FailErr(t, "write good.go", os.WriteFile(filepath.Join(dir, "good.go"), []byte("package p\n\nfunc GoodClean() {}\n"), 0o600))
		testutil.FailErr(t, "write broken.go", os.WriteFile(filepath.Join(dir, "broken.go"), []byte("package p\n\nfunc GoodPartial() {}\nfunc (\n"), 0o600))
	}
	seed(envOn.Dir)
	seed(envOff.Dir)
	warmCatalogForEnv(t, catOn, envOn)

	// Warm the declaration store so QueryWarmDeclarationsWithSummary is active.
	_, err := envOn.Call(t, t.Context(), `readtags --project-tags -l`)
	testutil.FailErr(t, "warm declarations", err)

	cmd := `readtags --project-tags -l | fzf --nth 1 -f '^Good'`
	onRaw, err := envOn.Call(t, t.Context(), cmd)
	testutil.FailErr(t, "fast-path on call", err)
	offRaw, err := envOff.Call(t, t.Context(), cmd)
	testutil.FailErr(t, "fast-path off call", err)

	resOn := decodePipeOutcome(t, onRaw)
	resOff := decodePipeOutcome(t, offRaw)
	if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
		t.Fatalf("partial-file parity mismatch:\n  on:  status=%d stdout=%q stderr=%q\n  off: status=%d stdout=%q stderr=%q",
			resOn.Status, resOn.Stdout, resOn.Stderr, resOff.Status, resOff.Stdout, resOff.Stderr)
	}
	if !strings.Contains(resOn.Stderr, "broken.go") {
		t.Fatalf("expected stderr to report partial file broken.go, got %q", resOn.Stderr)
	}
	if len(resOn.NonzeroExecutions) != len(resOff.NonzeroExecutions) {
		t.Fatalf("readtags nonzero execution count mismatch: on=%d off=%d", len(resOn.NonzeroExecutions), len(resOff.NonzeroExecutions))
	}
	for i := range resOn.NonzeroExecutions {
		if resOn.NonzeroExecutions[i].StatusCode == nil || resOff.NonzeroExecutions[i].StatusCode == nil ||
			*resOn.NonzeroExecutions[i].StatusCode != *resOff.NonzeroExecutions[i].StatusCode {
			t.Fatalf("readtags execution[%d] status mismatch: on=%v off=%v",
				i, resOn.NonzeroExecutions[i].StatusCode, resOff.NonzeroExecutions[i].StatusCode)
		}
	}
}
