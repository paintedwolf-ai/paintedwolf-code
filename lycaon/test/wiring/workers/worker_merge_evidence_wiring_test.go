package workers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// The production merge service evaluates a finished worker against its settled checks:
// when the worker ran the project's check, the preview names that check's revision;
// when the worker ran no check, evidence is unmet with no revision.
func TestOverlayPreviewEvidenceUsesWorkspaceObservations(t *testing.T) {
	setup := func(t *testing.T, name string) *workerFlow {
		t.Helper()
		return newWorkerFlow(t, name, func(dir string) {
			testutil.FailErr(t, "seed main.go", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600))
			overlayDir := filepath.Join(dir, settingsoverlay.DirName())
			testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(overlayDir, 0o755))
			testutil.FailErr(t, "write verify config", os.WriteFile(
				filepath.Join(overlayDir, "verify.yaml"), []byte("test: \"true\"\n"), 0o600,
			))
		})
	}

	t.Run("checked", func(t *testing.T) {
		f := setup(t, "merge-evidence-checked")
		verifyCall := api.ToolCall{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "verify"}}
		f.scripts.Push("implementer",
			writes("main.go", "package main\n// edited\n"),
			verifyCall,
			delivers("complete", "Edited and verified main.go."),
		)
		f.start("editor", "implementer", "Change and verify main.go.", "main.go")
		f.drain()
		r1 := f.result("editor", 1)

		raw := f.run("preview_overlay", map[string]any{"overlay_id": r1.ResultID})
		var preview tooloutput.OverlayToolResult
		testutil.FailErr(t, "decode preview", json.Unmarshal([]byte(raw), &preview))
		if preview.SourceEvidence == nil ||
			preview.SourceEvidence.Status != workercompletion.EvidenceStatusSatisfied ||
			preview.SourceEvidence.SourceRevision == "" ||
			preview.SourceEvidence.SourceRootDigest == "" {
			t.Fatalf("source evidence = %+v, want satisfied evidence with check revision", preview.SourceEvidence)
		}

		runs, err := f.h.Sessions.Manager.Verification.WorkerSourceRuns(f.ctx, f.worker("editor").Worker.ChildSessionID)
		testutil.FailErr(t, "load worker source runs", err)
		var matched bool
		for _, run := range runs {
			if run.CheckID == verifyCall.ID &&
				run.SourceRevision == preview.SourceEvidence.SourceRevision &&
				run.SourceRootDigest == preview.SourceEvidence.SourceRootDigest {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("preview revision (%q, %q) did not match verify run %q in %+v",
				preview.SourceEvidence.SourceRevision, preview.SourceEvidence.SourceRootDigest, verifyCall.ID, runs)
		}
	})

	t.Run("unchecked", func(t *testing.T) {
		f := setup(t, "merge-evidence-unchecked")
		f.scripts.Push("implementer",
			writes("main.go", "package main\n// edited\n"),
			delivers("complete", "Edited main.go."),
		)
		f.start("editor", "implementer", "Change main.go.", "main.go")
		f.drain()
		r1 := f.result("editor", 1)

		raw := f.run("preview_overlay", map[string]any{"overlay_id": r1.ResultID})
		var preview tooloutput.OverlayToolResult
		testutil.FailErr(t, "decode preview", json.Unmarshal([]byte(raw), &preview))
		if preview.SourceEvidence == nil ||
			preview.SourceEvidence.Status != workercompletion.EvidenceStatusUnmet ||
			preview.SourceEvidence.SourceRevision != "" ||
			preview.SourceEvidence.SourceRootDigest != "" {
			t.Fatalf("source evidence = %+v, want unmet evidence with no revision", preview.SourceEvidence)
		}
	})
}
