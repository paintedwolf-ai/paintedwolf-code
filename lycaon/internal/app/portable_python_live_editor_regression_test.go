package app

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// newLivePython runs Python programs in an app over files, whose text the
// editor owns, and returns their folder. Programs may write the named paths.
func newLivePython(t *testing.T, files map[string]string, writable ...string) (string, func(callID, code string) portablepython.ToolResponse) {
	t.Helper()
	ctx := t.Context()
	cfgDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "app-python-editor-reg.db")
	mcpOverride := filepath.Join(t.TempDir(), "mcp-override.yaml")

	useStagedPythonImageInTestApp(t)
	t.Setenv(configdir.EnvConfigDir, cfgDir)
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "py-api-reopen-token")
	stagePythonFixtureWritePaths(t, writable...)
	configtest.Overlay(t, map[config.Rel]string{
		config.DistroMCP: "providers:\n  - id: svca\n    command: \"true\"\n    args: []\n    enabled: false\n",
	})

	wsDir := t.TempDir()
	wsDir, err := filepath.EvalSymlinks(wsDir)
	testutil.FailErr(t, "eval symlinks wsDir", err)
	for name, content := range files {
		path := filepath.Join(wsDir, filepath.FromSlash(name))
		testutil.FailErr(t, "mkdir for "+name, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "seed "+name, os.WriteFile(path, []byte(content), 0o644))
	}

	cfg := configuration.Config{
		DBPath:                    dbPath,
		ListenAddr:                "127.0.0.1:0",
		ConfigRoot:                configlayout.FindModuleRoot(),
		TestMCPConnector:          &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"svca": {{Name: "do"}}}},
		TestMCPGlobalOverridePath: mcpOverride,
	}
	appInst, err := Build(ctx, cfg)
	testutil.FailErr(t, "app.Build", err)
	t.Cleanup(func() { _ = appInst.Close() })

	ts := httptest.NewServer(appInst.Server)
	t.Cleanup(ts.Close)

	proj := mustCreateProjectHTTP(t, ts.URL, wsDir)
	sess := mustCreateBuildSessionHTTP(t, ts.URL, proj.ID)
	rootID := proj.Roots[0].ID

	if _, binErr := documentcore.Binary(); binErr != nil {
		t.Skipf("pw-document-core not configured (%v); run through ./task or set LYCAON_DOCUMENT_CORE_BINARY", binErr)
	}
	editorDocs := appInst.Server.Sources.Workspace.Watch.EditorDocuments

	mkTC := func(callID string) tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:     proj.ID,
				SessionID:     sess.ID,
				RootSessionID: sess.ID,
				Agent:         "coordinator",
				UserTurn:      1,
				ToolCallID:    callID,
			},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
				ProjectSourceBranch: sourcebranch.Trunk,
				ActiveRootID:        rootID,
				SourceLedger:        appInst.Server.Sources.Workspace.SourceLedger,
				EditorDocuments:     editorDocumentsAdapter{service: editorDocs},
				Roots: []projectroot.RootRef{{
					ID:    rootID,
					Label: "main",
					Path:  wsDir,
				}},
			},
		}
	}

	return wsDir, func(callID, code string) portablepython.ToolResponse {
		t.Helper()
		raw, err := appInst.ToolRegistry.Run(ctx, "python", map[string]any{
			"code": code,
		}, mkTC(callID))
		testutil.FailErr(t, "execute python "+callID, err)
		var resp portablepython.ToolResponse
		testutil.FailErr(t, "decode tool response "+callID, json.Unmarshal([]byte(raw), &resp))
		if resp.ExitCode != 0 || !resp.CleanCompletion {
			t.Fatalf("%s failed: exit=%d clean=%v stderr=%q settlement=%+v", callID, resp.ExitCode, resp.CleanCompletion, resp.Stderr, resp.Settlement)
		}
		if resp.Settlement != nil && !resp.Settlement.CleanCompletion {
			t.Fatalf("%s settlement not clean: %+v", callID, resp.Settlement)
		}
		return resp
	}
}

