package promptrender

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type stagedFrame struct {
	frame *workspace.Frame
	refs  []projectroot.RootRef
}

type redirectExecHarness struct {
	fixture *programtest.Fixture
	runtime *toolhost.Runtime
	frames  map[struct {
		count    int
		writable bool
	}]stagedFrame
	calls int
}

func newRedirectExecHarness(t *testing.T, catalog *extpacks.EffectiveCatalog) *redirectExecHarness {
	t.Helper()
	svc := databaseGuest(t)
	f := programtest.New(t, programtest.Options{})
	contractcheck.FailErr(t, "seed source", os.WriteFile(filepath.Join(f.Dir, pythonFixturePath), []byte(pythonFixture), 0o600))
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{Catalog: catalog, PortablePython: svc})
	contractcheck.FailErr(t, "new toolhost runtime", err)
	rt.Commands.SetBackgroundRegistry(f.Background)
	contractcheck.FailErr(t, "bind program services", rt.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder:       f.Recorder,
		Blobs:          f.Runtime.Blobs,
		Projector:      f.Runtime.Projector,
		Progress:       f.Runtime.Progress,
		Sessions:       f.Runtime.Sessions,
		Provenance:     f.Runtime.Provenance,
		SourceObserver: f.Runtime.SourceObserver,
	}))
	return &redirectExecHarness{
		fixture: f,
		runtime: rt,
		frames: map[struct {
			count    int
			writable bool
		}]stagedFrame{},
	}
}

func (h *redirectExecHarness) stageFrame(t *testing.T, visibleCount int, writable bool) (*workspace.Frame, []projectroot.RootRef) {
	t.Helper()
	key := struct {
		count    int
		writable bool
	}{visibleCount, writable}
	if cached, ok := h.frames[key]; ok {
		return cached.frame, cached.refs
	}
	dir := filepath.Join(t.TempDir(), "private")
	contractcheck.FailErr(t, "mkdir private", os.MkdirAll(dir, 0o700))
	wsDir := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { contractcheck.FailErr(t, "close workspace dir", wsDir.Close()) })

	var roots []workspace.Root
	var refs []projectroot.RootRef
	for i := range visibleCount {
		id := fmt.Sprintf("visible-%d", i)
		label := id
		if i == 0 {
			id, label = "visible", "visible"
		}
		ro := !writable || (i == 1 && visibleCount > 1)
		roots = append(roots, workspace.Root{
			ID: id, Label: label, Variable: label, Authority: "one", Visible: true, ReadOnly: ro,
		})
		refs = append(refs, projectroot.RootRef{ID: id, Label: label, Path: h.fixture.Dir, IsPrimary: i == 0})
	}
	if len(refs) == 0 {
		refs = []projectroot.RootRef{{ID: "r1", Label: "root", Path: h.fixture.Dir, IsPrimary: true}}
	}
	scope := workspace.Scope{Project: testdbseed.DefaultProjectID, Session: h.fixture.Session, Actor: "agent"}
	frame, err := wsDir.Capture(t.Context(), fixtureRegistry{workspace.Inventory{Scope: scope, Roots: roots}}, scope)
	contractcheck.FailErr(t, "capture workspace frame", err)
	h.frames[key] = stagedFrame{frame: frame, refs: refs}
	return frame, refs
}

