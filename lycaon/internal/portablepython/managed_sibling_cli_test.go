package portablepython_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	sibDir := filepath.Join(base, "sib")
	sibSubDir := filepath.Join(sibDir, "sub")
	testutil.FailErr(t, "mkdir main", os.MkdirAll(mainDir, 0o755))
	testutil.FailErr(t, "mkdir sib/sub", os.MkdirAll(sibSubDir, 0o755))

	wantSubPath := filepath.ToSlash(sibSubDir)
	testPy := `import os
def test_sibling_subdir_env_and_relative_input():
    assert "sib" not in os.environ, f"unexported folder variable leaked: {os.environ.get('sib')}"
    assert os.environ.get("EXPORTED_TAG") == "from_cmd"
    assert os.getcwd() == ` + "`" + wantSubPath + "`" + `.strip("` + "`" + `")
    assert open("local.txt").read().strip() == "SIB_SUB_INPUT"
`
	testPy = strings.ReplaceAll(testPy, "`", "\"")
	testutil.FailErr(t, "write main local.txt", os.WriteFile(filepath.Join(mainDir, "local.txt"), []byte("MAIN_INPUT\n"), 0o644))
	testutil.FailErr(t, "write sib/sub local.txt", os.WriteFile(filepath.Join(sibSubDir, "local.txt"), []byte("SIB_SUB_INPUT\n"), 0o644))
	testutil.FailErr(t, "write test_sib.py", os.WriteFile(filepath.Join(sibSubDir, "test_sib.py"), []byte(testPy), 0o644))
	testutil.FailErr(t, "write main doc.md", os.WriteFile(filepath.Join(mainDir, "doc.md"), []byte("# Main Heading\n"), 0o644))
	testutil.FailErr(t, "write sib/sub doc.md", os.WriteFile(filepath.Join(sibSubDir, "doc.md"), []byte("# Sibling Subdir Heading\n"), 0o644))

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-managed-sib",
			Agent:      "implement",
			ToolCallID: "call-managed-sib",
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

	t.Run("read-only managed python refuses writes in sibling subdir", func(t *testing.T) {
		roTC := tc
		roTC.Source.ReadOnly = true
		_, _ = rt.Registry.Run(context.Background(), "command", map[string]any{
			"command": "cd \"$sib/sub\" && python3 -c \"open('blocked.txt', 'w').write('nope')\"",
		}, roTC)
		if _, statErr := os.Stat(filepath.Join(sibSubDir, "blocked.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("read-only managed python must not create blocked.txt (err=%v)", statErr)
		}
	})
}
