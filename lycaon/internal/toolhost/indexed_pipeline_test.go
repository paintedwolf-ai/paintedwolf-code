//go:build darwin || linux

package toolhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/search"
)

func newIndexedPipelineEnv(t *testing.T, mode search.PlanMode, streamBytes int64, onPlan func(commandprogram.TypedPipePlan)) (*pipeSemanticsEnv, *sourcecatalog.Catalog) {
	t.Helper()
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	env := newPipeSemanticsEnv(t)
	cat := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", cat.Drain(context.Background())) })

	ownerTools := pipeSemanticsOwnerTools(env.Fixture)
	ownerTools.catalog = cat
	ownerTools.searchPlanMode = mode
	ownerTools.searchStreamBytes = streamBytes
	ownerTools.onPipelinePlan = onPlan
	owners, err := ownerTools.compose(env.Recorder)
	testutil.FailErr(t, "compose indexed pipeline owners", err)
	env.Runtime.Owners = owners
	return env, cat
}

// warmCatalogForEnv indexes env's files, which must all be written by now. The
// watch carries no platform events, so a late report of that writing cannot
// take the index out of use before the plan is chosen.
func warmCatalogForEnv(t *testing.T, cat *sourcecatalog.Catalog, env *pipeSemanticsEnv) {
	t.Helper()
	repochangetest.Acquire(t)
	repochangetest.ControlStream(t, env.Dir, repochange.SettleQuiet)
	repochangetest.Watch(t, env.Dir)
	root := sourcecatalog.Root{ID: "r1", Path: env.Dir}
	testutil.WaitFor(t, "warm catalog index ready and complete", func() bool {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), testdbseed.DefaultProjectID, root, 2*time.Second)
		testutil.FailErr(t, "open warm catalog index", err)
		if reader != nil {
			testutil.FailErr(t, "close warm catalog reader", reader.Close())
		}
		return status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing
	})
}

