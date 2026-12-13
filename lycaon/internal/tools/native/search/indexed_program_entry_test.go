package search_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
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

type autoDiscoveryCapture struct {
	mu           sync.Mutex
	indexedPlans int64
}

func (c *autoDiscoveryCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *autoDiscoveryCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *autoDiscoveryCapture) WithGroup(string) slog.Handler            { return c }
func (c *autoDiscoveryCapture) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "command discovery completed" {
		return nil
	}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "indexed_plans" && attr.Value.Kind() == slog.KindInt64 {
			c.mu.Lock()
			c.indexedPlans += attr.Value.Int64()
			c.mu.Unlock()
		}
		return true
	})
	return nil
}

func (c *autoDiscoveryCapture) reset() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.indexedPlans
	c.indexedPlans = 0
	return n
}

func TestProgramEntryPlanModeAutoAndEarlyPipeClose(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	f := programtest.New(t, programtest.Options{})
	for name, body := range map[string]string{
		"a/one.go":   "package a\n",
		"b/two.go":   "package b\n",
		"c/three.go": "package c\n",
		"d/note.txt": "plain\n",
	} {
		abs := filepath.Join(f.Dir, filepath.FromSlash(name))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(abs, []byte(body), 0o644))
	}

	repochangetest.Acquire(t)
	repochangetest.Watch(t, f.Dir)

	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	root := sourcecatalog.Root{ID: "r1", Path: f.Dir}
	deadline := time.Now().Add(15 * time.Second)
	for {
		reader, status, err := catalog.Trees.OpenIndex(t.Context(), testdbseed.DefaultProjectID, root, 2*time.Second)
		testutil.FailErr(t, "open warm index", err)
		if reader != nil {
			testutil.FailErr(t, "close warm reader", reader.Close())
		}
		if status.State == sourcecatalog.StateReady && status.Complete && !status.Refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog did not settle: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}

	searches, err := search.NewOwners(native.ExecutionRevisions{Boundary: f.Runtime.Boundary}, f.Recorder, nil)
	testutil.FailErr(t, "prepare search owners", err)
	searches.Catalog = catalog
	// Production default: PlanModeAuto.
	if searches.PlanMode != search.PlanModeAuto {
		t.Fatalf("expected default PlanModeAuto, got %v", searches.PlanMode)
	}

	f.Runtime.Owners = func(_ tools.ToolContext, _ *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		programSearch := *searches
		programSearch.Revisions.Memory = memory
		programSearch.Admission = admission
		s := &programSearch
		natives := map[string]command.NativeOperation{}
		for _, name := range s.Commands() {
			tool, _ := s.Operation(name)
			natives[name] = command.NativeOperation{Tool: tool, Prepare: func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := s.Prepare(ctx, paths, dispatch, request)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Mode: search.EffectMode(prepared.Argv), Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
			}}
		}
		return command.ProgramOwners{Natives: natives}, nil
	}

	prev := slog.Default()
	capture := &autoDiscoveryCapture{}
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(prev) })

	runCmd := func(script string) (stdout string, status int, plans int64) {
		t.Helper()
		capture.reset()
		out, err := f.Call(t, t.Context(), script)
		testutil.FailErr(t, "run "+script, err)
		var result struct {
			Stdout string `json:"stdout"`
			Status int    `json:"status"`
		}
		testutil.FailErr(t, "decode "+script, json.Unmarshal([]byte(out), &result))
		return result.Stdout, result.Status, capture.reset()
	}

	stdout, status, plans := runCmd("rg --files -g '*.go'")
	if status != 0 || stdout != "a/one.go\nb/two.go\nc/three.go\n" || plans < 1 {
		t.Fatalf("rg --files -g '*.go': status=%d plans=%d stdout=%q", status, plans, stdout)
	}

	stdout, status, plans = runCmd("rg --files -0 -g '*.go'")
	if status != 0 || stdout != "a/one.go\x00b/two.go\x00c/three.go\x00" || plans < 1 {
		t.Fatalf("rg --files -0 -g '*.go': status=%d plans=%d stdout=%q", status, plans, stdout)
	}

	stdout, status, plans = runCmd("find . -type f -name '*.go'")
	if status != 0 || stdout != "./a/one.go\n./b/two.go\n./c/three.go\n" || plans < 1 {
		t.Fatalf("find . -type f -name '*.go': status=%d plans=%d stdout=%q", status, plans, stdout)
	}

	// Early consumer stop in a native pipeline: producer must settle cleanly.
	stdout, status, _ = runCmd("rg --files | rg -m 1 .")
	if status != 0 || strings.TrimSpace(stdout) != "a/one.go" {
		t.Fatalf("rg --files | rg -m 1 .: status=%d stdout=%q", status, stdout)
	}

	stdout, status, _ = runCmd("find . -type f | rg -m 1 .")
	if status != 0 || strings.TrimSpace(stdout) != "./a/one.go" {
		t.Fatalf("find . -type f | rg -m 1 .: status=%d stdout=%q", status, stdout)
	}
}
