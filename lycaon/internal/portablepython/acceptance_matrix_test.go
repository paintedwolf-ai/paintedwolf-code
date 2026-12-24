package portablepython_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestCommandPythonParityDuplicateScriptAndTempHandoff(t *testing.T) {
	imageDir := strings.TrimSpace(os.Getenv(portablepython.EnvImageDir))
	if imageDir == "" {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatal("required portable Python image directory is missing")
		}
		t.Skip("PW_PORTABLE_PYTHON_IMAGE_DIR not set; skipping actual end-to-end test")
	}
	receiptSink, err := portablepython.NewFileReceiptStore(t.TempDir())
	testutil.FailErr(t, "create FileReceiptStore", err)
	svc, err := portablepython.NewService(context.Background(), portablepython.ServiceConfig{
		ImageDir:    imageDir,
		ScratchRoot: t.TempDir(),
		ReceiptSink: receiptSink,
	})
	testutil.FailErr(t, "initialize Portable Python service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	stockCatalog := extpackstest.StockCatalog(t)
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		Catalog:        stockCatalog,
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)
	fixture := programtest.New(t, programtest.Options{})
	original := fixture.Runtime
	testutil.FailErr(t, "configure command program services", rt.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder:       fixture.Recorder,
		Blobs:          original.Blobs,
		Projector:      original.Projector,
		Progress:       original.Progress,
		Sessions:       original.Sessions,
		Provenance:     original.Provenance,
		SourceObserver: original.SourceObserver,
	}))

	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	sibDir := filepath.Join(base, "sib")
	sibSubDir := filepath.Join(sibDir, "sub")
	scratchDir := filepath.Join(base, "scratch")
	for _, d := range []string{mainDir, sibSubDir, scratchDir} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}

	// Two distinct check.py files + sibling helper module.
	testutil.FailErr(t, "write main check.py", os.WriteFile(filepath.Join(mainDir, "check.py"), []byte("print('WRONG_MAIN_CHECK')\n"), 0o644))
	testutil.FailErr(t, "write sib/sub helper.py", os.WriteFile(filepath.Join(sibSubDir, "helper.py"), []byte("TAG = 'SIB_HELPER_OK'\n"), 0o644))
	testutil.FailErr(t, "write sib/sub check.py", os.WriteFile(filepath.Join(sibSubDir, "check.py"), []byte(
		"import os, sys, helper\nprint('SIB_CHECK', helper.TAG, sys.argv[1:], os.getcwd())\n",
	), 0o644))

	runTool := func(t *testing.T, toolName string, args map[string]any, activeID, workerBranch string) string {
		t.Helper()
		raw, err := fixture.Invoke(t, context.Background(), toolName, args, func(ctx context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = "implement"
			tc.Host.SessionScratchDir = scratchDir
			tc.Source.ActiveRootID = activeID
			tc.Source.Roots = []projectroot.RootRef{
				{ID: "root-main", Label: "main", Variable: "main", Path: mainDir, IsPrimary: true},
				{ID: "root-sib", Label: "sib", Variable: "sib", Path: sibDir},
			}
			if workerBranch != "" {
				tc.Identity.WorkerJobID = "worker-job-1"
				tc.Source.WorkerBranchRoot = workerBranch
				tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
			}
			return rt.Registry.Run(ctx, toolName, a, tc)
		})
		testutil.FailErr(t, "invoke "+toolName, err)
		return raw
	}

	extractStdout := func(t *testing.T, raw string) string {
		t.Helper()
		var obj struct {
			Stdout string `json:"stdout"`
		}
		testutil.FailErr(t, "decode stdout JSON", json.Unmarshal([]byte(raw), &obj))
		return strings.TrimSpace(obj.Stdout)
	}

	t.Run("real command pwd matches Python os.getcwd for active nonprimary and explicit cwds", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			activeID string
			cwd      string
			wantDir  string
		}{
			{"active_nonprimary_default", "root-sib", "", sibDir},
			{"var_subdir", "root-main", "$sib/sub", sibSubDir},
			{"label_subdir", "root-main", "@sib/sub", sibSubDir},
			{"absolute", "root-main", sibSubDir, sibSubDir},
		} {
			cmdArgs := map[string]any{"command": "pwd"}
			pyArgs := map[string]any{"code": "import os; print(os.getcwd())"}
			if tc.cwd != "" {
				cmdArgs["cwd"] = tc.cwd
				pyArgs["cwd"] = tc.cwd
			}
			cmdPwd := extractStdout(t, runTool(t, "command", cmdArgs, tc.activeID, ""))
			pyCwd := extractStdout(t, runTool(t, "python", pyArgs, tc.activeID, ""))
			want := filepath.ToSlash(tc.wantDir)
			if filepath.ToSlash(cmdPwd) != want || filepath.ToSlash(pyCwd) != want {
				t.Fatalf("%s: command pwd=%q python getcwd=%q, want %q", tc.name, cmdPwd, pyCwd, want)
			}
		}
	})

	t.Run("multi-root worker default pwd matches Python os.getcwd on branch view", func(t *testing.T) {
		verifyMultiRootWorkerBranchParity(t, base, mainDir, sibDir, runTool, extractStdout)
	})

	t.Run("duplicate check.py selects sibling subdir script with helper import and argv", func(t *testing.T) {
		verifyDuplicateScriptAndRecord(t, sibSubDir, receiptSink, runTool, extractStdout)
	})

	t.Run("python writes untracked TMPDIR file and later command reads it", func(t *testing.T) {
		pyRaw := runTool(t, "python", map[string]any{
			"code": `import os
p = os.path.join(os.environ["TMPDIR"], "py_handoff.tmp")
with open(p, "w") as f:
    f.write("TEMP_HANDOFF_OK")
print(os.environ["TMPDIR"], os.environ["TMP"], os.environ["TEMP"])
`,
		}, "root-main", "")
		pyOut := extractStdout(t, pyRaw)
		wantTmp := filepath.ToSlash(filepath.Join(scratchDir, ".tmp"))
		if pyOut != wantTmp+" "+wantTmp+" "+wantTmp {
			t.Fatalf("python TMPDIR/TMP/TEMP = %q, want %q thrice", pyOut, wantTmp)
		}
		cmdRaw := runTool(t, "command", map[string]any{
			"command": `cat "$TMPDIR/py_handoff.tmp"`,
		}, "root-main", "")
		if got := extractStdout(t, cmdRaw); got != "TEMP_HANDOFF_OK" {
			t.Fatalf("later command reading Python TMPDIR file = %q, want TEMP_HANDOFF_OK", got)
		}
	})
}