func TestIndexedRgFzfPipelineParityAndPlanSelection(t *testing.T) {
	var plansMu sync.Mutex
	var plans []commandprogram.TypedPipePlan
	recordPlan := func(p commandprogram.TypedPipePlan) {
		plansMu.Lock()
		plans = append(plans, p)
		plansMu.Unlock()
	}

	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, recordPlan)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	// Populate identical trees in both fixtures (including noise files + crossbar targets + .env).
	seedTree := func(dir string) {
		for i := range 80 {
			sub := filepath.Join(dir, fmt.Sprintf("pkg%02d", i%8))
			testutil.FailErr(t, "mkdir pkg", os.MkdirAll(sub, 0o755))
			name := fmt.Sprintf("file_%03d.go", i)
			switch i {
			case 17:
				name = "crossbar_alpha.go"
			case 63:
				name = "crossbar_zeta.go"
			}
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(sub, name), []byte("package p\n"), 0o644))
		}
		testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1\n"), 0o600))
	}
	seedTree(envOn.Dir)
	seedTree(envOff.Dir)
	warmCatalogForEnv(t, catOn, envOn)

	cases := []struct {
		name     string
		cmd      string
		wantMode string
		wantHit  string
	}{
		{
			name:     "warm LF fragment selects indexed_rg_fzf",
			cmd:      `rg --files | fzf -f 'crsbr'`,
			wantMode: "indexed_rg_fzf",
			wantHit:  "crossbar_alpha.go",
		},
		{
			name:     "warm NUL variant selects indexed_rg_fzf",
			cmd:      `rg --files -0 | fzf --read0 -f 'crsbr'`,
			wantMode: "indexed_rg_fzf",
			wantHit:  "crossbar_alpha.go",
		},
		{
			name:     "early close via head preserves parity",
			cmd:      `rg --files | fzf -f 'pkg' | head -n 1`,
			wantMode: "indexed_rg_fzf",
			wantHit:  "pkg",
		},
		{
			name:     "fzf miss returns status 1 with pipefail",
			cmd:      `set -o pipefail; rg --files | fzf -f 'zzzz_never_matches'`,
			wantMode: "indexed_rg_fzf",
		},
		{
			name:     "redirect at producer keeps generic execution",
			cmd:      `rg --files 2>/dev/null | fzf -f 'crsbr'`,
			wantMode: "",
			wantHit:  "crossbar_alpha.go",
		},
		{
			name:     "tee observer keeps generic execution",
			cmd:      `rg --files | tee /dev/null | fzf -f 'crsbr'`,
			wantMode: "",
			wantHit:  "crossbar_alpha.go",
		},
		{
			name:     "arbitrary NUL stream with xargs -0",
			cmd:      `printf 'a/crsbr.go\0b/other.go\0' | fzf --read0 --print0 -f 'crsbr' | xargs -0 printf '%s\n'`,
			wantMode: "",
			wantHit:  "a/crsbr.go",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plansMu.Lock()
			plans = nil
			plansMu.Unlock()

			outOn, err := envOn.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "call indexed", err)
			resOn := decodePipeOutcome(t, outOn)

			outOff, err := envOff.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "call generic", err)
			resOff := decodePipeOutcome(t, outOff)

			if resOn.Refusal != nil || resOff.Refusal != nil {
				t.Fatalf("unexpected refusal: on=%+v off=%+v", resOn.Refusal, resOff.Refusal)
			}
			if resOn.NativeGaps != 0 || resOff.NativeGaps != 0 {
				t.Fatalf("unexpected native gaps: on=%d off=%d", resOn.NativeGaps, resOff.NativeGaps)
			}
			if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout {
				t.Fatalf("indexed vs generic mismatch:\nstatus: on=%d off=%d\nstdout on:  %q\nstdout off: %q", resOn.Status, resOff.Status, resOn.Stdout, resOff.Stdout)
			}
			if strings.Contains(resOn.Stdout, ".env") {
				t.Fatalf("credential file .env leaked into output: %q", resOn.Stdout)
			}
			if tc.wantHit != "" && !strings.Contains(resOn.Stdout, tc.wantHit) {
				t.Fatalf("expected %q in stdout, got %q", tc.wantHit, resOn.Stdout)
			}

			plansMu.Lock()
			gotPlans := append([]commandprogram.TypedPipePlan(nil), plans...)
			plansMu.Unlock()
			if tc.wantMode != "" {
				found := false
				for _, p := range gotPlans {
					if p.Mode == tc.wantMode {
						found = true
						if p.LogicalBytes <= 0 || p.TotalLogicalRecords < 80 {
							t.Fatalf("expected full logical accounting in plan, got %+v", p)
						}
						if tc.wantHit == "crossbar_alpha.go" && p.MaterializedBytes >= p.LogicalBytes {
							t.Fatalf("expected selective materialized bytes < logical bytes, got %+v", p)
						}
					}
				}
				if !found {
					t.Fatalf("expected plan mode %q, got %+v", tc.wantMode, gotPlans)
				}
			}
		})
	}
}

func TestIndexedRgFzfLFFilenameFallbackAndNULFastPath(t *testing.T) {
	var plansMu sync.Mutex
	var plans []commandprogram.TypedPipePlan
	recordPlan := func(p commandprogram.TypedPipePlan) {
		plansMu.Lock()
		plans = append(plans, p)
		plansMu.Unlock()
	}

	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, recordPlan)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	for _, dir := range []string{envOn.Dir, envOff.Dir} {
		testutil.FailErr(t, "write normal", os.WriteFile(filepath.Join(dir, "normal.go"), []byte("package p\n"), 0o644))
		testutil.FailErr(t, "write lf name", os.WriteFile(filepath.Join(dir, "line\nbreak.txt"), []byte("lf\n"), 0o644))
	}
	warmCatalogForEnv(t, catOn, envOn)

	// LF mode must decline indexed pushdown and match generic LF record splitting.
	outOn, err := envOn.Call(t, t.Context(), `rg --files | fzf -f 'break'`)
	testutil.FailErr(t, "lf mode indexed", err)
	outOff, err := envOff.Call(t, t.Context(), `rg --files | fzf -f 'break'`)
	testutil.FailErr(t, "lf mode generic", err)
	resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
	if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout {
		t.Fatalf("LF filename parity mismatch: on=(%d %q) off=(%d %q)", resOn.Status, resOn.Stdout, resOff.Status, resOff.Stdout)
	}
	plansMu.Lock()
	declinedLF := false
	for _, p := range plans {
		if p.Mode == "generic" && p.Reason == "lf_filename_in_lf_mode" {
			declinedLF = true
		}
	}
	plans = nil
	plansMu.Unlock()
	if !declinedLF {
		t.Fatal("expected LF filename in LF mode to decline to generic with lf_filename_in_lf_mode")
	}

	// NUL mode admits the complete LF-containing filename via indexed_rg_fzf.
	outOn, err = envOn.Call(t, t.Context(), `rg --files -0 | fzf --read0 --print0 -f 'break'`)
	testutil.FailErr(t, "nul mode indexed", err)
	outOff, err = envOff.Call(t, t.Context(), `rg --files -0 | fzf --read0 --print0 -f 'break'`)
	testutil.FailErr(t, "nul mode generic", err)
	resOn, resOff = decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
	if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || !strings.Contains(resOn.Stdout, "line\nbreak.txt\x00") {
		t.Fatalf("NUL filename parity mismatch: on=(%d %q) off=(%d %q)", resOn.Status, resOn.Stdout, resOff.Status, resOff.Stdout)
	}
	plansMu.Lock()
	usedNUL := false
	for _, p := range plans {
		if p.Mode == "indexed_rg_fzf" {
			usedNUL = true
		}
	}
	plansMu.Unlock()
	if !usedNUL {
		t.Fatal("expected NUL variant with LF filename to select indexed_rg_fzf")
	}
}

