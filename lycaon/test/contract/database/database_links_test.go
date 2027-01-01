package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type approvingCheckpointManager struct {
	hitl.CheckpointManager
	mu       sync.Mutex
	requests int
}

func (m *approvingCheckpointManager) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	m.requests++
	m.mu.Unlock()
	return &hitl.CheckpointResponse{
		CheckpointID: "approve-once",
		Status:       api.CheckpointStatusApproved,
		ResolvedBy:   authzledger.ResolvedByHuman,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: "allow_once"},
	}, nil
}

func (m *approvingCheckpointManager) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: checkpointID,
		Status:       api.CheckpointStatusApproved,
		ResolvedBy:   authzledger.ResolvedByHuman,
		Result:       &hitl.DecisionResult{Approved: true, OptionID: "allow_once"},
	}, nil
}

func (*approvingCheckpointManager) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (*approvingCheckpointManager) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func (m *approvingCheckpointManager) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests
}

type approvingWriteRootGate struct {
	mu       sync.Mutex
	requests int
	grants   []pathgrant.Path
}

func (*approvingWriteRootGate) ReviewPathRefusals(context.Context, command.PathRefusalReview) []confine.AccessReview {
	return nil
}

func (g *approvingWriteRootGate) Authorize(_ context.Context, in command.SandboxWriteRootAsk) (command.SandboxWriteRootResult, error) {
	grant := pathgrant.Path{Path: pathgrant.Canonical(in.ProposedWriteRoot), Access: pathgrant.AccessWrite}
	g.mu.Lock()
	g.requests++
	g.grants = append(g.grants, grant)
	g.mu.Unlock()
	return command.SandboxWriteRootResult{
		Authorized: true,
		Access:     &grant,
	}, nil
}

func (g *approvingWriteRootGate) PathGrants(string, string) []pathgrant.Path {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]pathgrant.Path(nil), g.grants...)
}

func (*approvingWriteRootGate) AuthorizeRead(_ context.Context, _ command.SandboxReadPathAsk) (command.SandboxReadPathResult, error) {
	return command.SandboxReadPathResult{Authorized: true}, nil
}

func (*approvingWriteRootGate) SessionReadPaths(context.Context, string, string) []string { return nil }
func (*approvingWriteRootGate) SessionWriteRoots(context.Context, string, string) []string {
	return nil
}

func (g *approvingWriteRootGate) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requests
}