func (h *redirectExecHarness) execute(t *testing.T, exec DatabaseRedirectExecution) error {
	t.Helper()
	ctx := sandbox.WithSessionID(t.Context(), h.fixture.Session)
	frame, refs := h.stageFrame(t, exec.VisibleCount, exec.Writable)
	profile := exec.ProfileID
	if profile == "" {
		profile = "implement"
	}
	table, err := h.runtime.Executor.Metadata.ProgramTable(ctx, platform.ToolFilter{ProfileID: profile, SurfaceID: exec.SurfaceID})
	if err != nil {
		return fmt.Errorf("program table for %s/%s: %w", profile, exec.SurfaceID, err)
	}
	reach := promptstest.StockToolReach(t, "command", "python", toolreach.LoaderTool).WithProgramTable(table)
	callCtx := toolreach.WithRequest(ctx, reach)

	args := map[string]any{}
	if exec.ArgsJSON != "" {
		if uerr := json.Unmarshal([]byte(exec.ArgsJSON), &args); uerr != nil {
			return fmt.Errorf("decode delivered args %q: %w", exec.ArgsJSON, uerr)
		}
	} else {
		switch exec.Tool {
		case "command":
			args["command"] = exec.Command
		case "python":
			args["module"] = exec.Module
		case toolreach.LoaderTool:
			args["need"] = exec.Need
		default:
			return fmt.Errorf("unsupported delivered tool %q", exec.Tool)
		}
	}

	h.calls++
	callID := fmt.Sprintf("redirect-exec-%d", h.calls)
	contract, _ := toolcontract.Lookup(exec.Tool)
	parent, err := h.fixture.Recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: h.fixture.Session,
		ToolCallID: callID, ToolName: exec.Tool, Args: args, Contract: contract,
	})
	if err != nil {
		return fmt.Errorf("begin receipt: %w", err)
	}
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots: refs, ActiveRootID: refs[0].ID, SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			AskMode:  exec.Mode == string(api.SessionModeAsk),
			ReadOnly: exec.Mode == string(api.SessionModeAsk),
		},
	}
	tc.Identity.Agent, tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.ToolCallID = profile, testdbseed.DefaultProjectID, h.fixture.Session, callID
	if exec.Role == "worker" {
		tc.Identity.ParentSessionID = "coord-parent-" + h.fixture.Session
	}
	tc.Invocation.ID = parent.ID
	tc.Host.SessionScratchDir, tc.Host.SessionOutputDir = h.fixture.ScratchDir, h.fixture.OutputDir
	tc.Host.Databases = frame
	tc.Turn.TurnSurfaceID = exec.SurfaceID
	tc.Turn.TurnOfferedToolNames = []string{"command", "python", toolreach.LoaderTool}
	if exec.Tool == toolreach.LoaderTool {
		tc.Turn.TurnToolPlan = toolsurface.Compile([]string{toolreach.LoaderTool}, []string{exec.Need})
	}

	raw, err := h.runtime.Executor.Invoke(callCtx, exec.Tool, args, tc)
	if err != nil {
		return fmt.Errorf("invoke %s(%v): %w", exec.Tool, args, err)
	}
	switch exec.Tool {
	case "command":
		var out command.ProgramOutcome
		if uerr := json.Unmarshal([]byte(raw), &out); uerr != nil {
			return fmt.Errorf("decode command outcome: %w (%q)", uerr, raw)
		}
		if out.Status != 0 {
			return fmt.Errorf("command %q exited %d: stderr=%q raw=%s", exec.Command, out.Status, out.Stderr, raw)
		}
		if exec.Command == `ls "$db"` && len(strings.Fields(out.Stdout)) != exec.VisibleCount {
			return fmt.Errorf("ls listed %q, want %d visible databases", out.Stdout, exec.VisibleCount)
		}
	case "python":
		var resp portablepython.ToolResponse
		if uerr := json.Unmarshal([]byte(raw), &resp); uerr != nil {
			return fmt.Errorf("decode python outcome: %w (%q)", uerr, raw)
		}
		if !resp.CleanCompletion || resp.ExitCode != 0 || strings.TrimSpace(resp.Stdout) == "" {
			return fmt.Errorf("python module %q failed: clean=%t exit=%d stderr=%q", exec.Module, resp.CleanCompletion, resp.ExitCode, resp.Stderr)
		}
	case toolreach.LoaderTool:
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("loader %q returned empty output", exec.Need)
		}
	}
	return nil
}