func verifyDuplicateScriptAndRecord(
	t *testing.T,
	sibSubDir string,
	receiptSink *portablepython.FileReceiptStore,
	runTool func(*testing.T, string, map[string]any, string, string) string,
	extractStdout func(*testing.T, string) string,
) {
	t.Helper()
	raw := runTool(t, "python", map[string]any{
		"cwd":    "$sib/sub",
		"script": "check.py",
		"args":   []any{"alpha", "beta"},
	}, "root-main", "")
	out := extractStdout(t, raw)
	if !strings.Contains(out, "SIB_CHECK SIB_HELPER_OK ['alpha', 'beta']") || !strings.Contains(out, filepath.ToSlash(sibSubDir)) {
		t.Fatalf("unexpected duplicate-script output: %q (raw=%s)", out, raw)
	}
	sum := sha256.Sum256([]byte("check.py"))
	wantSHA := hex.EncodeToString(sum[:])
	execs, loadErr := receiptSink.LoadExecutions()
	testutil.FailErr(t, "LoadExecutions", loadErr)
	found := false
	for _, rec := range execs {
		if rec.SubmittedSource == "check.py" && rec.SubmittedSourceSHA256 == wantSHA {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected ExecutionRecord with SubmittedSource=%q and SubmittedSourceSHA256=%q, got %+v", "check.py", wantSHA, execs)
	}
}

func verifyMultiRootWorkerBranchParity(
	t *testing.T,
	base, mainDir, sibDir string,
	runTool func(*testing.T, string, map[string]any, string, string) string,
	extractStdout func(*testing.T, string) string,
) {
	t.Helper()
	branchDir := filepath.Join(base, "worker-branch")
	testutil.FailErr(t, "mkdir worker branch", os.MkdirAll(branchDir, 0o755))
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchDir), workspace.JobMeta{
		Roots: []workspace.JobMetaRoot{
			{ID: "root-main", Label: "main", Path: mainDir, IsPrimary: true},
			{ID: "root-sib", Label: "sib", Path: sibDir},
		},
	}))
	probeTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "worker-job-1"},
		Source: tools.InvocationSource{
			ActiveRootID:     "root-main",
			WorkerBranchRoot: branchDir,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{},
			Roots: []projectroot.RootRef{
				{ID: "root-main", Label: "main", Variable: "main", Path: mainDir, IsPrimary: true},
				{ID: "root-sib", Label: "sib", Variable: "sib", Path: sibDir},
			},
		},
	}
	seeded := projectpaths.FolderVariables(probeTC)
	for _, dir := range seeded {
		testutil.FailErr(t, "mkdir worker root "+dir, os.MkdirAll(dir, 0o755))
	}
	for _, tc := range []struct {
		name     string
		activeID string
		wantDir  string
	}{
		{"primary_active", "root-main", seeded["main"]},
		{"nonprimary_active", "root-sib", seeded["sib"]},
	} {
		cmdPwd := extractStdout(t, runTool(t, "command", map[string]any{"command": "pwd"}, tc.activeID, branchDir))
		pyCwd := extractStdout(t, runTool(t, "python", map[string]any{"code": "import os; print(os.getcwd())"}, tc.activeID, branchDir))
		want := filepath.ToSlash(tc.wantDir)
		if filepath.ToSlash(cmdPwd) != want || filepath.ToSlash(pyCwd) != want {
			t.Fatalf("multi-root worker (%s): command pwd=%q python getcwd=%q, want %q", tc.name, cmdPwd, pyCwd, want)
		}
	}
}
