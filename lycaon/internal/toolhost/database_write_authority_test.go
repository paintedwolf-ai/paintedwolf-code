package toolhost

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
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

func TestPythonDatabasesAdmitWrite(t *testing.T) {
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s1", Actor: "implement"},
		Roots: []workspace.Root{
			{ID: "r-rw", Label: "writable", Authority: "v1", Visible: true},
			{ID: "r-ro", Label: "readonly", Authority: "v1", Visible: true, ReadOnly: true},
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
	tc.Source.ActiveRootID = "r-rw"
	tc.Source.ProjectSourceBranch = sourcebranch.Trunk
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-rw", Path: workDir, IsPrimary: true},
		{ID: "r-ro", Path: workDir},
	}

	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: workDir},
	}
	fn := pythonDatabases(reachCtx, boundary, tc, roots, "python", true)
	if fn == nil {
		t.Fatal("expected pythonDatabases callback")
	}
	dbs, err := fn(reachCtx, "exec-admit-1")
	testutil.FailErr(t, "open databases", err)
	if dbs.OperationID != "exec-admit-1" || dbs.AdmitWrite == nil {
		t.Fatalf("unexpected Databases metadata: op=%q admit=%v", dbs.OperationID, dbs.AdmitWrite != nil)
	}

	var rwEntry, roEntry workspace.Entry
	for _, e := range frame.Entries() {
		if e.RootID() == "r-rw" {
			rwEntry = e
		}
		if e.RootID() == "r-ro" {
			roEntry = e
		}
	}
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
