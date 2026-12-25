package toolhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// Database write authority, shared by the command and Python staging, holds
// only when no source restriction applies and the profile allows mutation.
func TestDatabaseWriteAuthority(t *testing.T) {
	for _, missing := range []string{"none", "ask", "source-read-only", "mutation", "profile"} {
		t.Run(missing, func(t *testing.T) {
			classes := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
			if missing != "mutation" {
				classes = append(classes, toolcontract.CommandMutation)
			}
			effects, err := toolcontract.NewCommandEffects(classes...)
			testutil.FailErr(t, "effects", err)
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"command": true}, CommandEffects: effects}})
			var tc tools.ToolContext
			tc.Identity.Agent = "implement"
			if missing == "profile" {
				tc.Identity.Agent = "unknown"
			}
			tc.Source.AskMode = missing == "ask"
			tc.Source.ReadOnly = missing == "source-read-only"
			if got := databaseWrites(t.Context(), boundary, tc); got != (missing == "none") {
				t.Fatalf("write authority %t", got)
			}
		})
	}
}

type pythonWriteFixture struct {
	ctx      context.Context
	registry *databaseRegistry
	frame    *workspace.Frame
	open     func(context.Context, string) portablepython.Databases
	entries  map[string]workspace.Entry
}

// newPythonWriteFixture offers Python two writable roots and one read-only
// root under a profile that allows database changes.
func newPythonWriteFixture(t *testing.T) pythonWriteFixture {
	t.Helper()
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s1", Actor: "implement"},
		Roots: []workspace.Root{
			{ID: "r-rw", Label: "writable", Authority: "v1", Visible: true},
			{ID: "r-ro", Label: "readonly", Authority: "v1", Visible: true, ReadOnly: true},
			{ID: "r-rw2", Label: "second", Authority: "v1", Visible: true},
		},
	}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare private dir", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)

	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "effects", err)
	profile := sandbox.ToolProfile{
		ID:             "implement",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: effects,
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reachCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))

	workDir := t.TempDir()
	tc := tools.ToolContext{}
	tc.Identity.SessionID = "s1"
	tc.Identity.Agent = "implement"
	tc.Host.SessionScratchDir = workDir
	tc.Host.Databases = frame
	tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	tc.Source.ActiveRootID = "r-rw"
	tc.Source.ProjectSourceBranch = sourcebranch.Trunk
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-rw", Path: workDir, IsPrimary: true},
		{ID: "r-ro", Path: workDir},
		{ID: "r-rw2", Path: workDir},
	}

	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: workDir},
		{ID: "r-rw2", Dir: workDir},
	}
	fn := pythonDatabases(reachCtx, boundary, tc, roots, "python", true)
	if fn == nil {
		t.Fatal("expected pythonDatabases callback")
	}
	fx := pythonWriteFixture{ctx: reachCtx, registry: reg, frame: frame, open: fn, entries: map[string]workspace.Entry{}}
	for _, e := range frame.Entries() {
		fx.entries[e.RootID()] = e
	}
	return fx
}

func TestPythonDatabasesAdmitWrite(t *testing.T) {
	fx := newPythonWriteFixture(t)
	reachCtx, reg := fx.ctx, fx.registry
	dbs := fx.open(reachCtx, "exec-admit-1")
	testutil.FailErr(t, "open databases", dbs.Fault)
	if dbs.OperationID != "exec-admit-1" || dbs.AdmitWrite == nil {
		t.Fatalf("unexpected Databases metadata: op=%q admit=%v", dbs.OperationID, dbs.AdmitWrite != nil)
	}

	rwEntry, roEntry := fx.entries["r-rw"], fx.entries["r-ro"]
	if rwEntry.Name == "" || roEntry.Name == "" {
		t.Fatalf("missing expected entries: rw=%+v ro=%+v", rwEntry, roEntry)
	}

	// Refuses unknown root, read-only root, mismatched RootID, and empty Digest.
	for _, tcCase := range []struct {
		name string
		root string
		w    shell.Write
	}{
		{name: "unknown_root", root: "missing.db", w: shell.Write{RootID: rwEntry.Key, Digest: "d1"}},
		{name: "readonly_root", root: roEntry.Name, w: shell.Write{RootID: roEntry.Key, Digest: "d1"}},
		{name: "wrong_root_id", root: rwEntry.Name, w: shell.Write{RootID: "other", Digest: "d1"}},
		{name: "empty_digest", root: rwEntry.Name, w: shell.Write{RootID: rwEntry.Key}},
	} {
		if err := dbs.AdmitWrite(reachCtx, tcCase.root, tcCase.w); !errors.Is(err, workspace.ErrUnavailable) {
			t.Fatalf("%s: expected ErrUnavailable, got %v", tcCase.name, err)
		}
	}

	// Admits a valid write on the writable root and reuses the cached gate.
	validWrite := shell.Write{RootID: rwEntry.Key, Digest: "sha256:valid"}
	testutil.FailErr(t, "admit valid write", dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite))
	testutil.FailErr(t, "admit cached gate", dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite))

	// Refuses after frame authority is invalidated.
	reg.Roots[0].Authority = "v2"
	if err := dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite); err == nil {
		t.Fatal("expected refusal after root authority changed")
	}
}

