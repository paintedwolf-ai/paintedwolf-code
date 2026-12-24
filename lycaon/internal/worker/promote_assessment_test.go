package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteExcludesUnchangedSiblingPath(t *testing.T) {
	ctx := context.Background()
	primary := t.TempDir()
	overlay := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-main")

	mustWrite := func(root, rel, content string) {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "MkdirAll "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "WriteFile "+rel, os.WriteFile(abs, []byte(content), 0o644))
	}

	const (
		mainNew        = "import arcade\n\nclass Game:\n    pass\n"
		constantsFixed = "SCREEN_WIDTH = 1200\nSCREEN_HEIGHT = 900\nFPS = 60\n"
		constantsStale = "SCREEN_WIDTH = 1200\nSCREEN_HEIGHT = 900\n"
	)

	mustWrite(primary, "space_pacifism/constants.py", constantsStale)
	mustWrite(overlay, "space_pacifism/constants.py", constantsStale)
	baseline := testbaseline.Capture(t, "root", overlay)

	mustWrite(overlay, "space_pacifism/main.py", mainNew)
	mustWrite(primary, "space_pacifism/constants.py", constantsFixed)

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"space_pacifism/main.py"}}

	task := &api.WorkerTask{
		AgentType:             "implementer",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         overlay,
		ChildSessionID:        "child-1",
		Scope:                 &scope,
		WorkspaceBaselinePath: baseline,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)

	deps := ChangeReportDeps{
		Messages: func(context.Context, string) ([]api.Message, error) {
			return []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "write", Args: map[string]any{"path": "space_pacifism/main.py"}}}},
				{Role: api.MessageRoleTool, Content: `{"ok":true}`},
			}, nil
		},
	}

	report := BuildChangeReport(ctx, *task, deps)
	if len(report.ChangedPaths) != 1 || report.ChangedPaths[0] != "space_pacifism/main.py" {
		t.Fatalf("ChangedPaths = %v, want [space_pacifism/main.py]", report.ChangedPaths)
	}

	assessment, err := AssessPromotePaths3Way(ctx, nil, ChatResults{SessionID: "sess"}, task, report.ChangedPaths)
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(assessment.Conflicts) != 0 {
		t.Fatalf("expected no conflicts, got %+v", assessment.Conflicts)
	}
	if len(assessment.CleanPaths) != 1 || assessment.CleanPaths[0] != "space_pacifism/main.py" {
		t.Fatalf("CleanPaths = %v, want [space_pacifism/main.py]", assessment.CleanPaths)
	}
}

// Missing branches cannot erase unchanged primary content.
func TestAssessPromotePaths3WayMissingBranchDoesNotZeroPrimary(t *testing.T) {
	primary := t.TempDir()
	branchRoot := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-missing")
	baseBody := "package main\n\nfunc main() {}\n"
	testutil.FailErr(t, "WriteFile primary", os.WriteFile(filepath.Join(primary, "main.go"), []byte(baseBody), 0o644))

	baseline := map[string]testbaseline.File{
		"main.go": {Content: baseBody},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)

	task := &api.WorkerTask{
		ID:                    "job-missing",
		ParentSessionID:       "sess-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         branchRoot,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}

	got, err := AssessPromotePaths3Way(context.Background(), nil, ChatResults{SessionID: "sess-1"}, task, []string{"main.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(got.Conflicts) != 0 {
		t.Fatalf("conflicts=%v want none (noop)", got.Conflicts)
	}
	if len(got.CleanPaths) != 1 || got.CleanPaths[0] != "main.go" {
		t.Fatalf("clean=%v", got.CleanPaths)
	}
	if len(got.MergeResults) != 0 {
		t.Fatalf("must not write merge content for missing branch, got %+v", got.MergeResults)
	}

	after, err := os.ReadFile(filepath.Join(primary, "main.go"))
	testutil.FailErr(t, "ReadFile primary", err)
	if string(after) != baseBody {
		t.Fatalf("primary mutated=%q want unchanged", after)
	}
}

func TestAssessPromotePaths3WayMissingBranchConflictsWhenPrimaryMoved(t *testing.T) {
	primary := t.TempDir()
	branchRoot := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-missing")
	baseBody := "base\n"
	primaryBody := "primary moved\n"
	testutil.FailErr(t, "WriteFile primary", os.WriteFile(filepath.Join(primary, "a.go"), []byte(primaryBody), 0o644))

	baseline := map[string]testbaseline.File{
		"a.go": {Content: baseBody},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)

	task := &api.WorkerTask{
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         branchRoot,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}},
		WorkspaceBaselinePath: raw,
	}

	got, err := AssessPromotePaths3Way(context.Background(), nil, ChatResults{SessionID: "sess"}, task, []string{"a.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(got.Conflicts) != 1 {
		t.Fatalf("conflicts=%v want one", got.Conflicts)
	}
	if got.Conflicts[0].Reason != api.WorkerPromoteReasonBranchMissing {
		t.Fatalf("reason=%q want %q", got.Conflicts[0].Reason, api.WorkerPromoteReasonBranchMissing)
	}
}