func TestIndexedReadtagsFzfFieldPushdownAndParity(t *testing.T) {
	var plansMu sync.Mutex
	var plans []commandprogram.TypedPipePlan
	recordPlan := func(p commandprogram.TypedPipePlan) {
		plansMu.Lock()
		plans = append(plans, p)
		plansMu.Unlock()
	}

	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, recordPlan)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	seedCode := func(dir string) {
		testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
		var b strings.Builder
		b.WriteString("package src\n\n")
		for i := range 30 {
			fmt.Fprintf(&b, "func OtherDecl%02d() int { return %d }\n", i, i)
		}
		b.WriteString("func SearchSourcePrimary() int { return 1 }\n")
		b.WriteString("func SearchSourceSecondary() int { return 2 }\n")
		testutil.FailErr(t, "write symbols.go", os.WriteFile(filepath.Join(dir, "src", "symbols.go"), []byte(b.String()), 0o644))
	}
	seedCode(envOn.Dir)
	seedCode(envOff.Dir)
	warmCatalogForEnv(t, catOn, envOn)

	cmd := `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSource'`
	outOn, err := envOn.Call(t, t.Context(), cmd)
	testutil.FailErr(t, "readtags|fzf indexed", err)
	outOff, err := envOff.Call(t, t.Context(), cmd)
	testutil.FailErr(t, "readtags|fzf generic", err)

	resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
	if resOn.Status != 0 || resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout {
		t.Fatalf("readtags|fzf parity mismatch:\non=(%d %q)\noff=(%d %q)", resOn.Status, resOn.Stdout, resOff.Status, resOff.Stdout)
	}
	if !strings.Contains(resOn.Stdout, "SearchSourcePrimary\t") || !strings.Contains(resOn.Stdout, "SearchSourceSecondary\t") {
		t.Fatalf("expected both SearchSource declarations, got %q", resOn.Stdout)
	}

	plansMu.Lock()
	defer plansMu.Unlock()
	matchedField1 := false
	for _, p := range plans {
		if p.Mode == "indexed_readtags_fzf" && p.Reason == "generated_tags_field1_pushdown" {
			matchedField1 = true
			if p.CandidateRecords != 2 || p.TotalLogicalRecords < 32 || p.MaterializedBytes >= p.LogicalBytes {
				t.Fatalf("unexpected field-1 pushdown plan metrics: %+v", p)
			}
		}
	}
	if !matchedField1 {
		t.Fatalf("expected indexed_readtags_fzf with generated_tags_field1_pushdown, got %+v", plans)
	}
}