// Approving a change asks for the program to run again, which is a new
// execution. The approval must fit that run once, for that exact change, and
// survive a run in which another database still needed a person.
func TestPythonApprovalAcrossExecutions(t *testing.T) {
	fx := newPythonWriteFixture(t)
	execution := 0
	run := func(writes ...shell.Write) error {
		execution++
		dbs := fx.open(fx.ctx, fmt.Sprintf("execution-%d", execution))
		testutil.FailErr(t, "open databases", dbs.Fault)
		defer dbs.Close()
		for _, w := range writes {
			for _, e := range fx.entries {
				if e.Key != w.RootID {
					continue
				}
				if err := dbs.AdmitWrite(fx.ctx, e.Name, w); err != nil {
					dbs.RestoreApprovals(fx.ctx)
					return err
				}
			}
		}
		return nil
	}
	change := func(root, digest string) shell.Write {
		return shell.Write{RootID: fx.entries[root].Key, Digest: digest, Generation: 1, Destructive: true, Objects: []string{"t"}, Effects: map[string]schema.WriteEffect{"t": schema.EffectUpdate}}
	}
	approve := func(root string) {
		t.Helper()
		e := fx.entries[root]
		pending, err := fx.frame.PendingWrites(fx.ctx, e, 1, nil)
		testutil.FailErr(t, "pending", err)
		if len(pending) != 1 {
			t.Fatalf("%d requests for one change", len(pending))
		}
		_, err = fx.frame.DecideWrite(fx.ctx, e, 1, pending[0].ID, pending[0].Digest, true, nil)
		testutil.FailErr(t, "approve", err)
	}
	waits := func(when string, err error) {
		t.Helper()
		if !errors.Is(err, shell.ErrReviewPending) {
			t.Fatalf("%s: %v, want a request for approval", when, err)
		}
	}
	first, second := change("r-rw", "one"), change("r-rw2", "two")
	waits("first run", run(first, second))
	waits("same change before a decision", run(first, second))
	approve("r-rw")
	waits("second database", run(first, second))
	approve("r-rw2")
	testutil.FailErr(t, "both approved", run(first, second))
	waits("replay", run(first))
	approve("r-rw")
	waits("another change", run(change("r-rw", "other")))
	testutil.FailErr(t, "approved change after another was refused", run(first))
}

// TestPythonValidatesConsumedRoots detaches one root of several: work that
// used it loses its authority, and work that did not keeps its own.
func TestPythonValidatesConsumedRoots(t *testing.T) {
	fx := newPythonWriteFixture(t)
	dbs := fx.open(fx.ctx, "exec-consumed")
	testutil.FailErr(t, "open databases", dbs.Fault)
	defer dbs.Close()
	kept, lost := fx.entries["r-rw"].Name, fx.entries["r-rw2"].Name
	testutil.FailErr(t, "both attached", dbs.Validate(fx.ctx, kept, lost))
	var roots []workspace.Root
	for _, root := range fx.registry.Roots {
		if root.ID != "r-rw2" {
			roots = append(roots, root)
		}
	}
	fx.registry.Roots = roots
	testutil.FailErr(t, "nothing used yet", dbs.Validate(fx.ctx))
	testutil.FailErr(t, "unrelated root detached", dbs.Validate(fx.ctx, kept))
	for _, used := range [][]string{{lost}, {kept, lost}, {"unknown.db"}} {
		if dbs.Validate(fx.ctx, used...) == nil {
			t.Fatalf("%v kept its authority", used)
		}
	}
}
