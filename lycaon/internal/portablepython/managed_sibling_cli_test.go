package portablepython_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestManagedPytestAndMarkdownItFromSiblingAfterCD(t *testing.T) {
	svc := newRealPortablePythonService(t)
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
	outputDir := filepath.Join(base, "output")
	testutil.FailErr(t, "mkdir main", os.MkdirAll(mainDir, 0o755))
	testutil.FailErr(t, "mkdir sib/sub", os.MkdirAll(sibSubDir, 0o755))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))
	testutil.FailErr(t, "mkdir output", os.MkdirAll(outputDir, 0o755))

	wantSubPath := filepath.ToSlash(sibSubDir)
	encodedWantSubPath, err := json.Marshal(wantSubPath)
	testutil.FailErr(t, "json marshal wantSubPath", err)

	testPy := fmt.Sprintf(`import os
def test_sibling_subdir_env_and_relative_input():
    assert "sib" not in os.environ, f"unexported folder variable leaked: {os.environ.get('sib')}"
    assert os.environ.get("EXPORTED_TAG") == "from_cmd"
    assert os.getcwd() == %s, f"cwd={os.getcwd()!r}"
    assert open("local.txt").read().strip() == "SIB_SUB_INPUT"
`, string(encodedWantSubPath))

	testutil.FailErr(t, "write main local.txt", os.WriteFile(filepath.Join(mainDir, "local.txt"), []byte("MAIN_INPUT\n"), 0o644))
	testutil.FailErr(t, "write sib/sub local.txt", os.WriteFile(filepath.Join(sibSubDir, "local.txt"), []byte("SIB_SUB_INPUT\n"), 0o644))
	testutil.FailErr(t, "write test_sib.py", os.WriteFile(filepath.Join(sibSubDir, "test_sib.py"), []byte(testPy), 0o644))
	testutil.FailErr(t, "write main doc.md", os.WriteFile(filepath.Join(mainDir, "doc.md"), []byte("# Main Heading\n"), 0o644))
	testutil.FailErr(t, "write sib/sub doc.md", os.WriteFile(filepath.Join(sibSubDir, "doc.md"), []byte("# Sibling Subdir Heading\n"), 0o644))

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:  "proj-managed-sib",
			SessionID:  "sess-managed-sib",
			Agent:      "implement",
			ToolCallID: "call-managed-sib",
		},
		Host: tools.InvocationHost{
			SessionScratchDir: scratchDir,
			SessionOutputDir:  outputDir,
		},
		Source: tools.InvocationSource{
			ActiveRootID: "root-main",
			Roots: []projectroot.RootRef{
				{ID: "root-main", Label: "main", Variable: "main", Path: mainDir, IsPrimary: true},
				{ID: "root-sib", Label: "sib", Variable: "sib", Path: sibDir},
			},
		},
	}

	t.Run("managed pytest from sibling subdir keeps folder vars unexported", func(t *testing.T) {
		raw, err := rt.Registry.Run(context.Background(), "command", map[string]any{
			"command": "cd \"$sib/sub\" && EXPORTED_TAG=from_cmd pytest -q test_sib.py",
		}, tc)
		testutil.FailErr(t, "run managed pytest from sibling subdir", err)
		if !strings.Contains(raw, "1 passed") {
			t.Fatalf("managed pytest from sibling subdir did not pass: %s", raw)
		}
	})

	t.Run("managed markdown-it from sibling subdir resolves relative input", func(t *testing.T) {
		raw, err := rt.Registry.Run(context.Background(), "command", map[string]any{
			"command": "cd \"$sib/sub\" && markdown-it doc.md",
		}, tc)
		testutil.FailErr(t, "run managed markdown-it from sibling subdir", err)
		if !strings.Contains(raw, "<h1>Sibling Subdir Heading</h1>") {
			t.Fatalf("managed markdown-it from sibling subdir output = %s, want <h1>Sibling Subdir Heading</h1>", raw)
		}
	})

	t.Run("read-only managed python verifies cwd and refuses write", func(t *testing.T) {
		roTC := tc
		roTC.Source.ReadOnly = true
		roScript := fmt.Sprintf(`import os
assert os.getcwd() == %s, os.getcwd()
try:
    open("blocked.txt", "w").write("nope")
    print("UNEXPECTED_WRITE_OK")
except OSError as e:
    print("RO_WRITE_DENIED:" + str(e.errno))
`, string(encodedWantSubPath))
		testutil.FailErr(t, "write ro_check.py", os.WriteFile(filepath.Join(sibSubDir, "ro_check.py"), []byte(roScript), 0o644))
		raw, err := rt.Registry.Run(context.Background(), "command", map[string]any{
			"command": "cd \"$sib/sub\" && python3 ro_check.py",
		}, roTC)
		testutil.FailErr(t, "run read-only managed python in sibling subdir", err)
		if !strings.Contains(raw, "RO_WRITE_DENIED:") && !strings.Contains(raw, "COMMAND_EFFECT_NOT_ALLOWED") {
			t.Fatalf("read-only managed python did not report write denial in %s: %s", wantSubPath, raw)
		}
		if strings.Contains(raw, "UNEXPECTED_WRITE_OK") {
			t.Fatalf("read-only managed python unexpectedly succeeded in writing: %s", raw)
		}
		if _, statErr := os.Stat(filepath.Join(sibSubDir, "blocked.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("read-only managed python must not create blocked.txt (err=%v)", statErr)
		}
	})
}