// TestPortablePythonLiveEditorSubdirectoryAndExistingFileEdit reproduces two
// real-session regressions uncovered during live-agent qualification:
//  1. HostDocumentStore called EditorBridge.CaptureDraft (which invokes
//     editordoc.Service.OpenText) BEFORE os.Lstat, causing directory stat and
//     nested file opens (src, tests, before/uv.lock) to fail with EISDIR.
//  2. toolhost.editorDocumentsBridge.PublishDraft omitted OperationID on
//     tools.EditorDocumentEdit, causing editordoc.ApplyAgentEdits to reject
//     every edit to an existing text file with ErrOperationConflict.
func TestPortablePythonLiveEditorSubdirectoryAndExistingFileEdit(t *testing.T) {
	wsDir, runPy := newLivePython(t, map[string]string{
		"src/calc.py":        "def add(a, b):\n    return a - b\n",
		"tests/test_calc.py": "assert True\n",
		"before/uv.lock":     "version = 1\n",
		"before/train-host/requirements-cuda.txt": "torch==2.5.1\n",
	}, "inventory.csv", "src/calc.py")

	// 1. Subdirectory stat, glob, and nested file reads must succeed without EISDIR.
	resp1 := runPy("call-subdirs", `
import glob, os
assert os.path.exists("src") and os.path.isdir("src"), "src must exist as dir"
assert os.path.exists("tests") and os.path.isdir("tests"), "tests must exist as dir"
files = sorted(glob.glob("src/*.py") + glob.glob("tests/*.py"))
assert files == ["src/calc.py", "tests/test_calc.py"], f"unexpected files: {files}"
with open("before/uv.lock") as f:
    lock = f.read().strip()
with open("before/train-host/requirements-cuda.txt") as f:
    req = f.read().strip()
assert lock == "version = 1", lock
assert req == "torch==2.5.1", req
with open("inventory.csv", "w") as f:
    f.write("path,lines\n")
    for p in files:
        with open(p) as sf:
            f.write(f"{p},{sum(1 for _ in sf)}\n")
print("OK_SUBDIRS")
`)
	if !strings.Contains(resp1.Stdout, "OK_SUBDIRS") {
		t.Fatalf("unexpected stdout: %q", resp1.Stdout)
	}
	invBytes, err := os.ReadFile(filepath.Join(wsDir, "inventory.csv"))
	testutil.FailErr(t, "read inventory.csv", err)
	if string(invBytes) != "path,lines\nsrc/calc.py,2\ntests/test_calc.py,1\n" {
		t.Fatalf("unexpected inventory.csv: %q", string(invBytes))
	}

	// 2. Overwriting an EXISTING text file (inventory.csv) and editing an EXISTING
	// subdirectory text file (src/calc.py) via live EditorDocuments must succeed cleanly.
	resp2 := runPy("call-edit-existing", `
with open("inventory.csv", "w") as f:
    f.write("path,lines\nsrc/calc.py,2\ntests/test_calc.py,1\n# updated\n")
with open("src/calc.py", "r") as f:
    src = f.read()
with open("src/calc.py", "w") as f:
    f.write(src.replace("return a - b", "return a + b"))
print("OK_EDIT_EXISTING")
`)
	if !strings.Contains(resp2.Stdout, "OK_EDIT_EXISTING") {
		t.Fatalf("unexpected stdout: %q", resp2.Stdout)
	}
	calcBytes, err := os.ReadFile(filepath.Join(wsDir, "src", "calc.py"))
	testutil.FailErr(t, "read src/calc.py", err)
	if !strings.Contains(string(calcBytes), "return a + b") {
		t.Fatalf("src/calc.py edit did not persist: %q", string(calcBytes))
	}
	invBytes2, err := os.ReadFile(filepath.Join(wsDir, "inventory.csv"))
	testutil.FailErr(t, "read updated inventory.csv", err)
	if !strings.Contains(string(invBytes2), "# updated") {
		t.Fatalf("inventory.csv overwrite did not persist: %q", string(invBytes2))
	}

	// 3. Metadata-only os.utime on an open clean editor document settles through
	//    the live editordoc.Service without error and updates disk mtime.
	resp3 := runPy("call-utime-clean-editor", `
import os
os.utime("src/calc.py", ns=(1700000000_000000000, 1700000200_000000000))
print("OK_UTIME_CLEAN_EDITOR")
`)
	if !strings.Contains(resp3.Stdout, "OK_UTIME_CLEAN_EDITOR") {
		t.Fatalf("unexpected stdout: %q", resp3.Stdout)
	}
	calcInfo, err := os.Stat(filepath.Join(wsDir, "src", "calc.py"))
	testutil.FailErr(t, "stat src/calc.py after utime", err)
	if calcInfo.ModTime().Unix() != 1700000200 {
		t.Fatalf("src/calc.py mtime = %d, want 1700000200", calcInfo.ModTime().Unix())
	}
}

// A program reads and writes the bytes of a file the editor owns, as it would
// those of any other file.
func TestPythonReadsAndWritesTheBytesOfOpenFiles(t *testing.T) {
	const before, after = "name: old\r\nnote: Grüße 😀\nlast: 1\r\n", "name: new\nnote: Grüße 😀\r\nlast: 1\n"
	seed, want := map[string]string{}, map[string]string{}
	var names []string
	var code strings.Builder
	for _, from := range testutil.SelfIdentifyingTextEncodings() {
		for _, to := range testutil.SelfIdentifyingTextEncodings() {
			name := from + "-" + to + ".txt"
			names = append(names, name)
			seed[name], want[name] = string(testutil.EncodeTextFixture(t, before, from)), string(testutil.EncodeTextFixture(t, after, to))
			fmt.Fprintf(&code, `
with open(%[1]q, "rb") as f:
    data = f.read()
if data.hex() != "%[2]x":
    print("%[1]s was read as", data)
with open(%[1]q, "wb") as f:
    f.write(bytes.fromhex("%[3]x"))
`, name, seed[name], want[name])
		}
	}
	dir, run := newLivePython(t, seed, names...)
	if out := run("call-bytes", code.String()).Stdout; out != "" {
		t.Error(out)
	}
	for _, name := range names {
		got, err := os.ReadFile(filepath.Join(dir, name))
		testutil.FailErr(t, "read "+name, err)
		if string(got) != want[name] {
			t.Errorf("%s holds %q, want %q", name, got, want[name])
		}
	}
}