func TestIndexedPipelineNoFalseNegativesUnicodeSmartCaseAndCustomDelimiter(t *testing.T) {
	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, nil)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	for _, dir := range []string{envOn.Dir, envOff.Dir} {
		testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
		testutil.FailErr(t, "write cafe", os.WriteFile(filepath.Join(dir, "café.go"), []byte("package p\n"), 0o644))
		testutil.FailErr(t, "write A_FOO", os.WriteFile(filepath.Join(dir, "A_FOO.go"), []byte("package p\n"), 0o644))
		testutil.FailErr(t, "write src/app.go", os.WriteFile(filepath.Join(dir, "src", "app.go"), []byte("package src\n\nfunc Tag() int { return 1 }\n"), 0o644))
	}
	warmCatalogForEnv(t, catOn, envOn)

	for _, tc := range []struct {
		name    string
		cmd     string
		wantHit string
	}{
		{
			name:    "non-ASCII candidate café.go matches ASCII query cafe",
			cmd:     `rg --files | fzf -f 'cafe'`,
			wantHit: "café.go",
		},
		{
			name:    "per-term smart case matches A_FOO with 'A foo'",
			cmd:     `rg --files | fzf -f 'A foo'`,
			wantHit: "A_FOO.go",
		},
		{
			name:    "custom delimiter -d ':' -n 1 spans path in readtags|fzf",
			cmd:     `readtags --project-tags -l -e -n | fzf -d ':' -n 1 -f 'app'`,
			wantHit: "src/app.go",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outOn, err := envOn.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "indexed call", err)
			outOff, err := envOff.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, "generic call", err)
			resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
			if resOn.Status != 0 || resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout {
				t.Fatalf("parity mismatch for %s:\non=(%d %q)\noff=(%d %q)", tc.name, resOn.Status, resOn.Stdout, resOff.Status, resOff.Stdout)
			}
			if !strings.Contains(resOn.Stdout, tc.wantHit) {
				t.Fatalf("missing expected match %q in %q", tc.wantHit, resOn.Stdout)
			}
		})
	}
}

func TestIndexedPipelineForcedQuotaCrossingEquivalenceA14(t *testing.T) {
	// Force a low stream_throughput_bytes budget that is crossed ONLY by
	// discarded producer records (while matched records are tiny), and verify
	// both optimized pipeline shapes settle identically to generic execution.
	for _, shape := range []struct {
		name string
		cmd  string
	}{
		{name: "rg_fzf", cmd: `rg --files | fzf -f 'crsbr'`},
		{name: "readtags_fzf", cmd: `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSource'`},
	} {
		t.Run(shape.name, func(t *testing.T) {
			envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 512, nil)
			envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 512, nil)

			for _, dir := range []string{envOn.Dir, envOff.Dir} {
				testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
				var b strings.Builder
				b.WriteString("package src\n\n")
				for i := range 60 {
					fname := fmt.Sprintf("discarded_long_filename_padding_%03d.go", i)
					testutil.FailErr(t, "write noise", os.WriteFile(filepath.Join(dir, "src", fname), []byte("package src\n"), 0o644))
					fmt.Fprintf(&b, "func DiscardedLongDeclarationNamePadding%03d() int { return %d }\n", i, i)
				}
				b.WriteString("func SearchSourceHit() int { return 1 }\n")
				testutil.FailErr(t, "write crsbr.go", os.WriteFile(filepath.Join(dir, "src", "crsbr.go"), []byte(b.String()), 0o644))
			}
			warmCatalogForEnv(t, catOn, envOn)

			outOn, errOn := envOn.Call(t, context.Background(), shape.cmd)
			outOff, errOff := envOff.Call(t, context.Background(), shape.cmd)

			if (errOn == nil) != (errOff == nil) {
				t.Fatalf("quota crossing error mismatch: on=%v off=%v", errOn, errOff)
			}
			resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
			if resOn.Status != resOff.Status {
				t.Fatalf("quota crossing status mismatch: on=%d off=%d", resOn.Status, resOff.Status)
			}
			if (resOn.Refusal == nil) != (resOff.Refusal == nil) {
				t.Fatalf("quota crossing refusal presence mismatch: on=%+v off=%+v", resOn.Refusal, resOff.Refusal)
			}
			if resOn.Refusal != nil && resOn.Refusal.Code != resOff.Refusal.Code {
				t.Fatalf("quota crossing refusal code mismatch: on=%s off=%s", resOn.Refusal.Code, resOff.Refusal.Code)
			}
		})
	}
}

