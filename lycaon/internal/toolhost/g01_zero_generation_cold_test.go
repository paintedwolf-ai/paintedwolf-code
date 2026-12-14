//go:build darwin || linux

package toolhost

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
)

type zeroGenCoverageEvent struct {
	State      string `json:"state"`
	Revision   uint64 `json:"revision"`
	Complete   bool   `json:"complete"`
	Refreshing bool   `json:"refreshing"`
}

type zeroGenColdObservation struct {
	Route                      string                 `json:"route"`
	Command                    string                 `json:"command"`
	PreCallCompletedGeneration uint64                 `json:"pre_call_completed_generation"`
	PreCallCoverageEvents      int                    `json:"pre_call_coverage_events"`
	ObservedTransitions        []zeroGenCoverageEvent `json:"observed_transitions"`
	ExactMatch                 bool                   `json:"exact_match"`
	RawOutput                  string                 `json:"raw_output"`
}

func seedZeroGenColdTree(t *testing.T, dir string) {
	t.Helper()
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	files := map[string]string{
		".gitignore":          "ignored.txt\n",
		"pkg_00/file_000.txt": "alpha cold_00_000\nbeta line_2\n",
		"pkg_00/file_001.txt": "alpha cold_00_001\n",
		"pkg_01/file_000.txt": "alpha cold_01_000\n",
		"ignored.txt":         "alpha ignored_secret\n",
	}
	for rel, body := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(body), 0o644))
	}
}

func parseVisiblePaths(stdout string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		p := strings.TrimSpace(line)
		p = strings.TrimPrefix(p, "./")
		if p == "" || strings.HasPrefix(p, ".") {
			continue
		}
		out[p] = true
	}
	return out
}

func parseGrepMatchedFiles(stdout string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		p, _, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		p = strings.TrimPrefix(p, "./")
		if p == "" || strings.HasPrefix(p, ".") {
			continue
		}
		out[p] = true
	}
	return out
}

