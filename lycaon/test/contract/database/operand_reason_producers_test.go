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
	"github.com/lycaon/lycaon/internal/toolcontract"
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
				err := refuse(t)
				if refusal, ok := errors.AsType[*projectpaths.PathError](err); !ok || refusal.Reason != reason {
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
		"sleep":              projectpaths.OperandArguments,
		"sleep 99999999999h": projectpaths.OperandExpected,
		"kill":               projectpaths.OperandArguments,
		"kill -s HUP %1":     projectpaths.OperandExpected,
		"pkill":              projectpaths.OperandArguments,
		"pgrep '('":          projectpaths.OperandExpected,
		"lsof -i nowhere":    projectpaths.OperandExpected,
		"head -n few x.txt":  projectpaths.OperandExpected,
		"read 1bad <<< x":    projectpaths.OperandExpected,
		"git -C":             projectpaths.OperandExpected,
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

// A command refused by the argv binder carries its declared catalog form in
// expected_form, distinct from a command's own usage self-check.
func TestBinderOperandRefusalCarriesCatalogArgvForm(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command language catalog", err)
	wantArgv := ""
	for _, spec := range catalog.Commands {
		if spec.Name == "head" {
			wantArgv = spec.Argv
			break
		}
	}
	if wantArgv == "" || wantArgv == "head" {
		t.Fatalf("catalog head argv = %q, want declared form beyond bare name", wantArgv)
	}

	f := newComposedProgramFixture(t)
	out := callComposedProgram(t, f, "head -n")
	if out.Refusal == nil || out.Refusal.Code != policycode.CommandOperandInvalid.String() || out.Refusal.DeliveryFailure != nil {
		t.Fatalf("head -n outcome=%+v refusal=%+v", out, out.Refusal)
	}
	// A missing option value names what was expected, as every value refusal does.
	if out.Refusal.Details["command"] != "head" || out.Refusal.Details["operand_reason"] != string(projectpaths.OperandExpected) {
		t.Fatalf("head -n refusal details = %+v", out.Refusal.Details)
	}
	if gotForm, _ := out.Refusal.Details["expected_form"].(string); gotForm != wantArgv {
		t.Fatalf("head -n expected_form = %q, want catalog argv %q", gotForm, wantArgv)
	}
	if word, _ := out.Refusal.Details["word"].(string); word != "-n" {
		t.Fatalf("head -n refused word = %q, want -n", word)
	}

	// Self-check usage refusal control: dirname validates its own operand count
	// rather than hitting the missing-option-value binder path.
	dirnameOut := callComposedProgram(t, f, "dirname one two")
	if dirnameOut.Refusal == nil || dirnameOut.Refusal.Code != policycode.CommandOperandInvalid.String() || dirnameOut.Refusal.DeliveryFailure != nil {
		t.Fatalf("dirname one two outcome=%+v refusal=%+v", dirnameOut, dirnameOut.Refusal)
	}
	if dirnameOut.Refusal.Details["command"] != "dirname" || dirnameOut.Refusal.Details["operand_reason"] != string(projectpaths.OperandArguments) {
		t.Fatalf("dirname one two refusal details = %+v", dirnameOut.Refusal.Details)
	}
	if gotForm, _ := dirnameOut.Refusal.Details["expected_form"].(string); gotForm == "" || gotForm == "dirname" {
		t.Fatalf("dirname one two expected_form = %q, want non-bare usage form", gotForm)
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
