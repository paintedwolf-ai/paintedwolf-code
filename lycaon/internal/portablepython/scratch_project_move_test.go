package portablepython_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestStagedPythonScratchToProjectRealDocumentMove(t *testing.T) {
	svc := newRealPortablePythonService(t)
	stockCatalog := extpackstest.StockCatalog(t)
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		Catalog:        stockCatalog,
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)

	base := t.TempDir()
	projDir := filepath.Join(base, "proj")
	scratchDir := filepath.Join(base, "scratch")
	testutil.FailErr(t, "mkdir proj", os.MkdirAll(projDir, 0o755))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))
	testutil.FailErr(t, "write scratch artifact", os.WriteFile(filepath.Join(scratchDir, "draft.txt"), []byte("FROM_SCRATCH_TO_PROJECT\n"), 0o644))

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-scratch-move",
			Agent:      "implement",
			ToolCallID: "call-scratch-move",
		},
		Source: tools.InvocationSource{
			ActiveRootID: "root-proj",
			Roots: []projectroot.RootRef{{
				ID:        "root-proj",
				Label:     "proj",
				Variable:  "proj",
				Path:      projDir,
				IsPrimary: true,
			}},
		},
		Host: tools.InvocationHost{
			SessionScratchDir: scratchDir,
		},
	}

	raw, err := rt.Registry.Run(context.Background(), "python", map[string]any{
		"code": `import os, shutil
src = os.path.join(os.environ["scratch"], "draft.txt")
dst = os.path.join(os.environ["proj"], "landed.txt")
shutil.move(src, dst)
print("MOVED_OK")`,
	}, tc)
	testutil.FailErr(t, "run staged python scratch->project move", err)
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode move response", json.Unmarshal([]byte(raw), &resp))
	if !resp.CleanCompletion || resp.ExitCode != 0 || strings.TrimSpace(resp.Stdout) != "MOVED_OK" {
		t.Fatalf("staged scratch->project move failed: %+v", resp)
	}
	got, err := os.ReadFile(filepath.Join(projDir, "landed.txt"))
	testutil.FailErr(t, "read landed.txt", err)
	if string(got) != "FROM_SCRATCH_TO_PROJECT\n" {
		t.Fatalf("landed.txt = %q, want FROM_SCRATCH_TO_PROJECT", string(got))
	}
	if _, statErr := os.Stat(filepath.Join(scratchDir, "draft.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("scratch/draft.txt should be deleted after move, err=%v", statErr)
	}
}
