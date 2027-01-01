package settings

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestNativeWriteTargetsRequireMutationAuthority(t *testing.T) {
	project, shared := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", shared)
	path := filepath.Join(shared, "note.txt")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Files: []string{path}},
		Scope:      hitl.ActionScope{ProjectDir: project},
		Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Roots: []string{project}, WriteRoots: []string{project, shared}}},
	}
	g := &RuleApprovalGate{sources: emptySources()}
	checked := 0
	for _, name := range toolcontract.ContractNames() {
		c, _ := toolcontract.Lookup(name)
		var args map[string]any
		if c.FileChangeWhenArg != "" {
			args = map[string]any{c.FileChangeWhenArg: path}
		}
		if !toolcontract.WritesFiles(name, args) {
			continue
		}
		checked++
		action.Invocation.Tool = name
		action.Invocation.Args = args
		targets := g.declaredFileTargets(action)
		if len(targets) != 1 || !targets[0].OutsideRoots || targets[0].WithinConfinement {
			t.Errorf("%s targets = %+v", name, targets)
		}
	}
	if checked == 0 {
		t.Fatal("checked 0 file-writing tools")
	}
	action.Invocation.Args = nil
	action.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: path, Write: true}, {Path: path}}
	action.Invocation.Tool = "command"
	targets := g.declaredFileTargets(action)
	if len(targets) != 2 || targets[0].WithinConfinement || targets[1].WithinConfinement {
		t.Fatalf("mixed native targets = %+v", targets)
	}
	action.Execution.Contained.ReadRoots = []string{shared}
	targets = g.declaredFileTargets(action)
	if len(targets) != 2 || targets[0].WithinConfinement || !targets[1].WithinConfinement {
		t.Fatalf("reviewed read = %+v", targets)
	}
	action.Scope.GrantedWriteRoots = []string{shared}
	targets = g.declaredFileTargets(action)
	if len(targets) != 2 || !targets[0].WithinConfinement {
		t.Fatalf("reviewed write = %+v", targets)
	}
}

func TestDeclaredFileWritesFollowsDestinationArg(t *testing.T) {
	if toolcontract.WritesFiles("capture_page", nil) {
		t.Fatal("capture_page without download_dir reported write = true, want false")
	}
	if !toolcontract.WritesFiles("capture_page", map[string]any{"download_dir": "out"}) {
		t.Fatal("capture_page with download_dir reported write = false, want true")
	}
}

// $web/.env is a file of an attached folder and ./$web/.env one of the folder
// that carries that name. The card must tell them apart.
func TestCardNamesTheFileAFolderAddressOpens(t *testing.T) {
	project, web := t.TempDir(), t.TempDir()
	g := &RuleApprovalGate{sources: emptySources()}
	for written, want := range map[string]string{
		"$web/.env":   filepath.Join(web, ".env"),
		"@web/.env":   filepath.Join(web, ".env"),
		"./$web/.env": "./$web/.env",
	} {
		resolved := want
		if !filepath.IsAbs(want) {
			resolved = filepath.Join(project, want)
		}
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write", Files: []string{written}, ResolvedFiles: []string{resolved},
				NativePathTargets: []hitl.NativePathTarget{{Path: written, Write: true}},
			},
			Scope: hitl.ActionScope{ProjectDir: project},
		}
		targets := g.declaredFileTargets(action)
		if len(targets) != 1 {
			t.Fatalf("%s: targets %+v", written, targets)
		}
		shown := targets[0].Path
		if targets[0].ResolvedPath != "" {
			shown = targets[0].ResolvedPath
		}
		if shown != want {
			t.Errorf("%s: the card names %q, want %q", written, shown, want)
		}
	}
}