func TestDatabaseLinkAdmission(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	dir := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "directory", os.MkdirAll(dir, 0700))
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = frame }
	seeded := callComposedProgram(t, f, `sqlite3 "$db/root.db" "CREATE TABLE invoices AS SELECT 30 AS total"`)
	if seeded.Status != 0 || seeded.CompletedEffects != 1 {
		t.Fatalf("missing seed %+v", seeded)
	}
	image := filepath.Join(dir, frame.Entries()[0].Key+".sqlite")
	retired := filepath.Join(filepath.Dir(dir), "retired", "old.sqlite")
	testutil.FailErr(t, "retired directory", os.Mkdir(filepath.Dir(retired), 0700))
	testutil.FailErr(t, "retired image", os.WriteFile(retired, []byte("retired investigation"), 0600))
	launches := func() int {
		var n int
		testutil.FailErr(t, "launch receipts", f.Database.QueryRowContext(ctx, "SELECT count(*) FROM invocation_program_executions WHERE native_command='external'").Scan(&n))
		return n
	}
	gate := new(observedDatabaseGate)
	approver := new(approvingCheckpointManager)
	writeGate := new(approvingWriteRootGate)
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	f.Host.Executor.Approvals.SetCheckpointManager(ctx, approver, gate)
	f.Host.Executor.Boundary.SetPathGrantsSource(writeGate.PathGrants)
	f.Host.Commands.SetSandboxWriteRootGate(writeGate)
	// Ordinary writable control outside the project root proves the approval
	// path is live and can grant ordinary writes, so protected refusals below
	// cannot be masked by a missing approval service.
	outsideTarget := filepath.Join(t.TempDir(), "approved-outside.txt")
	if got := callComposedProgram(t, f, fmt.Sprintf("printf approved > '%s'", outsideTarget)); got.Status != 0 {
		t.Fatalf("ordinary outside-root write control failed: %+v", got)
	}
	if data, err := os.ReadFile(outsideTarget); err != nil || string(data) != "approved" {
		t.Fatalf("ordinary outside-root write control content=%q err=%v", data, err)
	}
	if writeGate.count() == 0 && approver.count() == 0 {
		t.Fatal("ordinary outside-root write control bypassed approval path")
	}
	// A missing ordinary path retains device ownership. The external program
	// can be absent or subject to its existing device policy.
	fresh := filepath.Join(f.Dir, "fresh.db")
	count := launches()
	result := callComposedProgram(t, f, `sqlite3 ./fresh.db "CREATE TABLE device_only AS SELECT 1 AS i"`)
	if launches() != count+1 {
		t.Fatalf("ordinary creation lost device dispatch: %+v", result)
	}
	for _, st := range gate.take() {
		if st.SessionDatabase() {
			t.Fatal("device inherited local detection")
		}
	}
	if result.Status == 0 {
		check := callComposedProgram(t, f, `sqlite3 -readonly ./fresh.db "SELECT i FROM device_only"`)
		if check.Status != 0 || check.Stdout != "1\n" {
			t.Fatalf("ordinary creation %+v", check)
		}
		if stat, err := os.Stat(fresh); err != nil || stat.Size() == 0 {
			t.Fatal("ordinary database absent", err)
		}
	}
	t.Logf("device create program=%s status=%d launches=%d", result.ProgramID, result.Status, launches()-count)
	for _, root := range []struct{ name, path string }{{"project", f.Dir}, {"scratch", f.ScratchDir}} {
		ordinary := filepath.Join(root.path, "ordinary")
		testutil.FailErr(t, "unrelated file", os.WriteFile(ordinary, []byte("ordinary"), 0600))
		work := frame.LinkChecks()
		for range 3 {
			if got := callComposedProgram(t, f, fmt.Sprintf("cat '%s'", ordinary)); got.Status != 0 || got.Stdout != "ordinary" {
				t.Fatalf("ordinary %+v", got)
			}
		}
		if frame.LinkChecks() != work {
			t.Fatal("single-link reads scanned private entries")
		}
		for _, kind := range []string{"hardlink", "ledger", "retired", "symlink", "parent"} {
			t.Run(root.name+"/"+kind, func(t *testing.T) {
				alias := filepath.Join(root.path, "linked")
				target := image
				link := os.Link
				if kind == "symlink" || kind == "parent" {
					link = os.Symlink
				}
				if kind == "ledger" {
					target = filepath.Join(dir, "bindings.sqlite")
				}
				if kind == "retired" {
					target = retired
				}
				if err := link(ordinary, alias); err != nil {
					if runtime.GOOS == "windows" && (kind == "symlink" || kind == "parent") && errors.Is(err, os.ErrPermission) {
						t.Skip("OS denied symbolic link capability")
					}
					testutil.FailErr(t, "link failed", err)
				}
				if runtime.GOOS != "windows" || kind != "symlink" && kind != "parent" {
					if got := callComposedProgram(t, f, fmt.Sprintf("cat '%s'", alias)); got.Status != 0 || got.Stdout != "ordinary" {
						t.Fatalf("ordinary link %+v", got)
					}
				}
				testutil.FailErr(t, "unlink control", os.Remove(alias))
				original, err := os.ReadFile(target)
				testutil.FailErr(t, "original", err)
				operand := alias
				if kind == "parent" {
					testutil.FailErr(t, "linked parent", link(dir, alias))
					operand = filepath.Join(alias, filepath.Base(target))
				} else {
					testutil.FailErr(t, "link", link(target, alias))
				}
				defer os.Remove(alias)
				prior := launches()
				// Any operation that reaches private storage through a link is
				// refused as a private path. A link that leaves the root escapes first.
				for _, probe := range []struct {
					name, script string
					code         policycode.Code
				}{{"read", "cat '%s'", policycode.CommandDatabasePrivatePath}, {"bounded-read", "head -c 12 '%s'", policycode.CommandDatabasePrivatePath}, {"sqlite", "sqlite3 -readonly '%s' 'select 1'", policycode.CommandDatabasePrivatePath}, {"write", "printf damaged > '%s'", policycode.CommandDatabasePrivatePath}} {
					raw, err := f.Call(t, ctx, fmt.Sprintf(probe.script, operand))
					var out command.ProgramOutcome
					if err != nil {
						reject := toolrejection.AsToolReject(err)
						if reject == nil || (reject.Code != policycode.SurveyPathEscape && reject.Code != probe.code) {
							t.Fatalf("%s unrelated refusal %T %v", probe.name, err, err)
						}
					} else {
						testutil.FailErr(t, "settlement", json.Unmarshal([]byte(raw), &out))
						t.Logf("%s status=%d stop=%s children=%d", probe.name, out.Status, out.StopCode, out.ExecutedChildren)
						if out.Status == 0 || out.Stdout != "" || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 || out.StopCode != probe.code.String() && out.StopCode != policycode.SurveyPathEscape.String() {
							t.Errorf("%s unexpected outcome status=%d stop=%s", probe.name, out.Status, out.StopCode)
						}
					}
					if launches() != prior {
						t.Fatalf("%s launched a process", probe.name)
					}
					current, err := os.ReadFile(target)
					if err != nil || !bytes.Equal(current, original) {
						t.Fatalf("%s altered protected storage", probe.name)
					}
				}
			})
		}
	}
}