func TestIndexedPipelineAutoModeSelection(t *testing.T) {
	var plansMu sync.Mutex
	var plans []commandprogram.TypedPipePlan
	recordPlan := func(p commandprogram.TypedPipePlan) {
		plansMu.Lock()
		plans = append(plans, p)
		plansMu.Unlock()
	}

	env, cat := newIndexedPipelineEnv(t, search.PlanModeAuto, 0, recordPlan)
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(env.Dir, "pkg"), 0o755))
	for i := range 10 {
		noise := filepath.Join(env.Dir, "pkg", fmt.Sprintf("noise_%02d.go", i))
		testutil.FailErr(t, "write noise", os.WriteFile(noise, []byte(fmt.Sprintf("package pkg\n\nfunc NoiseDecl%02d() int { return %d }\n", i, i)), 0o644))
	}
	testutil.FailErr(t, "write target", os.WriteFile(filepath.Join(env.Dir, "pkg", "crossbar_auto.go"), []byte("package pkg\n\nfunc SearchSourceAuto() int { return 1 }\n"), 0o644))
	warmCatalogForEnv(t, cat, env)

	for _, tc := range []struct {
		name     string
		cmd      string
		wantMode string
	}{
		{name: "rg_fzf_auto", cmd: `rg --files | fzf -f 'crsbr'`, wantMode: "indexed_rg_fzf"},
		{name: "readtags_fzf_auto", cmd: `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSource'`, wantMode: "indexed_readtags_fzf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plansMu.Lock()
			plans = nil
			plansMu.Unlock()
			out, err := env.Call(t, context.Background(), tc.cmd)
			testutil.FailErr(t, "run auto-mode pipeline", err)
			res := decodePipeOutcome(t, out)
			if res.Status != 0 {
				t.Fatalf("status=%d stderr=%q", res.Status, res.Stderr)
			}
			plansMu.Lock()
			gotPlans := append([]commandprogram.TypedPipePlan(nil), plans...)
			plansMu.Unlock()
			found := false
			for _, p := range gotPlans {
				if p.Mode == tc.wantMode && p.MaterializedBytes < p.LogicalBytes {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected %s with MaterializedBytes < LogicalBytes under PlanModeAuto, got %+v", tc.wantMode, gotPlans)
			}
		})
	}
}

func TestIndexedPipelineMixedSmartCaseOrientationsAndOverrides(t *testing.T) {
	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, nil)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	src := "package p\n\nfunc AFOO() int { return 1 }\nfunc aFOO() int { return 2 }\nfunc A_foo() int { return 3 }\nfunc a_foo() int { return 4 }\nfunc A_FOO() int { return 5 }\n"
	for _, dir := range []string{envOn.Dir, envOff.Dir} {
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
		testutil.FailErr(t, "write smartcase.go", os.WriteFile(filepath.Join(dir, "pkg", "smartcase.go"), []byte(src), 0o644))
	}
	warmCatalogForEnv(t, catOn, envOn)

	for _, tc := range []struct {
		name    string
		cmd     string
		wantHit string
	}{
		{name: "lower_prefix_upper_subseq", cmd: `readtags --project-tags -l -e -n | fzf -n 1 -f '^a FOO'`, wantHit: "AFOO"},
		{name: "upper_prefix_lower_subseq", cmd: `readtags --project-tags -l -e -n | fzf -n 1 -f '^A foo'`, wantHit: "A_foo"},
		{name: "explicit_ignore_case", cmd: `readtags --project-tags -l -e -n | fzf -n 1 -i -f '^a FOO'`, wantHit: "a_foo"},
		{name: "explicit_respect_case", cmd: `readtags --project-tags -l -e -n | fzf -n 1 +i -f '^a FOO'`, wantHit: "aFOO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outOn, errOn := envOn.Call(t, context.Background(), tc.cmd)
			outOff, errOff := envOff.Call(t, context.Background(), tc.cmd)
			testutil.FailErr(t, "on", errOn)
			testutil.FailErr(t, "off", errOff)
			resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
			if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout || resOn.Stderr != resOff.Stderr {
				t.Fatalf("parity mismatch:\nON:  status=%d stdout=%q stderr=%q\nOFF: status=%d stdout=%q stderr=%q",
					resOn.Status, resOn.Stdout, resOn.Stderr, resOff.Status, resOff.Stdout, resOff.Stderr)
			}
			if !strings.Contains(resOn.Stdout, tc.wantHit) {
				t.Fatalf("missing %q in %q", tc.wantHit, resOn.Stdout)
			}
		})
	}
}

