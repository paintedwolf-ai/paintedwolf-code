package portablepython_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

func assertCrossFolderPublishOrder(
	t *testing.T,
	settlement *pythonruntime.SettlementReport,
	dstRootID, dstRel string,
	wantBytes int64,
	srcRootID, srcRel string,
) {
	t.Helper()
	if settlement == nil || !settlement.CleanCompletion {
		t.Fatalf("expected clean settlement, got %+v", settlement)
	}
	dstIdx, srcIdx := -1, -1
	for i, ch := range settlement.Published {
		if ch.Target.RootID == dstRootID && ch.Target.RelPath == dstRel &&
			(ch.Operation == "create" || ch.Operation == "write") && ch.BytesWritten == wantBytes {
			if dstIdx < 0 {
				dstIdx = i
			}
		}
		if ch.Target.RootID == srcRootID && ch.Target.RelPath == srcRel && ch.Operation == "delete" {
			if srcIdx < 0 {
				srcIdx = i
			}
		}
	}
	if dstIdx < 0 || srcIdx < 0 || dstIdx >= srcIdx {
		t.Fatalf("expected destination %s/%s (%d bytes) published before source delete %s/%s; got published=%+v",
			dstRootID, dstRel, wantBytes, srcRootID, srcRel, settlement.Published)
	}
}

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
	outputDir := filepath.Join(base, "output")
	testutil.FailErr(t, "mkdir proj", os.MkdirAll(projDir, 0o755))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))
	testutil.FailErr(t, "mkdir output", os.MkdirAll(outputDir, 0o755))

	const payload = "FROM_SCRATCH_TO_PROJECT\n"
	const outputPayload = "OUTPUT_ARTIFACT_BYTES\n"
	testutil.FailErr(t, "write scratch artifact", os.WriteFile(filepath.Join(scratchDir, "draft.txt"), []byte(payload), 0o644))
	testutil.FailErr(t, "write output artifact", os.WriteFile(filepath.Join(outputDir, "report.txt"), []byte(outputPayload), 0o644))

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
			SessionOutputDir:  outputDir,
		},
	}

	// Leg 1: forward move from $scratch to project root with settlement order proof.
	raw, err := rt.Registry.Run(context.Background(), "python", map[string]any{
		"code": `import os, shutil
src = os.path.join(os.environ["scratch"], "draft.txt")
dst = os.path.join(os.environ["proj"], "landed.txt")
shutil.move(src, dst)
print("MOVED_FORWARD_OK")`,
	}, tc)
	testutil.FailErr(t, "run staged python scratch->project move", err)
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode forward move response", json.Unmarshal([]byte(raw), &resp))
	if !resp.CleanCompletion || resp.ExitCode != 0 || strings.TrimSpace(resp.Stdout) != "MOVED_FORWARD_OK" {
		t.Fatalf("staged scratch->project move failed: %+v", resp)
	}
	assertCrossFolderPublishOrder(t, resp.Settlement, "root-proj", "landed.txt", int64(len(payload)), projectroot.VirtualScratchLabel, "draft.txt")
	got, err := os.ReadFile(filepath.Join(projDir, "landed.txt"))
	testutil.FailErr(t, "read landed.txt", err)
	if string(got) != payload {
		t.Fatalf("landed.txt = %q, want %q", string(got), payload)
	}
	if _, statErr := os.Stat(filepath.Join(scratchDir, "draft.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("scratch/draft.txt should be deleted after forward move, err=%v", statErr)
	}

	// Leg 2: reverse move from project root back to $scratch with settlement order proof.
	// Another session's provider may issue the same call ID. It is a new call.
	tc.Identity.SessionID = "sess-scratch-move-back"
	rawBack, err := rt.Registry.Run(context.Background(), "python", map[string]any{
		"code": `import os, shutil
src = os.path.join(os.environ["proj"], "landed.txt")
dst = os.path.join(os.environ["scratch"], "returned.txt")
shutil.move(src, dst)
print("MOVED_BACK_OK")`,
	}, tc)
	testutil.FailErr(t, "run staged python project->scratch move", err)
	var respBack portablepython.ToolResponse
	testutil.FailErr(t, "decode reverse move response", json.Unmarshal([]byte(rawBack), &respBack))
	if !respBack.CleanCompletion || respBack.ExitCode != 0 || strings.TrimSpace(respBack.Stdout) != "MOVED_BACK_OK" {
		t.Fatalf("staged project->scratch move failed: %+v", respBack)
	}
	assertCrossFolderPublishOrder(t, respBack.Settlement, projectroot.VirtualScratchLabel, "returned.txt", int64(len(payload)), "root-proj", "landed.txt")
	gotBack, err := os.ReadFile(filepath.Join(scratchDir, "returned.txt"))
	testutil.FailErr(t, "read returned.txt", err)
	if string(gotBack) != payload {
		t.Fatalf("returned.txt = %q, want %q", string(gotBack), payload)
	}
	if _, statErr := os.Stat(filepath.Join(projDir, "landed.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("proj/landed.txt should be deleted after reverse move, err=%v", statErr)
	}

	// Leg 3: $output read/copy succeeds and mutating $output is refused.
	tc.Identity.ToolCallID = "call-output-copy"
	rawCopy, err := rt.Registry.Run(context.Background(), "python", map[string]any{
		"code": `import os, shutil
src = os.path.join(os.environ["output"], "report.txt")
dst = os.path.join(os.environ["proj"], "copied_output.txt")
shutil.copyfile(src, dst)
print("COPIED_OUTPUT_OK")`,
	}, tc)
	testutil.FailErr(t, "run staged python output->project copy", err)
	var respCopy portablepython.ToolResponse
	testutil.FailErr(t, "decode output copy response", json.Unmarshal([]byte(rawCopy), &respCopy))
	if !respCopy.CleanCompletion || respCopy.ExitCode != 0 || strings.TrimSpace(respCopy.Stdout) != "COPIED_OUTPUT_OK" {
		t.Fatalf("staged output->project copy failed: %+v", respCopy)
	}
	gotCopy, err := os.ReadFile(filepath.Join(projDir, "copied_output.txt"))
	testutil.FailErr(t, "read copied_output.txt", err)
	if string(gotCopy) != outputPayload {
		t.Fatalf("copied_output.txt = %q, want %q", string(gotCopy), outputPayload)
	}

	tc.Identity.ToolCallID = "call-output-mutation"
	rawMut, err := rt.Registry.Run(context.Background(), "python", map[string]any{
		"code": `import os
try:
    open(os.path.join(os.environ["output"], "mutated.txt"), "w").write("nope")
    print("UNEXPECTED_OUTPUT_WRITE")
except OSError as e:
    print("OUTPUT_WRITE_DENIED:" + str(e.errno))`,
	}, tc)
	testutil.FailErr(t, "run staged python output mutation check", err)
	var respMut portablepython.ToolResponse
	testutil.FailErr(t, "decode output mutation response", json.Unmarshal([]byte(rawMut), &respMut))
	deniedInGuest := respMut.CleanCompletion && respMut.ExitCode == 0 && strings.Contains(respMut.Stdout, "OUTPUT_WRITE_DENIED:")
	stoppedByPolicy := !respMut.CleanCompletion && respMut.Stop != nil && respMut.Stop.Code == policycode.CommandEffectNotAllowed
	if (!deniedInGuest && !stoppedByPolicy) || strings.Contains(respMut.Stdout, "UNEXPECTED_OUTPUT_WRITE") {
		t.Fatalf("expected $output write refusal, got %+v", respMut)
	}
	if _, statErr := os.Stat(filepath.Join(outputDir, "mutated.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("output/mutated.txt must not exist after refusal, err=%v", statErr)
	}
}
