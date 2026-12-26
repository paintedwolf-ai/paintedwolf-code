package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type pathEvidence struct {
	hitl.ApprovalGate
	afterApproval            func() error
	afterReview              func() error
	mu                       sync.Mutex
	files, resolved, changes []string
}

func (p *pathEvidence) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	p.mu.Lock()
	p.files = append(p.files, action.Invocation.Files...)
	p.resolved = append(p.resolved, action.Invocation.ResolvedFiles...)
	for _, change := range action.Mutations.FileChanges {
		p.changes = append(p.changes, change.Path)
	}
	after := p.afterApproval
	p.afterApproval = nil
	if len(action.Mutations.FileChanges) > 0 && p.afterReview != nil {
		after = p.afterReview
		p.afterReview = nil
	}
	p.mu.Unlock()
	result, err := p.ApprovalGate.Evaluate(ctx, action)
	if err == nil && after != nil {
		err = after()
	}
	return result, err
}

func commandWithReview(t *testing.T) (*programtest.Fixture, *pathEvidence) {
	t.Helper()
	f := newOutputDeliveryFixture(t)
	cmd := &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Background: f.Background, Programs: f.Runtime}
	testutil.FailErr(t, "register command", f.Runtime.Registry.Register("command", cmd.Run))
	exec := f.Runtime.Executor
	services := CommandServices{commandTool: cmd}
	services.setProgramExecutor(exec)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "approval policy", err)
	gate := &pathEvidence{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	exec.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Runtime.Boundary), gate))
	exec.Approvals.SetCheckpointManager(t.Context(), nil, gate)
	t.Cleanup(func() {
		testutil.FailErr(t, "release approval resolver", exec.Approvals.ReleaseEgressResolver(t.Context()))
	})
	return f, gate
}

func invokeReviewedCommand(t *testing.T, f *programtest.Fixture, args map[string]any) (string, error) {
	t.Helper()
	return f.Invoke(t, t.Context(), "command", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Turn.TurnOfferedToolBindings = map[string]string{"command": ""}
		return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
	})
}

type activeWorker struct{ task *api.WorkerTask }

func (w activeWorker) Get(id string) (*api.WorkerTask, bool) { return w.task, w.task.ID == id }

func (w activeWorker) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := w.Get(id)
	return task, found, nil
}

