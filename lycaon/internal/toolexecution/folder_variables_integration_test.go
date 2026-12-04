package toolexecution

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestInspectionArgsFolderVariablesAndDetectionReach(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	apiDir := filepath.Join(base, "api")
	scratchDir := filepath.Join(base, "scratch")
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))

	b := &Boundary{}
	var baseTC tools.ToolContext
	baseTC.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "api", Variable: "api", Path: apiDir, IsPrimary: true}}
	baseTC.Source.ActiveRootID = "r1"
	baseTC.Host.SessionScratchDir = scratchDir

	writeRoots := []string{apiDir, scratchDir}

	// All three tool entry points resolve folder variables for pre-run readers
	// without mutating the executable command source.
	for _, toolName := range []string{"command", "verify", "terminal_open"} {
		tc := baseTC
		orig := map[string]any{"command": `rm -rf "$api/build"`}
		execArgs, err := b.expandCommandOperands(t.Context(), toolName, "default", orig, &tc)
		testutil.FailErr(t, "expand "+toolName, err)
		if execArgs["command"] != orig["command"] {
			t.Fatalf("%s executable command mutated: got %q want %q", toolName, execArgs["command"], orig["command"])
		}
		inspectArgs := b.inspectionArgsForFolderVariables(t.Context(), toolName, execArgs, tc)
		wantCmd := `rm -rf "` + apiDir + `/build"`
		if inspectArgs["command"] != wantCmd {
			t.Fatalf("%s inspection command = %q, want %q", toolName, inspectArgs["command"], wantCmd)
		}
	}

	// Pipeline array form is also resolved for pre-run readers.
	pipeOrig := map[string]any{"pipeline": []any{`cat "$api/go.mod"`, `wc -l`}}
	pipeInspect := b.inspectionArgsForFolderVariables(t.Context(), "command", pipeOrig, baseTC)
	gotPipe, ok := pipeInspect["pipeline"].([]any)
	if !ok || len(gotPipe) != 2 || gotPipe[0] != `cat "`+apiDir+`/go.mod"` || gotPipe[1] != "wc -l" {
		t.Fatalf("pipeline inspection = %#v", pipeInspect["pipeline"])
	}

	// Changed IFS preserves executable source untouched and leaves unquoted $api unproven.
	ifsOrig := map[string]any{"command": `IFS=/; echo $api`}
	ifsExec, err := b.expandCommandOperands(t.Context(), "command", "default", ifsOrig, &baseTC)
	testutil.FailErr(t, "expand IFS command", err)
	if ifsExec["command"] != ifsOrig["command"] {
		t.Fatalf("IFS command executable mutated: %q", ifsExec["command"])
	}
	ifsInspect := b.inspectionArgsForFolderVariables(t.Context(), "command", ifsExec, baseTC)
	if ifsInspect["command"] != ifsOrig["command"] {
		t.Fatalf("IFS unquoted command should not substitute: %q", ifsInspect["command"])
	}

	// Detection pack local vs unproven cases from acceptance-plan.md.
	localCmds := []string{
		`rm -rf "$scratch/tmp"`,
		`rm -rf "$api/build"`,
		`chmod 600 "$api/x"`,
		`git -C "$api" clean -fd`,
	}
	for _, cmd := range localCmds {
		inspectArgs := b.inspectionArgsForFolderVariables(t.Context(), "command", map[string]any{"command": cmd}, baseTC)
		reach := detectionpack.ResolveEffectReach("command", inspectArgs, apiDir, writeRoots)
		if reach != detectionpack.EffectReachLocal {
			t.Fatalf("command %q (inspection %q) EffectReach = %q, want %q", cmd, inspectArgs["command"], reach, detectionpack.EffectReachLocal)
		}
	}

	unprovenCmds := []string{
		`api=/; rm -rf "$api/build"`,
		`eval 'api=/'; rm -rf "$api/build"`,
	}
	for _, cmd := range unprovenCmds {
		inspectArgs := b.inspectionArgsForFolderVariables(t.Context(), "command", map[string]any{"command": cmd}, baseTC)
		if inspectArgs["command"] != cmd {
			t.Fatalf("expected written/eval command %q to remain unchanged, got %q", cmd, inspectArgs["command"])
		}
		reach := detectionpack.ResolveEffectReach("command", inspectArgs, apiDir, writeRoots)
		if reach == detectionpack.EffectReachLocal {
			t.Fatalf("command %q must not be proven local", cmd)
		}
	}
}

func TestApprovalPathPreservesLiteralDollarFilenameOutsideCwdAndPythonScript(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dashDir := filepath.Join(base, "dash")
	apiDir := filepath.Join(base, "api")
	literalDir := filepath.Join(dashDir, "$api")
	literalFile := filepath.Join(literalDir, "notes.txt")
	testutil.FailErr(t, "mkdir literal $api", os.MkdirAll(literalDir, 0o755))
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "write literal file", os.WriteFile(literalFile, []byte("literal\n"), 0o644))

	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-dash", Label: "dash", Variable: "dash", Path: dashDir, IsPrimary: true},
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
	}
	tc.Source.ActiveRootID = "r-dash"

	// Generic structured path fields and socket paths keep literal "$api/notes.txt"
	// faithful to actual execution under the active root.
	approvalAbs, err := tools.ApprovalFilePath(tc, "$api/notes.txt")
	testutil.FailErr(t, "ApprovalFilePath literal $api/notes.txt", err)
	execResolved, err := projectpaths.ResolveRead(t.Context(), nil, tc, "$api/notes.txt")
	testutil.FailErr(t, "ResolveRead literal $api/notes.txt", err)
	if approvalAbs != execResolved.Abs || approvalAbs != literalFile {
		t.Fatalf("literal $api/notes.txt mismatch: approval=%q exec=%q want=%q", approvalAbs, execResolved.Abs, literalFile)
	}
	reviewed := ResolvedApprovalFiles("read", map[string]any{"path": "$api/notes.txt"}, tc)
	wantCanon := fspath.CanonicalPath(literalFile)
	if len(reviewed) != 1 || reviewed[0] != wantCanon {
		t.Fatalf("ResolvedApprovalFiles literal $api/notes.txt = %v, want [%q]", reviewed, wantCanon)
	}
	if sock := tools.SocketArgPath(tc, "$api/notes.txt"); sock != literalFile {
		t.Fatalf("SocketArgPath literal $api/notes.txt = %q, want %q", sock, literalFile)
	}

	// Only cwd and python script expand leading $name via ApprovalFolderVariablePath.
	scriptAbs, err := tools.ApprovalFolderVariablePath(tc, "$api/tools/check.py")
	testutil.FailErr(t, "ApprovalFolderVariablePath python script", err)
	if want := filepath.Join(apiDir, "tools", "check.py"); scriptAbs != want {
		t.Fatalf("ApprovalFolderVariablePath($api/tools/check.py) = %q, want %q", scriptAbs, want)
	}
}
