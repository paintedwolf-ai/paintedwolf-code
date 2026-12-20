package toolhost

import (
	"fmt"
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

// TestDatabaseAuthorityMatrixParity runs the Cartesian authority matrix
// (AskMode x SourceReadOnly x ProfileMutation x PythonWrites x RootKind) on
// both the command route (databaseWrites + entry.ReadOnly/Records) and the
// Python route (pythonDatabases), asserting identical write authority per cell
// and refusal when a grant is narrowed.
func TestDatabaseAuthorityMatrixParity(t *testing.T) {
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s-matrix", Actor: "agent"},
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

	roEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "ro effects", err)
	rwEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "rw effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{ID: "prof-ro", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: roEffects},
		{ID: "prof-rw", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: rwEffects},
	})
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reachCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))

	workDir := t.TempDir()
	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: workDir},
	}

	var rwEntry, roEntry workspace.Entry
	for _, e := range frame.Entries() {
		switch e.RootID() {
		case "r-rw":
			rwEntry = e
		case "r-ro":
			roEntry = e
		}
	}

	for _, askMode := range []bool{false, true} {
		for _, srcRO := range []bool{false, true} {
			for _, profMut := range []bool{false, true} {
				for _, pyWrites := range []bool{false, true} {
					name := fmt.Sprintf("ask=%t/srcRO=%t/profMut=%t/pyW=%t", askMode, srcRO, profMut, pyWrites)
					t.Run(name, func(t *testing.T) {
						tc := tools.ToolContext{}
						tc.Identity.SessionID = "s-matrix"
						tc.Identity.Agent = "prof-ro"
						if profMut {
							tc.Identity.Agent = "prof-rw"
						}
						tc.Host.SessionScratchDir = workDir
						tc.Host.Databases = frame
						tc.Source.AskMode = askMode
						tc.Source.ReadOnly = srcRO
						tc.Source.ActiveRootID = "r-rw"
						tc.Source.ProjectSourceBranch = sourcebranch.Trunk
						tc.Source.Roots = []projectroot.RootRef{
							{ID: "r-rw", Path: workDir, IsPrimary: true},
							{ID: "r-ro", Path: workDir},
						}

						cmdCanWrite := databaseWrites(reachCtx, boundary, tc)
						wantRW := cmdCanWrite && pyWrites && !rwEntry.ReadOnly()
						wantRO := false

						fn := pythonDatabases(reachCtx, boundary, tc, roots, "python", pyWrites)
						if fn == nil {
							t.Fatal("expected pythonDatabases callback")
						}
						dbs, err := fn(reachCtx, "exec-"+name)
						testutil.FailErr(t, "open databases", err)

						if dbs.Writable[rwEntry.Name] != wantRW {
							t.Fatalf("rw root writable = %t, want %t (cmdCanWrite=%t)", dbs.Writable[rwEntry.Name], wantRW, cmdCanWrite)
						}
						if dbs.Writable[roEntry.Name] != wantRO {
							t.Fatalf("ro root writable = %t, want false", dbs.Writable[roEntry.Name])
						}
						if dbs.Writable[workspace.RecordsName] {
							t.Fatal("records.db must never be marked writable in pythonDatabases")
						}

						probe := shell.Write{RootID: rwEntry.Key, Digest: "d-matrix"}
						admitErr := dbs.AdmitWrite(reachCtx, rwEntry.Name, probe)
						if wantRW && admitErr != nil {
							t.Fatalf("expected AdmitWrite allowed for writable cell, got %v", admitErr)
						}
						if !wantRW && admitErr == nil {
							t.Fatal("expected AdmitWrite refused for read-only cell")
						}
					})
				}
			}
		}
	}
}