func TestIndexedReadtagsPreloadLateInvalidationCrossingLimit(t *testing.T) {
	// Deterministically invalidate a non-candidate file right before preload
	// Accept so the updated logical stream crosses stream_throughput_bytes,
	// verifying pre-Accept revalidation declines before charging and falls back
	// to reproduce the exact quota crossing.
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	env := newPipeSemanticsEnv(t)
	cat := sourcecatalog.New()

	var plansMu sync.Mutex
	var plans []commandprogram.TypedPipePlan
	var triggerOnce sync.Once
	var mutateErr error
	mutatedPath := filepath.Join(env.Dir, "pkg", "late_noncandidate.go")

	ownerTools := pipeSemanticsOwnerTools(env.Fixture)
	ownerTools.catalog = cat
	ownerTools.searchPlanMode = search.PlanModeAuto
	ownerTools.searchStreamBytes = 512
	ownerTools.onPipelinePlan = func(p commandprogram.TypedPipePlan) {
		plansMu.Lock()
		plans = append(plans, p)
		plansMu.Unlock()
	}
	ownerTools.onBeforePreloadAccept = func() {
		triggerOnce.Do(func() {
			var b strings.Builder
			b.WriteString("package pkg\n\n")
			for i := range 30 {
				fmt.Fprintf(&b, "func LateNonCandidateLongDeclaration%03d() int { return %d }\n", i, i)
			}
			mutateErr = os.WriteFile(mutatedPath, []byte(b.String()), 0o644)
			cat.InvalidateRoot(env.Dir, "pkg/late_noncandidate.go")
		})
	}
	owners, err := ownerTools.compose(env.Recorder)
	testutil.FailErr(t, "compose owners", err)
	env.Runtime.Owners = owners

	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(env.Dir, "pkg"), 0o755))
	testutil.FailErr(t, "write target", os.WriteFile(filepath.Join(env.Dir, "pkg", "target.go"), []byte("package pkg\n\nfunc SearchSourceLateCheck() int { return 1 }\n"), 0o644))
	testutil.FailErr(t, "write initial noncandidate", os.WriteFile(mutatedPath, []byte("package pkg\n\nfunc SmallHelper() int { return 0 }\n"), 0o644))
	warmCatalogForEnv(t, cat, env)

	// Warm declaration store on the initial small tree (well under 512B).
	warmOut, warmErr := env.Call(t, context.Background(), `readtags --project-tags -l -e -n`)
	testutil.FailErr(t, "warm declarations", warmErr)
	if r := decodePipeOutcome(t, warmOut); r.Status != 0 {
		t.Fatalf("warm declarations failed: status=%d stderr=%q", r.Status, r.Stderr)
	}

	// Now run the prefix pipeline: before Accept, onBeforePreloadAccept mutates
	// late_noncandidate.go past the 512B budget; revalidation must decline and
	// ordinary execution must reproduce the quota crossing refusal.
	outOn, _ := env.Call(t, context.Background(), `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSource'`)
	testutil.FailErr(t, "mutate late_noncandidate.go", mutateErr)
	resOn := decodePipeOutcome(t, outOn)

	ownerToolsOff := pipeSemanticsOwnerTools(env.Fixture)
	ownerToolsOff.catalog = cat
	ownerToolsOff.searchPlanMode = search.PlanModeForceOff
	ownerToolsOff.searchStreamBytes = 512
	ownersOff, err := ownerToolsOff.compose(env.Recorder)
	testutil.FailErr(t, "compose off owners", err)
	env.Runtime.Owners = ownersOff
	outOff, _ := env.Call(t, context.Background(), `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSource'`)
	resOff := decodePipeOutcome(t, outOff)

	if resOn.Refusal == nil || resOff.Refusal == nil {
		t.Fatalf("expected non-nil quota refusal on both controls after late invalidation: on=(status=%d refusal=%+v) off=(status=%d refusal=%+v)",
			resOn.Status, resOn.Refusal, resOff.Status, resOff.Refusal)
	}
	if resOn.Status != resOff.Status || resOn.Refusal.Code != resOff.Refusal.Code {
		t.Fatalf("late invalidation quota parity mismatch: on=(status=%d refusal=%+v) off=(status=%d refusal=%+v)",
			resOn.Status, resOn.Refusal, resOff.Status, resOff.Refusal)
	}
	plansMu.Lock()
	gotPlans := append([]commandprogram.TypedPipePlan(nil), plans...)
	plansMu.Unlock()
	sawDecline := false
	for _, p := range gotPlans {
		if p.Mode == "generic" && p.Reason == "snapshot_invalidated_before_accept" {
			sawDecline = true
		}
		if p.Mode == "indexed_readtags_fzf" {
			t.Fatalf("expected late invalidation to decline before Accept, got %+v", gotPlans)
		}
	}
	if !sawDecline {
		t.Fatalf("expected snapshot_invalidated_before_accept decline, got %+v", gotPlans)
	}
}
