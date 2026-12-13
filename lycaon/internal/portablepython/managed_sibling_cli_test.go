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
	testutil.FailErr(t, "mkdir main", os.MkdirAll(mainDir, 0o755))
	testutil.FailErr(t, "mkdir sib/sub", os.MkdirAll(sibSubDir, 0o755))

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

	runCommand := func(t *testing.T, cmd string, readOnly bool) (string, error) {
		t.Helper()
		return fixture.Invoke(t, context.Background(), "command", map[string]any{"command": cmd}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = "implement"
			tc.Source.ActiveRootID = "root-main"
			tc.Source.ReadOnly = readOnly
			tc.Source.Roots = []projectroot.RootRef{
				{ID: "root-main", Label: "main", Variable: "main", Path: mainDir, IsPrimary: true},
				{ID: "root-sib", Label: "sib", Variable: "sib", Path: sibDir},
			}
			return rt.Registry.Run(ctx, "command", args, tc)
		})
	}

	t.Run("managed pytest from sibling subdir keeps folder vars unexported", func(t *testing.T) {
		raw, err := runCommand(t, "cd \"$sib/sub\" && EXPORTED_TAG=from_cmd pytest -q test_sib.py", false)
		testutil.FailErr(t, "run managed pytest from sibling subdir", err)
		if !strings.Contains(raw, "1 passed") {
			t.Fatalf("managed pytest from sibling subdir did not pass: %s", raw)
		}
	})

	t.Run("managed markdown-it from sibling subdir resolves relative input", func(t *testing.T) {
		raw, err := runCommand(t, "cd \"$sib/sub\" && markdown-it doc.md", false)
		testutil.FailErr(t, "run managed markdown-it from sibling subdir", err)
		if !strings.Contains(raw, "<h1>Sibling Subdir Heading</h1>") {
			t.Fatalf("managed markdown-it from sibling subdir output = %s, want <h1>Sibling Subdir Heading</h1>", raw)
		}
	})

	t.Run("read-only managed pytest verifies cwd and refuses write", func(t *testing.T) {
		roScript := fmt.Sprintf(`import os
def test_read_only_refuses_write():
    assert os.getcwd() == %s, os.getcwd()
    print("RO_CWD_OK:" + os.getcwd(), flush=True)
    try:
        open("blocked.txt", "w").write("nope")
        print("UNEXPECTED_WRITE_OK")
    except OSError as e:
        print("RO_WRITE_DENIED:" + str(e.errno))
`, string(encodedWantSubPath))
		testutil.FailErr(t, "write test_ro_check.py", os.WriteFile(filepath.Join(sibSubDir, "test_ro_check.py"), []byte(roScript), 0o644))
		raw, err := runCommand(t, "cd \"$sib/sub\" && pytest -s -q test_ro_check.py", true)
		testutil.FailErr(t, "run read-only managed pytest in sibling subdir", err)
		if !strings.Contains(raw, "RO_CWD_OK:"+wantSubPath) {
			t.Fatalf("read-only managed pytest did not witness cwd before write in %s: %s", wantSubPath, raw)
		}
		if !strings.Contains(raw, "RO_WRITE_DENIED:") && !strings.Contains(raw, "COMMAND_EFFECT_NOT_ALLOWED") {
			t.Fatalf("read-only managed pytest did not report write denial in %s: %s", wantSubPath, raw)
		}
		if strings.Contains(raw, "UNEXPECTED_WRITE_OK") {
			t.Fatalf("read-only managed pytest unexpectedly succeeded in writing: %s", raw)
		}
		if _, statErr := os.Stat(filepath.Join(sibSubDir, "blocked.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("read-only managed pytest must not create blocked.txt (err=%v)", statErr)
		}
	})
}
