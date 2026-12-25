//go:build linux || darwin

package database

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// operandReasonPrograms holds a program for each reason one command can cause.
var operandReasonPrograms = map[projectpaths.OperandReason]string{
	projectpaths.OperandArguments:    `dirname one two`,
	projectpaths.OperandExpected:     `sleep soon`,
	projectpaths.OperandEmptyOrNUL:   `cat ""`,
	projectpaths.OperandLineBreak:    "native_path -- \"name\n\"",
	projectpaths.OperandNullDevice:   `readlink /dev/null`,
	projectpaths.OperandReadOnlyFile: `printf two > locked.txt`,
}

// operandReasonPaths holds the path operation for each reason that takes
// another platform, or a folder that changes between two steps.
var operandReasonPaths = map[projectpaths.OperandReason]func(*testing.T) error{
	projectpaths.OperandNotUTF8: func(*testing.T) error {
		return projectpaths.ValidateOperand("n\xff", fspath.WindowsOperandNames())
	},
	projectpaths.OperandWindowsPath: func(*testing.T) error {
		return projectpaths.ValidateOperand(`C:name.txt`, fspath.WindowsOperandNames())
	},
	projectpaths.OperandWindowsName: func(*testing.T) error {
		return projectpaths.ValidateOperand(`folder\CON`, fspath.WindowsOperandNames())
	},
	projectpaths.OperandFolderChanged: func(t *testing.T) error {
		tc := operandContext(t)
		root := tc.Source.Roots[0].Path
		paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
		testutil.FailErr(t, "bind the folder", err)
		bound, err := paths.Bind(t.Context(), "file.txt", false)
		testutil.FailErr(t, "bind a file in it", err)
		testutil.FailErr(t, "move the folder away", os.Rename(root, root+"-moved"))
		testutil.FailErr(t, "put another in its place", os.Mkdir(root, 0700))
		_, err = bound.Open()
		return err
	},
}

func operandContext(t *testing.T) tools.ToolContext {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	testutil.FailErr(t, "create a folder", os.Mkdir(root, 0700))
	return tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: root, IsPrimary: true}}, ActiveRootID: "r1"}}
}

// Each reason an operand can be refused for comes out of a real path
// operation, and a refused command carries it to the policy that explains it.
func TestEveryOperandReasonHasARealProducer(t *testing.T) {
	for _, reason := range projectpaths.AllOperandReasonValues() {
		t.Run(string(reason), func(t *testing.T) {
			if refuse := operandReasonPaths[reason]; refuse != nil {
				if err := refuse(t); !projectpaths.RefusedFor(err, reason) {
					t.Fatalf("refused with %v", err)
				}
				return
			}
			program := operandReasonPrograms[reason]
			if program == "" {
				t.Fatal("nothing makes the host give this reason")
			}
			f := newComposedProgramFixture(t)
			testutil.FailErr(t, "write a read-only file", os.WriteFile(filepath.Join(f.Dir, "locked.txt"), nil, 0400))
			out := callComposedProgram(t, f, program)
			if out.Refusal == nil || out.Refusal.Code != policycode.CommandOperandInvalid.String() || out.Refusal.DeliveryFailure != nil || out.Refusal.Details["operand_reason"] != string(reason) {
				t.Fatalf("outcome=%+v refusal=%+v", out, out.Refusal)
			}
		})
	}
}

// A command that checks its words itself says why it refused one, like the
// commands whose grammar refuses it.
func TestCommandsSayWhyTheyRefuseAWord(t *testing.T) {
	for program, reason := range map[string]projectpaths.OperandReason{
		"sleep":                          projectpaths.OperandArguments,
		"sleep 99999999999h":             projectpaths.OperandExpected,
		"kill":                           projectpaths.OperandArguments,
		"kill -s HUP %1":                 projectpaths.OperandExpected,
		"pkill":                          projectpaths.OperandArguments,
		"pgrep '('":                      projectpaths.OperandExpected,
		"lsof -i nowhere":                projectpaths.OperandExpected,
		"curl --max-time soon localhost": projectpaths.OperandExpected,
		"head -n few x.txt":              projectpaths.OperandExpected,
		"git diff --unified=few":         projectpaths.OperandExpected,
		"mkdir -m few folder":            projectpaths.OperandExpected,
		"jq --indent few . x.json":       projectpaths.OperandExpected,
		"read 1bad <<< x":                projectpaths.OperandExpected,
		"git -C":                         projectpaths.OperandArguments,
	} {
		t.Run(program, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			out := callComposedProgram(t, f, program)
			if out.Refusal == nil || out.Refusal.Code != policycode.CommandOperandInvalid.String() || out.Refusal.DeliveryFailure != nil || out.Refusal.Details["operand_reason"] != string(reason) {
				t.Fatalf("outcome=%+v refusal=%+v", out, out.Refusal)
			}
			if expected, ok := out.Refusal.Details["reason"].(string); reason == projectpaths.OperandExpected && (!ok || expected == "") {
				t.Fatalf("does not say what was expected: %+v", out.Refusal)
			}
		})
	}
}

// The folder of the session databases has no place on disk. A command that
// needs one is refused as a database operand, with the databases' own words.
func TestDatabaseFolderHasNoPlaceOnDisk(t *testing.T) {
	f := newComposedProgramFixture(t)
	scope := workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}
	reg := &databaseRegistry{workspace.Inventory{Scope: scope, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	dir := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "storage", os.MkdirAll(dir, 0700))
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	frame, err := d.Capture(t.Context(), reg, scope)
	testutil.FailErr(t, "bind", err)
	f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = frame }

	for access, programs := range map[projectpaths.DatabaseAccess][]string{
		projectpaths.DatabaseResolve: {`cd "$db" && pwd -P`, `cd -P "$db"`},
		projectpaths.DatabaseLaunch:  {`cd "$db" && env true`},
	} {
		for _, program := range programs {
			out := callComposedProgram(t, f, program)
			if out.Refusal == nil || out.Refusal.Code != policycode.CommandDatabaseOperandProtected.String() || out.Refusal.Details[string(access)] != true {
				t.Errorf("%s: outcome=%+v refusal=%+v", program, out, out.Refusal)
			}
		}
	}

	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tools.ToolContext{Host: tools.InvocationHost{Databases: frame}}, "")
	testutil.FailErr(t, "bind the paths", err)
	for _, operand := range []string{"file:" + projectpaths.DatabaseDir(paths.ToolContext()) + "/root.db", projectpaths.DatabaseDir(paths.ToolContext()) + "/root.db"} {
		var refused *projectpaths.PathError
		if err := paths.CheckDeviceDatabase(t.Context(), []string{"sqlite3", operand}); !errors.As(err, &refused) || refused.Code != policycode.CommandDatabaseOperandProtected {
			t.Errorf("%s: %v", operand, err)
		}
	}
}
