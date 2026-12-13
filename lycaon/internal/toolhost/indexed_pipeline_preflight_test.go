//go:build ics_preflight && (darwin || linux)

package toolhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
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

	envOn, catOn := newIndexedPipelineEnv(t, search.PlanModeAuto, 0, recordPlan)
	envOff, _ := newIndexedPipelineEnv(t, search.PlanModeForceOff, 0, nil)

	// Seed 100k files across 1,000 directories with 10 crossbar targets and 250 SearchSource declarations.
	seed100k := func(dir string) {
		for d := range 1000 {
			sub := filepath.Join(dir, fmt.Sprintf("d%04d", d))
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
	}
	seed100k(envOn.Dir)
	seed100k(envOff.Dir)
	warmCatalogForEnv(t, catOn, envOn)

	// Warm declaration inventory on envOn before measuring warm readtags|fzf.
	root := sourcecatalog.Root{ID: "r1", Path: envOn.Dir}
	testutil.WaitFor(t, "warm declarations ready", func() bool {
		res, err := catOn.Declarations.Lookup(t.Context(), testdbseed.DefaultProjectID, root, sourcecatalog.DeclarationQuery{
			Prefix: "SearchSourceTarget",
		})
		return err == nil && len(res.Declarations) >= 250
	})

	shapes := []struct {
		name string
		cmd  string
	}{
		{name: "rg_files_fzf_100k", cmd: `rg --files | fzf -f 'crsbr'`},
		{name: "readtags_fzf_100k", cmd: `readtags --project-tags -l -e -n | fzf --nth=1 -f '^SearchSourceTarget'`},
	}

	const warmups = 2
	const samples = 5
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			for range warmups {
				_, err := envOn.Call(t, context.Background(), shape.cmd)
				testutil.FailErr(t, "warmup on", err)
				_, err = envOff.Call(t, context.Background(), shape.cmd)
				testutil.FailErr(t, "warmup off", err)
			}
			var onDur, offDur []time.Duration
			var samplePlan commandprogram.TypedPipePlan
			for range samples {
				t0 := time.Now()
				outOn, errOn := envOn.Call(t, context.Background(), shape.cmd)
				dOn := time.Since(t0)
				testutil.FailErr(t, "sample on", errOn)
				plansMu.Lock()
				samplePlan = lastPlan
				plansMu.Unlock()

				t1 := time.Now()
				outOff, errOff := envOff.Call(t, context.Background(), shape.cmd)
				dOff := time.Since(t1)
				testutil.FailErr(t, "sample off", errOff)

				resOn, resOff := decodePipeOutcome(t, outOn), decodePipeOutcome(t, outOff)
				if resOn.Status != resOff.Status || resOn.Stdout != resOff.Stdout {
					t.Fatalf("100k parity mismatch: on status=%d len=%d off status=%d len=%d",
						resOn.Status, len(resOn.Stdout), resOff.Status, len(resOff.Stdout))
				}
				onDur = append(onDur, dOn)
				offDur = append(offDur, dOff)
			}
			slices.Sort(onDur)
			slices.Sort(offDur)
			p50On := onDur[len(onDur)/2]
			p50Off := offDur[len(offDur)/2]
			speedup := float64(p50Off) / float64(max(1, p50On))
			t.Logf("%s: p50_on=%v p50_off=%v speedup=%.2fx plan=%+v", shape.name, p50On, p50Off, speedup, samplePlan)
		})
	}
}
