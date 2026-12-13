//go:build ics_preflight && (darwin || linux)

package toolhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/search"
)

func TestIndexedPipeline100kPreflightTiming(t *testing.T) {
	var plansMu sync.Mutex
	var lastPlan commandprogram.TypedPipePlan
	recordPlan := func(p commandprogram.TypedPipePlan) {
		plansMu.Lock()
		lastPlan = p
		plansMu.Unlock()
	}

	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	env := newPipeSemanticsEnv(t)
	cat := sourcecatalog.New()

	composeOwners := func(mode search.PlanMode, onPlan func(commandprogram.TypedPipePlan)) commandprogram.OperationRegistry {
		ownerTools := pipeSemanticsOwnerTools(env.Fixture)
		ownerTools.catalog = cat
		ownerTools.searchPlanMode = mode
		ownerTools.onPipelinePlan = onPlan
		owners, err := ownerTools.compose(env.Recorder)
		testutil.FailErr(t, "compose indexed pipeline owners", err)
		return owners
	}
	ownersOn := composeOwners(search.PlanModeAuto, recordPlan)
	ownersOff := composeOwners(search.PlanModeForceOff, nil)

	// Seed ONE 100k tree across 1,000 directories with 10 crossbar targets and 250 SearchSource declarations,
	// shared identically by PlanModeAuto and PlanModeForceOff at the same catalog temperature.
	for d := range 1000 {
		sub := filepath.Join(env.Dir, fmt.Sprintf("d%04d", d))
		testutil.FailErr(t, "mkdir", os.MkdirAll(sub, 0o755))
		for f := range 100 {
			idx := d*100 + f
			name := fmt.Sprintf("item_%06d.go", idx)
			body := fmt.Sprintf("package p\nfunc GenDecl%06d() int { return %d }\n", idx, idx)
			if d < 10 && f == 0 {
				name = fmt.Sprintf("crossbar_target_%02d.go", d)
			}
			if idx < 250 {
				body = fmt.Sprintf("package p\nfunc SearchSourceTarget%03d() int { return %d }\n", idx, idx)
			}
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(sub, name), []byte(body), 0o644))
		}
	}
	warmCatalogForEnv(t, cat, env)

	shapes := []struct {
		name     string
		cmd      string
		wantMode string
		wantHits int
	}{
		{name: "rg_files_fzf_100k", cmd: `rg --files | fzf -f 'crsbr'`, wantMode: "indexed_rg_fzf", wantHits: 10},
		{name: "readtags_fzf_100k", cmd: `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSourceTarget'`, wantMode: "indexed_readtags_fzf", wantHits: 250},
	}

	const warmups = 2
	const samples = 5
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			for range warmups {
				env.Runtime.Owners = ownersOn
				wOn, err := env.Call(t, context.Background(), shape.cmd)
				testutil.FailErr(t, "warmup on", err)
				if r := decodePipeOutcome(t, wOn); r.Status != 0 {
					t.Fatalf("warmup on failed: status=%d stderr=%q", r.Status, r.Stderr)
				}
				env.Runtime.Owners = ownersOff
				wOff, err := env.Call(t, context.Background(), shape.cmd)
				testutil.FailErr(t, "warmup off", err)
				if r := decodePipeOutcome(t, wOff); r.Status != 0 {
					t.Fatalf("warmup off failed: status=%d stderr=%q", r.Status, r.Stderr)
				}
			}
			var onDur, offDur []time.Duration
			var samplePlan commandprogram.TypedPipePlan
			for range samples {
				plansMu.Lock()
				lastPlan = commandprogram.TypedPipePlan{}
				plansMu.Unlock()

				env.Runtime.Owners = ownersOn
				t0 := time.Now()
				outOn, errOn := env.Call(t, context.Background(), shape.cmd)
				dOn := time.Since(t0)
				testutil.FailErr(t, "sample on", errOn)
				plansMu.Lock()
				samplePlan = lastPlan
				plansMu.Unlock()

				env.Runtime.Owners = ownersOff
				t1 := time.Now()
				outOff, errOff := env.Call(t, context.Background(), shape.cmd)
				dOff := time.Since(t1)
				testutil.FailErr(t, "sample off", errOff)

				resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
				if resOn.Status != 0 || resOff.Status != 0 {
					t.Fatalf("expected status 0: on=%d (%q) off=%d (%q)", resOn.Status, resOn.Stderr, resOff.Status, resOff.Stderr)
				}
				if resOn.Stdout != resOff.Stdout {
					t.Fatalf("100k parity mismatch: on len=%d off len=%d", len(resOn.Stdout), len(resOff.Stdout))
				}
				hits := strings.Count(resOn.Stdout, "\n")
				if hits != shape.wantHits {
					t.Fatalf("hit count = %d, want %d", hits, shape.wantHits)
				}
				if samplePlan.Mode != shape.wantMode {
					t.Fatalf("plan mode = %q, want %q (plan=%+v)", samplePlan.Mode, shape.wantMode, samplePlan)
				}
				if samplePlan.MaterializedBytes >= samplePlan.LogicalBytes {
					t.Fatalf("expected materialized < logical bytes: %+v", samplePlan)
				}
				onDur = append(onDur, dOn)
				offDur = append(offDur, dOff)
			}
			slices.Sort(onDur)
			slices.Sort(offDur)
			p50On := onDur[len(onDur)/2]
			p50Off := offDur[len(offDur)/2]
			speedup := float64(p50Off) / float64(max(1, p50On))
			t.Logf("%s: hits=%d p50_on=%v p50_off=%v speedup=%.2fx logical_bytes=%d materialized_bytes=%d total_records=%d candidate_records=%d plan=%+v",
				shape.name, shape.wantHits, p50On, p50Off, speedup,
				samplePlan.LogicalBytes, samplePlan.MaterializedBytes,
				samplePlan.TotalLogicalRecords, samplePlan.CandidateRecords, samplePlan)
		})
	}
}
