//go:build darwin || linux

package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
)

// writeListingTree writes a tree of ignored, hidden, linked and unreadable
// entries, and reports whether one folder refuses to be listed.
func writeListingTree(t *testing.T, root string) (denied bool) {
	t.Helper()
	for rel, body := range map[string]string{
		".gitignore":            "ignored.go\n!kept.go\nbuild_ignored/\n",
		".hidden.go":            "package hidden\n",
		"ignored.go":            "package main\n",
		"kept.go":               "package main\n",
		"build_ignored/skip.go": "package skip\n",
		"a-b/x.go":              "package a\n",
		"a.b/x.go":              "package b\n",
		"a_b/x.go":              "package c\n",
		"dir.go/nested.go":      "package dirgo\n",
		"demo.c":                "int demo(void) { return 1; }\n",
		"demo.py":               "demo = 1\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "make folder of "+rel, os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o600))
	}
	for name, target := range map[string]string{"link_to_demo.c": "demo.c", "link_to_dir": "a-b", "broken_link": "absent", "loop_link": "."} {
		testutil.FailErr(t, "link "+name, os.Symlink(target, filepath.Join(root, name)))
	}
	if os.Geteuid() == 0 {
		return false // the superuser lists every folder
	}
	folder := filepath.Join(root, "denied_dir")
	testutil.FailErr(t, "make denied_dir", os.Mkdir(folder, 0o000))
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) // #nosec G302 -- lets the cleanup remove it
	return true
}

func listingOutcome(tb testing.TB, f *perfFixture, program string) command.ProgramOutcome {
	tb.Helper()
	raw, err := f.Call(tb, context.Background(), program)
	testutil.FailErr(tb, program, err)
	var out command.ProgramOutcome
	testutil.FailErr(tb, "decode "+program, json.Unmarshal([]byte(raw), &out))
	return out
}

func TestFileListingFollowsIgnoreRulesAndReportsUnreadableFolders(t *testing.T) {
	f := newPerfFixture(t, nil)
	denied := writeListingTree(t, f.Dir)

	for _, tc := range []struct {
		program      string
		status       int
		deniedStatus int
		has, lacks   []string
		empty        bool
	}{
		{program: "rg --files", deniedStatus: 2, has: []string{"kept.go", "a-b/x.go", "dir.go/nested.go", "demo.c"}, lacks: []string{"ignored.go", ".hidden.go", "build_ignored/skip.go", "link_to_demo.c"}},
		{program: "rg --files -g '*.go'", deniedStatus: 2, has: []string{"kept.go", "a-b/x.go", "a.b/x.go", "a_b/x.go", "dir.go/nested.go"}, lacks: []string{"demo.c", "ignored.go", ".hidden.go"}},
		{program: "rg --files -g '!*.c'", deniedStatus: 2, has: []string{"kept.go", "demo.py"}, lacks: []string{"demo.c"}},
		{program: "rg --files -g '*.go' a-b", has: []string{"a-b/x.go"}},
		{program: "rg --files -g '*zzz_nomatch*' a-b", status: 1, empty: true},
		{program: "find .", deniedStatus: 1, has: []string{".", "./kept.go", "./.hidden.go", "./ignored.go", "./dir.go", "./link_to_demo.c"}},
		{program: "find . -type f", deniedStatus: 1, has: []string{"./kept.go", "./dir.go/nested.go", "./demo.c"}, lacks: []string{"./link_to_demo.c", "./dir.go"}},
		{program: "find . -type d", deniedStatus: 1, has: []string{".", "./dir.go", "./a-b"}, lacks: []string{"./kept.go", "./link_to_dir"}},
		{program: "find a-b -name '*zzz_nomatch*'", empty: true},
	} {
		t.Run(tc.program, func(t *testing.T) {
			out := listingOutcome(t, f, tc.program)
			status, unreadable := tc.status, denied && tc.deniedStatus != 0
			if unreadable {
				status = tc.deniedStatus
			}
			if out.Status != status || unreadable != strings.Contains(out.Stderr, "denied_dir") {
				t.Fatalf("status = %d, want %d; stderr %q", out.Status, status, out.Stderr)
			}
			lines := map[string]bool{}
			for line := range strings.Lines(out.Stdout) {
				lines[strings.TrimSuffix(line, "\n")] = true
			}
			if tc.empty != (len(lines) == 0) {
				t.Fatalf("stdout = %q", out.Stdout)
			}
			for _, path := range tc.has {
				if !lines[path] {
					t.Fatalf("%s is missing from %q", path, out.Stdout)
				}
			}
			for _, path := range tc.lacks {
				if lines[path] {
					t.Fatalf("%s is listed in %q", path, out.Stdout)
				}
			}
		})
	}
}

