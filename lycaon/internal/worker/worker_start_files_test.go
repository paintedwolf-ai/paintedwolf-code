package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestWorkerStartRefusesMissingFileAndNamesScratch(t *testing.T) {
	f := newRowsFixture(t)
	scratchDir := t.TempDir()
	otherRoot := t.TempDir()
	testutil.FailErr(t, "write scratch file", os.WriteFile(filepath.Join(scratchDir, "seating.md"), []byte("seats"), 0o644))
	testutil.FailErr(t, "write other root file", os.WriteFile(filepath.Join(otherRoot, "spec.md"), []byte("spec"), 0o644))
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(f.root, "present.go"), []byte("package main"), 0o644))

	prepareWithFiles := func(files []any) error {
		tc := f.toolContext("missing-file")
		tc.Host.SessionScratchDir = scratchDir
		tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "docs-id", Label: "docs", Path: otherRoot})
		preparer := WorkerRowPreparer{Rows: f.rows, Tool: tc}
		row := workerRequest(t, "workers.insert", recordrelations.WriteRequest{
			Op:       recordrelations.RequestInsert,
			Position: 1,
			Values: rowOf(t, map[string]any{
				"name":       "reader",
				"agent_type": "repo-researcher",
				"scope":      map[string]any{"mode": "read"},
				"files":      files,
				"brief":      map[string]any{"goal": "Read the file", "done_when": []any{"File read"}},
			}),
		})
		_, err := preparer.prepare(t.Context(), recordcommits.Commit{SessionID: "coord", OperationID: "op", Position: 1}, row, nil)
		return err
	}

	t.Run("missing_in_project_found_in_scratch", func(t *testing.T) {
		err := prepareWithFiles([]any{"seating.md"})
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
			t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "$scratch") || !strings.Contains(reason, "$scratch/seating.md") {
			t.Fatalf("reason = %q, want $scratch/seating.md named", reason)
		}
	})

	t.Run("missing_in_project_found_in_other_root", func(t *testing.T) {
		err := prepareWithFiles([]any{"spec.md"})
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
			t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "@docs/spec.md") {
			t.Fatalf("reason = %q, want @docs/spec.md named", reason)
		}
	})

	t.Run("missing_everywhere", func(t *testing.T) {
		err := prepareWithFiles([]any{"nowhere.md"})
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "files" {
			t.Fatalf("got %v, want TOOL_ARGS_INVALID at files", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "does not exist in the project") {
			t.Fatalf("reason = %q, want missing file message", reason)
		}
	})

	t.Run("present_in_project_accepted", func(t *testing.T) {
		testutil.FailErr(t, "prepare with existing project file", prepareWithFiles([]any{"present.go"}))
	})

	t.Run("scratch_handover_path_accepted", func(t *testing.T) {
		testutil.FailErr(t, "prepare with $scratch path", prepareWithFiles([]any{"$scratch/seating.md"}))
	})
}
