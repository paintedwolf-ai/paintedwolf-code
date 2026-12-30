//go:build darwin || linux

package toolhost

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
)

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

// A command that starts against a catalog with no generation answers from the
// files, as one that starts while a build is running does.
func TestCommandsAnswerBeforeTheFirstCatalogGeneration(t *testing.T) {
	t.Parallel()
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
		verify func(t *testing.T, raw string)
	}{
		{
			name: "find",
			cmd:  "find . -type f",
			verify: func(t *testing.T, raw string) {
				got := parseVisiblePaths(raw)
				if !maps.Equal(got, wantAllFiles) {
					t.Errorf("find cold output paths = %v, want %v (raw=%q)", got, wantAllFiles, raw)
				}
			},
		},
		{
			name: "rg_files",
			cmd:  "rg --files",
			verify: func(t *testing.T, raw string) {
				got := parseRgFilesPaths(raw)
				if !maps.Equal(got, wantNonIgnored) {
					t.Errorf("rg --files cold output paths = %v, want %v (raw=%q)", got, wantNonIgnored, raw)
				}
			},
		},
		{
			name: "grep",
			cmd:  "rg --no-heading -n -H alpha .",
			verify: func(t *testing.T, raw string) {
				got := parseGrepMatchedFiles(raw)
				if !maps.Equal(got, wantNonIgnored) {
					t.Errorf("rg alpha cold matched files = %v, want %v (raw=%q)", got, wantNonIgnored, raw)
				}
				if strings.Contains(raw, "ignored_secret") {
					t.Errorf("rg alpha cold output leaked ignored file: %q", raw)
				}
			},
		},
		{
			name: "wc",
			cmd:  "wc -l pkg_00/file_000.txt",
			verify: func(t *testing.T, raw string) {
				fields := strings.Fields(strings.TrimSpace(raw))
				if len(fields) < 1 || fields[0] != "2" {
					t.Errorf("wc -l cold output = %q, want line count 2", raw)
				}
			},
		},
		{
			name: "summarize",
			cmd:  `summarize --path . --focus "inspect moving tree"`,
			verify: func(t *testing.T, raw string) {
				if strings.TrimSpace(raw) == "" {
					t.Errorf("summarize cold output was empty")
				}
				if !strings.Contains(raw, "pkg_00") && !strings.Contains(raw, "file_000.txt") {
					t.Errorf("summarize cold output missing expected tree entries: %q", raw)
				}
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
				Boundary: env.Runtime.Boundary,
				Caps:     summarize.DefaultCaps(),
				Catalog:  cat,
			}
			owners, err := ownerTools.compose(env.Recorder)
			testutil.FailErr(t, "compose owners with summarize", err)
			env.Runtime.Owners = owners
			seedColdRoutesTree(t, env.Dir)

			out, err := env.Call(t, t.Context(), rt.cmd)
			testutil.FailErr(t, "cold command "+rt.name, err)
			outcome := decodePipeOutcome(t, out)
			if outcome.Status != 0 {
				t.Fatalf("cold command %s exited %d: stdout=%q stderr=%q", rt.name, outcome.Status, outcome.Stdout, outcome.Stderr)
			}

			rt.verify(t, outcome.Stdout)
		})
	}
}

// Holding the metadata lane keeps the index warming through the whole call.
func TestFileListingAnswersWhileTheIndexWarms(t *testing.T) {
	t.Parallel()
	env, cat := newIndexedPipelineEnv(t, search.PlanModeForceOn, 0, nil)
	seedColdRoutesTree(t, env.Dir)

	root := sourcecatalog.Root{ID: "r1", Path: env.Dir}
	release, err := backgroundwork.Process().Acquire(t.Context(), backgroundwork.Request{
		Key:       "hold-rg-files-known-warming",
		Lane:      env.Dir,
		Volume:    fspath.VolumesBelow(env.Dir).Of(env.Dir),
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
	defer unlock()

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
}