// Every delivered database redirect call across the host-state matrix
// (including worker grants) must execute cleanly in its corresponding staged
// authority, binding, and destination state, while preserving no-call cells
// and keeping ordinary output save independent of SQL write authority.
func TestDatabaseRedirectCallsExecute(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := RunCartesianMatrix(ctx, stock)
	contractcheck.FailErr(t, "RunCartesianMatrix failed", err)

	if sum.DatabaseRedirectCells == 0 || sum.DatabaseRedirectNoCalls == 0 || len(sum.DatabaseRedirectCalls) == 0 {
		t.Fatalf("incomplete redirect matrix: cells=%d noCalls=%d distinctCalls=%d", sum.DatabaseRedirectCells, sum.DatabaseRedirectNoCalls, len(sum.DatabaseRedirectCalls))
	}
	var seenWorker bool
	quadrants := map[[2]bool]bool{}
	execs := slices.SortedFunc(maps.Keys(sum.DatabaseRedirectCalls), func(a, b DatabaseRedirectExecution) int {
		return cmp.Or(
			cmp.Compare(a.Role, b.Role), cmp.Compare(a.ProfileID, b.ProfileID), cmp.Compare(a.SurfaceID, b.SurfaceID),
			cmp.Compare(a.Mode, b.Mode), cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.Command, b.Command),
			cmp.Compare(a.Module, b.Module), cmp.Compare(a.Need, b.Need), cmp.Compare(a.VisibleCount, b.VisibleCount),
		)
	})
	for _, e := range execs {
		if e.Role == "worker" {
			seenWorker = true
		}
		quadrants[[2]bool{e.Save, e.Writable}] = true
	}
	if !seenWorker {
		t.Fatal("delivered redirect calls missing worker grant cells")
	}
	for _, q := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		if !quadrants[q] {
			t.Fatalf("delivered redirect calls missing (save=%t, writable=%t) quadrant; got %v", q[0], q[1], quadrants)
		}
	}

	h := newRedirectExecHarness(t, stock.Catalog)
	t.Logf("%d redirect cells (%d no-call) map to %d distinct executions", sum.DatabaseRedirectCells, sum.DatabaseRedirectNoCalls, len(execs))
	for _, e := range execs {
		if err := h.execute(t, e); err != nil {
			t.Fatalf("delivered call %+v (from %d cells) failed execution: %v", e, sum.DatabaseRedirectCalls[e], err)
		}
	}

	// Independent Save vs SQL write authority in the real staged runtime:
	// 1. Read-only DB with ordinary output save (Save=true, Writable=false):
	//    redirecting query output to a workspace file succeeds; SQL write is refused.
	saveOnly := DatabaseRedirectExecution{ProfileID: "implement", Mode: string(api.SessionModeAgent), Tool: "command", Command: `sqlite3 -readonly "$db/visible.db" .tables > saved.txt`, VisibleCount: 1, Save: true, Writable: false}
	if err := h.execute(t, saveOnly); err != nil {
		t.Fatalf("save-only redirect on read-only DB failed: %v", err)
	}
	savedBytes, err := os.ReadFile(filepath.Join(h.fixture.Dir, "saved.txt"))
	if err != nil || len(savedBytes) == 0 {
		t.Fatalf("save-only redirect did not write saved.txt: len=%d err=%v", len(savedBytes), err)
	}
	sqlWriteOnRO := saveOnly
	sqlWriteOnRO.Command = `sqlite3 "$db/visible.db" "CREATE TABLE t(x INT)"`
	if err := h.execute(t, sqlWriteOnRO); err == nil {
		t.Fatal("SQL write succeeded on read-only database")
	}

	// 2. Writable DB without ordinary output save (Save=false, Writable=true):
	//    SQL write succeeds under a profile that denies ordinary file writes, while > redirect is refused.
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load profiles", err)
	profiles = append(profiles, sandbox.ToolProfile{
		ID:             "sql_write_no_file_save",
		Tools:          map[string]bool{"command": true},
		DenyTools:      []string{"write"},
		CommandEffects: toolcontract.AllCommandEffects(),
	})
	h.runtime.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	t.Cleanup(func() { h.runtime.Boundary.SetProfileSource(nil) })

	sqlWriteOnly := DatabaseRedirectExecution{ProfileID: "sql_write_no_file_save", Mode: string(api.SessionModeAgent), Tool: "command", Command: `sqlite3 "$db/visible.db" "CREATE TABLE t(x INT)"`, VisibleCount: 1, Save: false, Writable: true}
	if err := h.execute(t, sqlWriteOnly); err != nil {
		t.Fatalf("SQL write without file-save failed on writable DB: %v", err)
	}
	fileSaveDenied := sqlWriteOnly
	fileSaveDenied.Command = `sqlite3 -readonly "$db/visible.db" .tables > blocked.txt`
	if err := h.execute(t, fileSaveDenied); err == nil {
		t.Fatal("ordinary > redirect succeeded when write owner was denied")
	}
}

// A syntactically admitted redirect call targeting an unavailable database
// must fail execution rather than silently passing.
func TestDatabaseRedirectUnavailableTargetFailsExecution(t *testing.T) {
	stock, err := LoadStock(t.Context())
	contractcheck.FailErr(t, "LoadStock failed", err)
	h := newRedirectExecHarness(t, stock.Catalog)
	for _, tc := range []struct {
		name string
		exec DatabaseRedirectExecution
	}{
		{
			name: "missing-name",
			exec: DatabaseRedirectExecution{ProfileID: "implement", Mode: string(api.SessionModeAgent), Tool: "command", Command: `sqlite3 -readonly "$db/missing.db" .tables`, VisibleCount: 1},
		},
		{
			name: "zero-visible-databases",
			exec: DatabaseRedirectExecution{ProfileID: "implement", Mode: string(api.SessionModeAgent), Tool: "command", Command: `sqlite3 -readonly "$db/visible.db" .tables`, VisibleCount: 0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := h.execute(t, tc.exec); err == nil {
				t.Fatalf("%s: syntactically admitted call with unavailable target unexpectedly succeeded", tc.name)
			}
		})
	}
}
