//go:build darwin || linux

package toolhost

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/search"
)

type ssotParityCase struct {
	name           string
	cmd            string
	wantHit        string
	wantPlanMode   string
	wantCandidates int64
	expectPruned   bool
}

type ssotParityFixture struct {
	envOn   *pipeSemanticsEnv
	envOff  *pipeSemanticsEnv
	plansMu sync.Mutex
	plans   []commandprogram.TypedPipePlan
}

func newSSOTParityFixture(t *testing.T) *ssotParityFixture {
	t.Helper()
	fx := &ssotParityFixture{}
	recordPlan := func(p commandprogram.TypedPipePlan) {
		fx.plansMu.Lock()
		fx.plans = append(fx.plans, p)
		fx.plansMu.Unlock()
	}

	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, recordPlan)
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
			fx.plansMu.Lock()
			fx.plans = nil
			fx.plansMu.Unlock()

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

			fx.plansMu.Lock()
			gotPlans := append([]commandprogram.TypedPipePlan(nil), fx.plans...)
			fx.plansMu.Unlock()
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