func TestRedirectedListingKeepsNamesThatAreNotUTF8(t *testing.T) {
	if runtime.GOOS != "linux" {
		return // APFS holds only UTF-8 names
	}
	f := newPerfFixture(t, nil)
	name := "bad_\xff\xfe.txt"
	folder := filepath.Join(f.Dir, "names")
	testutil.FailErr(t, "make folder", os.Mkdir(folder, 0o750))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(folder, name), []byte("x\n"), 0o600))
	if out := listingOutcome(t, f, "rg --files names > listed"); out.Status != 0 {
		t.Fatalf("status = %d, stderr %q", out.Status, out.Stderr)
	}
	got, err := os.ReadFile(filepath.Join(f.Dir, "listed"))
	testutil.FailErr(t, "read listing", err)
	if want := "names/" + name + "\n"; string(got) != want {
		t.Fatalf("listing = %q, want %q", got, want)
	}
}

// BenchmarkFileListing times listings of a large tree with and without the
// file index, each against its expected number of lines.
func BenchmarkFileListing(b *testing.B) {
	b.Setenv("LYCAON_CONFIG_DIR", b.TempDir())
	const perDir = 100
	for _, dirs := range []int{100, 1000} {
		for _, indexed := range []bool{false, true} {
			b.Run(fmt.Sprintf("files=%dk/indexed=%v", dirs*perDir/1000, indexed), func(b *testing.B) {
				var catalog *sourcecatalog.Catalog
				if indexed {
					catalog = sourcecatalog.New()
				}
				f := newPerfFixture(b, catalog)
				for d := range dirs {
					folder := filepath.Join(f.Dir, "tree", fmt.Sprintf("d%04d", d))
					testutil.FailErr(b, "make folder", os.MkdirAll(folder, 0o750))
					for i := range perDir {
						name := fmt.Sprintf("%s_f%06d.go", [2]string{"half", "rest"}[i%2], d*perDir+i)
						if i == 1 && d%(dirs/10) == 0 {
							name = fmt.Sprintf("crossbar_target_%04d.go", d)
						}
						testutil.FailErr(b, "write file", os.WriteFile(filepath.Join(folder, name), []byte("package p\n"), 0o600))
					}
				}
				if indexed {
					root := sourcecatalog.Root{ID: "r1", Path: f.Dir}
					testutil.WaitFor(b, "complete file index", func() bool {
						reader, status, err := catalog.Trees.OpenIndex(b.Context(), testdbseed.DefaultProjectID, root, 0)
						testutil.FailErr(b, "open file index", err)
						if reader != nil {
							testutil.FailErr(b, "close file index", reader.Close())
						}
						return reader != nil && status.Complete
					})
				}
				for _, shape := range []struct {
					program string
					lines   int
				}{
					{"rg --files -g '*crossbar_target*' tree", 10},
					{"rg --files -g '*zzz_nomatch*' tree", 0},
					{"rg --files -g '*half_*' tree", dirs * perDir / 2},
					{"find tree -name '*crossbar_target*'", 10},
					{"find tree -type f -name '*crossbar_target*'", 10},
				} {
					b.Run(shape.program, func(b *testing.B) {
						f.run(b, shape.program+" > listed")
						listed, err := os.ReadFile(filepath.Join(f.Dir, "listed"))
						testutil.FailErr(b, "read listing", err)
						testutil.FailErr(b, "remove listing", os.Remove(filepath.Join(f.Dir, "listed")))
						if got := bytes.Count(listed, []byte("\n")); got != shape.lines {
							b.Fatalf("listed %d lines, want %d", got, shape.lines)
						}
						b.ReportAllocs()
						for b.Loop() {
							f.run(b, shape.program)
						}
					})
				}
			})
		}
	}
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