func activeWriteJob(t *testing.T, job string) *workerworkspace.Service {
	t.Helper()
	coordinator := workerworkspace.New(nil, nil, nil)
	t.Cleanup(coordinator.Close)
	coordinator.SetTasks(activeWorker{&api.WorkerTask{ID: job, Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
	return coordinator
}

type redirectExample struct{ key, command, name, before, after string }

func TestWorkerCommandNames(t *testing.T) {
	for _, cwd := range []string{"", "sub ", "sub"} {
		for _, tt := range []redirectExample{
			{"trailing", "printf data > 'z '", "z ", "", "data"},
			{"leading", "printf data >> ' z'", " z", "x", "xdata"},
			{"space", "printf ok 2> ' '", " ", "", ""},
			{"input", "cat < 'z '", "z ", "from file", "from file"},
			{"plain", "printf data > 'plain'", "plain", "", "data"},
		} {
			t.Run(fmt.Sprintf("%s-%d", tt.key, len(cwd)), func(t *testing.T) {
				checkWorkerRedirect(t, tt, cwd, false, false)
			})
			if cwd == "sub " {
				t.Run("background-"+tt.key, func(t *testing.T) {
					checkWorkerRedirect(t, tt, cwd, true, false)
				})
			}
		}
	}
	t.Run("failed reservation", func(t *testing.T) {
		checkWorkerRedirect(t, redirectExample{key: "space", command: "printf ok 2> ' '", name: " "}, "", false, true)
	})
}

func commandWorker(t *testing.T, f *programtest.Fixture, refuse bool) (string, *workerworkspace.Service, *call.SQLManager) {
	t.Helper()
	branch, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve branch", err)
	calls := call.NewSQLManager(f.Database, call.StoreSessionLookup{Get: func(context.Context, string) (string, error) {
		if refuse {
			return "", call.ErrSessionNotFound
		}
		return f.Dir, nil
	}})
	coord := activeWriteJob(t, "job")
	coord.SetCalls(calls)
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, "job"
		tc.Identity.HandoffSessionID, tc.Identity.HandoffAgentID = f.Session, "job"
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = branch, testutil.CompleteBranchWorkspace{}
		tc.Source.WorkerCoord = coord
	}
	return branch, coord, calls
}

func checkWorkerRedirect(t *testing.T, tt redirectExample, cwd string, background, refuse bool) {
	t.Helper()
	f, gate := commandWithReview(t)
	branch, coord, calls := commandWorker(t, f, refuse)
	args := map[string]any{"command": tt.command}
	if cwd != "" {
		args["cwd"] = cwd
	}
	if background {
		args["command"] = tt.command + " & wait"
	}
	unchanged := []string{}
	for _, name := range []string{"", "sub", "sub "} {
		d := filepath.Join(branch, name)
		testutil.FailErr(t, "make directory", os.MkdirAll(d, 0o755))
		unchanged = append(unchanged, filepath.Join(d, "z"))
		if name != cwd {
			unchanged = append(unchanged, filepath.Join(d, tt.name))
		}
	}
	for _, path := range unchanged {
		testutil.FailErr(t, "seed sibling", os.WriteFile(path, []byte("original"), 0o644))
	}
	rel := filepath.Join(cwd, tt.name)
	dest := filepath.Join(branch, rel)
	if tt.before != "" {
		testutil.FailErr(t, "seed file", os.WriteFile(dest, []byte(tt.before), 0o644))
	}
	raw, err := invokeReviewedCommand(t, f, args)
	testutil.FailErr(t, "run command", err)
	var running command.RunningProgramResult
	if json.Unmarshal([]byte(raw), &running) == nil && running.State == api.CommandProgramStateRunning {
		_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
		testutil.FailErr(t, "wait for command", err)
		raw, err = f.Runtime.ReceiptResult(t.Context(), f.Session, running.ProgramID)
		testutil.FailErr(t, "read command receipt", err)
	}
	result := decodeProgramOutcome(t, raw)
	for _, path := range unchanged {
		if body, err := os.ReadFile(path); err != nil || string(body) != "original" {
			t.Errorf("sibling %q contains %q (%v)", path, body, err)
		}
	}
	body, readErr := os.ReadFile(dest)
	touches := coord.Touches.Paths("job")
	if refuse {
		if result.Status == 0 || !errors.Is(readErr, os.ErrNotExist) || len(touches) != 0 {
			t.Errorf("reservation failed: status=%d file=%q read=%v touches=%q", result.Status, body, readErr, touches)
		}
		return
	}
	active, err := calls.ListActiveReservations(t.Context(), f.Session)
	testutil.FailErr(t, "get reservations", err)
	if result.Status != 0 || readErr != nil || string(body) != tt.after {
		t.Errorf("command=%q cwd=%q status=%d stderr=%q contents=%q read=%v", tt.command, cwd, result.Status, result.Stderr, body, readErr)
	}
	if tt.key == "input" {
		if (!background && result.Stdout != tt.before) || len(touches) != 0 || len(active) != 0 {
			t.Errorf("input stdout=%q touches=%q reservations=%+v", result.Stdout, touches, active)
		}
		return
	}
	if !slices.Equal(touches, []string{rel}) || len(active) != 1 || active[0].Path != rel {
		t.Errorf("expected %q, touched %q reserved %+v", rel, touches, active)
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if !slices.Contains(gate.files, dest) || !slices.Contains(gate.resolved, dest) || !slices.Equal(gate.changes, []string{dest}) {
		t.Errorf("expected %q, files=%q resolved=%q changes=%q", dest, gate.files, gate.resolved, gate.changes)
	}
}
