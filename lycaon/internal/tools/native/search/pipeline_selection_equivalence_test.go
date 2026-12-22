package search

import (
	"bytes"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRgFzfTypedPipelineAppliesTypeFiltersWithoutReadFilter(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	files := map[string]string{
		"x.js":      "export const x = 1;\n",
		"x_keep.js": "export const keep = 1;\n",
		"x_skip.js": "export const skip = 1;\n",
		"x.go":      "package p\n",
		"x.go.bak":  "decoy backup\n",
		"x.txt":     "plain text\n",
	}
	h := newHarness(t, files)
	repochangetest.Acquire(t)
	repochangetest.Watch(t, h.root)
	catalog := sourcecatalog.New()
	root := sourcecatalog.Root{ID: "r1", Path: h.root}
	testutil.WaitFor(t, "warm tree index ready", func() bool {
		reader, status, err := catalog.Trees.OpenIndex(t.Context(), h.tc.Identity.ProjectID, root, 0)
		testutil.FailErr(t, "open warm catalog index", err)
		if reader != nil {
			testutil.FailErr(t, "close warm catalog reader", reader.Close())
		}
		return status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing
	})
	h.owners.Catalog = catalog
	// Clear the read boundary so r.walker.filter returns nil and cannot mask
	// missing -t/-T/glob pruning in collectRgTypedCandidates.
	h.owners.Revisions.Boundary = nil

	runPipeline := func(mode PlanMode, rgArgv, fzfArgv []string) (string, string, int, []commandprogram.TypedPipePlan) {
		t.Helper()
		var plansMu sync.Mutex
		var plans []commandprogram.TypedPipePlan
		h.owners.PlanMode = mode
		h.owners.OnPipelinePlan = func(p commandprogram.TypedPipePlan) {
			plansMu.Lock()
			plans = append(plans, p)
			plansMu.Unlock()
		}

		budget, err := commandprogram.NewByteBudget("pipe", 1<<20)
		testutil.FailErr(t, "new pipe budget", err)
		pipe, err := commandprogram.NewBytePipe(t.Context(), budget, nil)
		testutil.FailErr(t, "new byte pipe", err)
		pipe.EnableStageNegotiation()

		rgReq := requestFor(h, rgArgv...)
		fzfReq := requestFor(h, fzfArgv...)
		var rgErrBuf, fzfOutBuf, fzfErrBuf bytes.Buffer
		rgPaths := mustPaths(t, h)
		fzfPaths := mustPaths(t, h)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = pipe.CloseProducer(nil) }()
			_, _ = invokeSearch(h.owners, t.Context(), h.tc, rgPaths, h.dispatch, rgReq, commandprogram.Streams{
				Input:  commandprogram.NullInput(),
				Output: pipe,
				Error:  &rgErrBuf,
			})
		}()

		fzfRes, fzfErr := invokeSearch(h.owners, t.Context(), h.tc, fzfPaths, h.dispatch, fzfReq, commandprogram.Streams{
			Input:  pipe.ConsumerEnd(),
			Output: &fzfOutBuf,
			Error:  &fzfErrBuf,
		})
		_ = pipe.CloseConsumer()
		wg.Wait()
		testutil.FailErr(t, "invoke fzf", fzfErr)
		return fzfOutBuf.String(), rgErrBuf.String() + fzfErrBuf.String(), fzfRes.Status, plans
	}

	cases := []struct {
		name    string
		rgArgv  []string
		fzfArgv []string
		wantOut string
		wantSt  int
	}{
		{
			name:    "positive type js without read filter",
			rgArgv:  []string{"rg", "--files", "-uu", "-t", "js"},
			fzfArgv: []string{"fzf", "-f", "x"},
			wantOut: "x.js\nx_keep.js\nx_skip.js\n",
			wantSt:  0,
		},
		{
			name:    "positive type go excludes x.go.bak decoy without read filter",
			rgArgv:  []string{"rg", "--files", "-uu", "-t", "go"},
			fzfArgv: []string{"fzf", "-f", "x"},
			wantOut: "x.go\n",
			wantSt:  0,
		},
		{
			name:    "negative type -T go excludes only x.go without read filter",
			rgArgv:  []string{"rg", "--files", "-uu", "-T", "go"},
			fzfArgv: []string{"fzf", "-f", "x"},
			wantOut: "x.js\nx.txt\nx.go.bak\nx_keep.js\nx_skip.js\n",
			wantSt:  0,
		},
		{
			name:    "contradictory -t go -T go yields empty without read filter",
			rgArgv:  []string{"rg", "--files", "-uu", "-t", "go", "-T", "go"},
			fzfArgv: []string{"fzf", "-f", "x"},
			wantOut: "",
			wantSt:  1,
		},
		{
			name:    "positive type js with negative glob without read filter",
			rgArgv:  []string{"rg", "--files", "-uu", "-t", "js", "-g", "!*skip*"},
			fzfArgv: []string{"fzf", "-f", "x"},
			wantOut: "x.js\nx_keep.js\n",
			wantSt:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			onOut, onErr, onSt, plans := runPipeline(PlanModeForceOn, tc.rgArgv, tc.fzfArgv)
			offOut, offErr, offSt, _ := runPipeline(PlanModeForceOff, tc.rgArgv, tc.fzfArgv)
			if onOut != offOut || onErr != offErr || onSt != offSt {
				t.Fatalf("parity mismatch for %v | %v:\non:  status=%d stdout=%q stderr=%q\noff: status=%d stdout=%q stderr=%q",
					tc.rgArgv, tc.fzfArgv, onSt, onOut, onErr, offSt, offOut, offErr)
			}
			if onOut != tc.wantOut || onSt != tc.wantSt {
				t.Fatalf("unexpected result for %v | %v: got status=%d stdout=%q, want status=%d stdout=%q",
					tc.rgArgv, tc.fzfArgv, onSt, onOut, tc.wantSt, tc.wantOut)
			}
			sawIndexed := false
			for _, p := range plans {
				if p.Mode == "indexed_rg_fzf" {
					sawIndexed = true
					break
				}
			}
			if !sawIndexed {
				t.Fatalf("expected indexed_rg_fzf plan, got %+v", plans)
			}
		})
	}
}
