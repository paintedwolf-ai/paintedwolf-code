package search_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type partialCommandIndexScope struct{}

func (partialCommandIndexScope) Catalog(_ context.Context, root string) *sourcescope.Scope {
	return sourcescope.New(root, sourcescope.Options{Plane: sourcescope.Plane{BoundaryDirectories: []string{"vendor"}}})
}

func TestProgramEntrySearchesIndexedAndLiveSource(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	for name, body := range map[string]string{
		"src/indexed.go":      "NeedleToken\n",
		"src/noise.go":        "plain source\n",
		"vendor/unindexed.go": "NeedleToken\n",
	} {
		abs := filepath.Join(f.Dir, filepath.FromSlash(name))
		testutil.FailErr(t, "create source directory", os.MkdirAll(filepath.Dir(abs), 0o700))
		testutil.FailErr(t, "write source", os.WriteFile(abs, []byte(body), 0o600))
	}
	catalog := sourcecatalog.New()
	catalog.SetScopes(partialCommandIndexScope{})
	t.Cleanup(func() { testutil.FailErr(t, "drain command source catalog", catalog.Drain(context.Background())) })
	_, _, err := catalog.ObserveWithin(t.Context(), testdbseed.DefaultProjectID, []sourcecatalog.Root{{ID: "r1", Path: f.Dir}}, time.Minute)
	testutil.FailErr(t, "observe partial index", err)
	testutil.WaitFor(t, "the catalog index is published", func() bool {
		status, err := catalog.Trees.IndexStatus(t.Context(), testdbseed.DefaultProjectID, sourcecatalog.Root{ID: "r1", Path: f.Dir})
		testutil.FailErr(t, "read catalog index status", err)
		return status.Revision != 0
	})
	searches, err := search.NewOwners(native.ExecutionRevisions{Boundary: f.Runtime.Boundary}, f.Recorder, nil)
	testutil.FailErr(t, "prepare search operations", err)
	searches.Catalog = catalog
	wireSearchOwners(f, searches)
	check := func(want ...string) {
		t.Helper()
		out, err := f.Call(t, t.Context(), "grep -rl NeedleToken .")
		testutil.FailErr(t, "run command search", err)
		var result struct {
			Stdout string `json:"stdout"`
			Status int    `json:"status"`
		}
		testutil.FailErr(t, "decode command result", json.Unmarshal([]byte(out), &result))
		lines := strings.Fields(result.Stdout)
		if result.Status != 0 || len(lines) != len(want) {
			t.Fatalf("command search = %+v, want %v", result, want)
		}
		for _, path := range want {
			if !strings.Contains(result.Stdout, path) {
				t.Fatalf("command search = %+v, missing %s", result, path)
			}
		}
	}
	check("src/indexed.go", "vendor/unindexed.go")
	check("src/indexed.go", "vendor/unindexed.go")
	changed := filepath.Join(f.Dir, "src", "noise.go")
	testutil.FailErr(t, "change indexed file", os.WriteFile(changed, []byte("NeedleToken after indexing\n"), 0o600))
	check("src/indexed.go", "src/noise.go", "vendor/unindexed.go")
	find := func(want ...string) {
		t.Helper()
		out, err := f.Call(t, t.Context(), "find . -name '*.go'")
		testutil.FailErr(t, "run command find", err)
		var result struct {
			Stdout string `json:"stdout"`
			Status int    `json:"status"`
		}
		testutil.FailErr(t, "decode command find result", json.Unmarshal([]byte(out), &result))
		lines := strings.Fields(result.Stdout)
		if result.Status != 0 || len(lines) != len(want) {
			t.Fatalf("command find = %+v, want %v", result, want)
		}
		for _, path := range want {
			if !strings.Contains(result.Stdout, path) {
				t.Fatalf("command find = %+v, missing %s", result, path)
			}
		}
	}
	find("src/indexed.go", "src/noise.go", "vendor/unindexed.go")
	testutil.FailErr(t, "add file after indexing", os.WriteFile(filepath.Join(f.Dir, "src", "added.go"), []byte("NeedleToken newly added\n"), 0o600))
	find("src/indexed.go", "src/noise.go", "src/added.go", "vendor/unindexed.go")
	check("src/indexed.go", "src/noise.go", "src/added.go", "vendor/unindexed.go")
	testutil.FailErr(t, "delete indexed file", os.Remove(filepath.Join(f.Dir, "src", "indexed.go")))
	find("src/noise.go", "src/added.go", "vendor/unindexed.go")
	check("src/noise.go", "src/added.go", "vendor/unindexed.go")
}

func wireSearchOwners(f *programtest.Fixture, searches *search.Owners) {
	f.Runtime.Owners = func(_ tools.ToolContext, _ *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		programSearch := *searches
		programSearch.Revisions.Memory = memory
		programSearch.Admission = admission
		owners := &programSearch
		natives := map[string]command.NativeOperation{}
		for _, name := range owners.Commands() {
			tool, _ := owners.Operation(name)
			natives[name] = command.NativeOperation{Tool: tool, Prepare: func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := owners.Prepare(ctx, paths, dispatch, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: prepared.Mode(), Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		return command.ProgramOwners{Natives: natives}, nil
	}
}

func TestProgramEntryGrepStopWithMissingAndMatchingFilePopulatesFeedback(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	searches, err := search.NewOwners(native.ExecutionRevisions{Boundary: f.Runtime.Boundary}, f.Recorder, nil)
	testutil.FailErr(t, "prepare search operations", err)
	searches.SetRegexWorkSteps(1 << 20)
	wireSearchOwners(f, searches)
	testutil.FailErr(t, "write stopped.txt", os.WriteFile(filepath.Join(f.Dir, "stopped.txt"), []byte("ab\n"+strings.Repeat("a", 30)+"c\n"), 0o600))
	testutil.FailErr(t, "write match.txt", os.WriteFile(filepath.Join(f.Dir, "match.txt"), []byte("ab\n"), 0o600))

	out := &tools.ToolInvocationOut{}
	prevConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		if prevConfigure != nil {
			prevConfigure(tc)
		}
		tc.Effects.Out = out
	}

	raw, err := f.Call(t, t.Context(), "grep -P '(a+)+b' stopped.txt missing.txt match.txt")
	testutil.FailErr(t, "run grep with stopped, missing, and matching files", err)
	var result struct {
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
		Status int    `json:"status"`
	}
	testutil.FailErr(t, "decode grep result", json.Unmarshal([]byte(raw), &result))
	if result.Status != 2 || !strings.Contains(result.Stderr, "missing.txt") {
		t.Fatalf("result = %s, want status 2 with missing.txt on stderr", raw)
	}

	var found bool
	out.WithLock(func(o *tools.ToolInvocationOut) {
		for _, fb := range o.Facts.Feedback {
			if fb.Code != policycode.GrepStoppedFiles.String() {
				continue
			}
			found = true
			if fb.Details["grep_input_path"] != "stopped.txt" || fb.Details["grep_stop_line"] != 2 ||
				fb.Details["grep_searched_files"] != 2 || fb.Details["grep_matched_files"] != 2 ||
				fb.Details["grep_stopped_count"] != 1 {
				t.Fatalf("stateGrepStops details = %+v, want stopped.txt:2 searched=2 matched=2 stopped=1", fb.Details)
			}
		}
	})
	if !found {
		t.Fatalf("stateGrepStops did not record %s feedback", policycode.GrepStoppedFiles)
	}
}
