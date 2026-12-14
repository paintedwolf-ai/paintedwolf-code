//go:build darwin || linux

package toolhost

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testdbseed"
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

// parseRgFilesPaths parses raw rg --files output without filtering dot-prefixed
// entries, so leaked .gitignore, .paintedwolf/*, or ../outside lines fail exact
// set comparison against the fixture reference.
func parseRgFilesPaths(stdout string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		p := strings.TrimSpace(line)
		p = strings.TrimPrefix(p, "./")
		if p == "" {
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
				got := parseRgFilesPaths(raw)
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

// TestIS08RgFilesKnownWarmingFallback deterministically holds the root's
// background metadata lane so the tree index is provably in StateWarming
// (Refreshing=true, Revision=0, Complete=false) before and during rg --files
// dispatch at its actual toolhost/search boundary, verifying clean live fallback
// without sleeps or timing assertions.
func TestIS08RgFilesKnownWarmingFallback(t *testing.T) {
	env, cat := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, nil)
	seedColdRoutesTree(t, env.Dir)

	root := sourcecatalog.Root{ID: "r1", Path: env.Dir}
	release, err := backgroundwork.Process().Acquire(t.Context(), backgroundwork.Request{
		Key:       "hold-rg-files-known-warming",
		Lane:      env.Dir,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	})
	testutil.FailErr(t, "hold root metadata lane", err)
	released := false
	unlock := func() {
		if !released {
			released = true
			release()
		}
	}
	defer func() {
		unlock()
		_ = cat.Drain(context.WithoutCancel(t.Context()))
	}()

	// Trigger initial discovery while the metadata lane is held so the store
	// enters and remains in a deterministic known-warming state.
	before, err := cat.Trees.IndexStatus(t.Context(), testdbseed.DefaultProjectID, root)
	testutil.FailErr(t, "pre-call warming status", err)
	if before.State != sourcecatalog.StateWarming || !before.Refreshing || before.Revision != 0 || before.Complete {
		t.Fatalf("expected known-warming pre-call state, got %+v", before)
	}

	out, err := env.Call(t, t.Context(), "rg --files")
	testutil.FailErr(t, "rg --files during known warming", err)
	outcome := decodePipeOutcome(t, out)
	if outcome.Status != 0 {
		t.Fatalf("rg --files during known warming exited %d: stdout=%q stderr=%q", outcome.Status, outcome.Stdout, outcome.Stderr)
	}

	during, err := cat.Trees.IndexStatus(t.Context(), testdbseed.DefaultProjectID, root)
	testutil.FailErr(t, "post-call warming status", err)
	if during.State != sourcecatalog.StateWarming || !during.Refreshing || during.Revision != 0 || during.Complete {
		t.Fatalf("expected index to remain in known-warming state across call, got %+v", during)
	}

	wantNonIgnored := map[string]bool{
		"pkg_00/file_000.txt": true,
		"pkg_00/file_001.txt": true,
		"pkg_01/file_000.txt": true,
	}
	got := parseRgFilesPaths(outcome.Stdout)
	if !maps.Equal(got, wantNonIgnored) {
		t.Fatalf("rg --files during known warming paths = %v, want %v (raw=%q)", got, wantNonIgnored, outcome.Stdout)
	}

	// Release the lane, let discovery settle, and confirm identical output once ready.
	unlock()
	warmCatalogForEnv(t, cat, env)
	warmOut, err := env.Call(t, t.Context(), "rg --files")
	testutil.FailErr(t, "rg --files after warming", err)
	warmOutcome := decodePipeOutcome(t, warmOut)
	if warmOutcome.Status != 0 {
		t.Fatalf("rg --files after warming exited %d: stdout=%q stderr=%q", warmOutcome.Status, warmOutcome.Stdout, warmOutcome.Stderr)
	}
	if gotWarm := parseRgFilesPaths(warmOutcome.Stdout); !maps.Equal(gotWarm, wantNonIgnored) {
		t.Fatalf("rg --files after warming paths = %v, want %v (raw=%q)", gotWarm, wantNonIgnored, warmOutcome.Stdout)
	}

	// Negative control on parser boundary: dot-prefixed extras must never be dropped.
	if gotLeaked := parseRgFilesPaths(outcome.Stdout + ".gitignore\n.paintedwolf/leak\n../outside\n"); maps.Equal(gotLeaked, wantNonIgnored) {
		t.Fatalf("parseRgFilesPaths silently dropped dot-prefixed extras: %v", gotLeaked)
	}
}
