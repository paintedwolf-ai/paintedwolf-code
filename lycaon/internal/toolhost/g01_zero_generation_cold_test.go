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

type coldCoverageEvent struct {
	State      string `json:"state"`
	Revision   uint64 `json:"revision"`
	Complete   bool   `json:"complete"`
	Refreshing bool   `json:"refreshing"`
}

type freshCatalogRouteObservation struct {
	Route                string              `json:"route"`
	Command              string              `json:"command"`
	FreshIsolatedCatalog bool                `json:"fresh_isolated_catalog"`
	ObservedTransitions  []coldCoverageEvent `json:"observed_transitions"`
	ExactMatch           bool                `json:"exact_match"`
	OutcomeStatus        int                 `json:"outcome_status"`
}

func seedColdRoutesTree(t *testing.T, dir string) {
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

// TestIS08FreshCatalogColdRoutesBehavior verifies deterministic command behavior
// for all five G01 routes (find, rg_files, grep, wc, summarize) when each route
// starts against a fresh isolated sourcecatalog.New() with no prior warming calls.
//
// Scope distinction: this establishes fresh-at-entry behavior (no pre-existing
// catalog generation or background build before command invocation), which differs
// from a command admitted while a background catalog build is already in flight
// and known to be warming (covered separately by manual-clock barrier tests in
// internal/tools/native/survey/cf07_g01_inprocess_test.go).
func TestIS08FreshCatalogColdRoutesBehavior(t *testing.T) {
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
			seedColdRoutesTree(t, env.Dir)

			// Passively observe any TreeStores coverage transitions triggered
			// during execution without invoking side-effecting pre-call reads.
			var covMu sync.Mutex
			var transitions []coldCoverageEvent
			unsub := cat.Trees.ObserveCoverage(func(ch sourcecatalog.CoverageChange) {
				covMu.Lock()
				transitions = append(transitions, coldCoverageEvent{
					State:      string(ch.Status.State),
					Revision:   ch.Status.Revision,
					Complete:   ch.Status.Complete,
					Refreshing: ch.Status.Refreshing,
				})
				covMu.Unlock()
			})
			defer unsub()

			out, err := env.Call(t, t.Context(), rt.cmd)
			testutil.FailErr(t, "cold command "+rt.name, err)
			outcome := decodePipeOutcome(t, out)
			if outcome.Status != 0 {
				t.Fatalf("cold command %s exited %d: stdout=%q stderr=%q", rt.name, outcome.Status, outcome.Stdout, outcome.Stderr)
			}

			exact := rt.verify(t, outcome.Stdout)

			covMu.Lock()
			capturedTransitions := append([]coldCoverageEvent(nil), transitions...)
			covMu.Unlock()

			obs := freshCatalogRouteObservation{
				Route:                rt.name,
				Command:              rt.cmd,
				FreshIsolatedCatalog: true,
				ObservedTransitions:  capturedTransitions,
				ExactMatch:           exact,
				OutcomeStatus:        outcome.Status,
			}
			encoded, err := json.Marshal(obs)
			testutil.FailErr(t, "marshal observation", err)
			t.Logf("IS08_FRESH_CATALOG_ROUTE: %s", string(encoded))
		})
	}
}
