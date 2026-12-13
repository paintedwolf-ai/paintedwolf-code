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
	testutil.FailErr(t, "mkdir main", os.MkdirAll(mainDir, 0o755))
	testutil.FailErr(t, "mkdir sib", os.MkdirAll(sibDir, 0o755))
	testutil.FailErr(t, "write test_sib.py", os.WriteFile(filepath.Join(sibDir, "test_sib.py"), []byte("import os\ndef test_cwd_is_sibling():\n    assert os.getcwd() == os.environ['sib']\n"), 0o644))
	testutil.FailErr(t, "write doc.md", os.WriteFile(filepath.Join(sibDir, "doc.md"), []byte("# Sibling Heading\n"), 0o644))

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

	t.Run("managed pytest after cd to sibling", func(t *testing.T) {
		raw, err := rt.Registry.Run(context.Background(), "command", map[string]any{
			"command": "cd \"$sib\" && pytest -q test_sib.py",
		}, tc)
		testutil.FailErr(t, "run managed pytest from sibling", err)
		if !strings.Contains(raw, "1 passed") {
			t.Fatalf("managed pytest from sibling did not pass: %s", raw)
		}
	})

	t.Run("managed markdown-it after cd to sibling", func(t *testing.T) {
		raw, err := rt.Registry.Run(context.Background(), "command", map[string]any{
			"command": "cd \"$sib\" && markdown-it doc.md",
		}, tc)
		testutil.FailErr(t, "run managed markdown-it from sibling", err)
		if !strings.Contains(raw, "<h1>Sibling Heading</h1>") {
			t.Fatalf("managed markdown-it from sibling output = %s, want <h1>Sibling Heading</h1>", raw)
		}
	})
}