// TestIS08ZeroGenerationColdRoutesProof deterministically proves completed_generation=0
// cold-state behavior for all five G01 command routes (find, rg_files, grep, wc, summarize)
// without sleeps, timing assertions, or side-effecting pre-call catalog reads (Current/IndexStatus).
func TestIS08ZeroGenerationColdRoutesProof(t *testing.T) {
	wantAllFiles := map[string]bool{
		"pkg_00/file_000.txt": true,
		"pkg_00/file_001.txt": true,
		"pkg_01/file_000.txt": true,
		"ignored.txt":         true,
	}
	wantNonIgnored := map[string]bool{
		"pkg_00/file_000.txt": true,
		"pkg_00/file_001.txt": true,
		"pkg_01/file_000.txt": true,
	}

	routes := []struct {
		name   string
		cmd    string
		verify func(t *testing.T, raw string) bool
	}{
		{
			name: "find",
			cmd:  "find . -type f",
			verify: func(t *testing.T, raw string) bool {
				got := parseVisiblePaths(raw)
				if !maps.Equal(got, wantAllFiles) {
					t.Errorf("find cold output paths = %v, want %v (raw=%q)", got, wantAllFiles, raw)
					return false
				}
				return true
			},
		},
		{
			name: "rg_files",
			cmd:  "rg --files",
			verify: func(t *testing.T, raw string) bool {
				got := parseVisiblePaths(raw)
				if !maps.Equal(got, wantNonIgnored) {
					t.Errorf("rg --files cold output paths = %v, want %v (raw=%q)", got, wantNonIgnored, raw)
					return false
				}
				return true
			},
		},
		{
			name: "grep",
			cmd:  "rg --no-heading -n -H alpha .",
			verify: func(t *testing.T, raw string) bool {
				got := parseGrepMatchedFiles(raw)
				if !maps.Equal(got, wantNonIgnored) {
					t.Errorf("rg alpha cold matched files = %v, want %v (raw=%q)", got, wantNonIgnored, raw)
					return false
				}
				if strings.Contains(raw, "ignored_secret") {
					t.Errorf("rg alpha cold output leaked ignored file: %q", raw)
					return false
				}
				return true
			},
		},
		{
			name: "wc",
			cmd:  "wc -l pkg_00/file_000.txt",
			verify: func(t *testing.T, raw string) bool {
				fields := strings.Fields(strings.TrimSpace(raw))
				if len(fields) < 1 || fields[0] != "2" {
					t.Errorf("wc -l cold output = %q, want line count 2", raw)
					return false
				}
				return true
			},
		},
		{
			name: "summarize",
			cmd:  `summarize --path . --focus "inspect moving tree"`,
			verify: func(t *testing.T, raw string) bool {
				if strings.TrimSpace(raw) == "" {
					t.Errorf("summarize cold output was empty")
					return false
				}
				if !strings.Contains(raw, "pkg_00") && !strings.Contains(raw, "file_000.txt") {
					t.Errorf("summarize cold output missing expected tree entries: %q", raw)
					return false
				}
				return true
			},
		},
	}

	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			env, cat := newIndexedPipelineEnv(t, search.PlanModeAuto, 0, nil)
			ownerTools := pipeSemanticsOwnerTools(env.Fixture)
			ownerTools.catalog = cat
			ownerTools.searchPlanMode = search.PlanModeAuto
			ownerTools.summarize = &survey.SummarizeTool{
				Boundary: env.Fixture.Runtime.Boundary,
				Caps:     summarize.DefaultCaps(),
				Catalog:  cat,
			}
			owners, err := ownerTools.compose(env.Recorder)
			testutil.FailErr(t, "compose owners with summarize", err)
			env.Runtime.Owners = owners
			seedZeroGenColdTree(t, env.Dir)

			// Passively observe tree coverage without calling Current/IndexStatus
			// (both of which start background warming). A fresh sourcecatalog.New()
			// has zero prior stores and completed_generation=0 at invocation.
			var covMu sync.Mutex
			var transitions []zeroGenCoverageEvent
			unsub := cat.Trees.ObserveCoverage(func(ch sourcecatalog.CoverageChange) {
				covMu.Lock()
				transitions = append(transitions, zeroGenCoverageEvent{
					State:      string(ch.Status.State),
					Revision:   ch.Status.Revision,
					Complete:   ch.Status.Complete,
					Refreshing: ch.Status.Refreshing,
				})
				covMu.Unlock()
			})
			defer unsub()

			covMu.Lock()
			preEvents := len(transitions)
			covMu.Unlock()
			if preEvents != 0 {
				t.Fatalf("unexpected pre-call coverage events before invocation: %d", preEvents)
			}

			out, err := env.Call(t, t.Context(), rt.cmd)
			testutil.FailErr(t, "cold command "+rt.name, err)
			outcome := decodePipeOutcome(t, out)
			if outcome.Status != 0 {
				t.Fatalf("cold command %s exited %d: stdout=%q stderr=%q", rt.name, outcome.Status, outcome.Stdout, outcome.Stderr)
			}

			exact := rt.verify(t, outcome.Stdout)

			covMu.Lock()
			capturedTransitions := append([]zeroGenCoverageEvent(nil), transitions...)
			covMu.Unlock()

			obs := zeroGenColdObservation{
				Route:                      rt.name,
				Command:                    rt.cmd,
				PreCallCompletedGeneration: 0,
				PreCallCoverageEvents:      preEvents,
				ObservedTransitions:        capturedTransitions,
				ExactMatch:                 exact,
				RawOutput:                  out,
			}
			encoded, err := json.Marshal(obs)
			testutil.FailErr(t, "marshal observation", err)
			if outPath := os.Getenv("PW_ZEROGEN_OBSERVATIONS_PATH"); outPath != "" {
				f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
				testutil.FailErr(t, "open observation log", err)
				_, werr := f.Write(append(encoded, '\n'))
				cerr := f.Close()
				testutil.FailErr(t, "write observation log", werr)
				testutil.FailErr(t, "close observation log", cerr)
			}
			t.Logf("IS08_ZERO_GEN_COLD_PROOF: %s", string(encoded))
		})
	}
}
