package workflow

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
)

func TestPersistToolRejectsConfirmFalse(t *testing.T) {
	p, store := testPersister(t, "sess-1")
	reg := tools.NewDefaultRegistry()
	if err := RegisterPersistTool(reg, p); err != nil {
		testutil.FailErr(t, "RegisterPersistTool failed", err)
	}
	manifest := `id: hotfix
version: 1.0.0
extends: plan@1.0.0
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: delegation_closeout_complete
`
	if err := store.Upsert(context.Background(), "sess-1", []byte(manifest), workflowdrafts.Coordinator, nil); err != nil {
		testutil.FailErr(t, "store.Upsert failed", err)
	}
	_, err := reg.Run(context.Background(), "workflow_persist", map[string]any{
		"workflow_id": "hotfix",
		"version":     "1.0.0",
		"confirm":     false,
	}, toolContext(orchestration.ProfileCoordinator, "sess-1", t.TempDir()))
	var notConfirmed *workflowcomposition.PersistNotConfirmedError
	if !errors.As(err, &notConfirmed) {
		t.Fatalf("err = %v", err)
	}
}

func toolContext(agent, sessionID, dir string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	return tools.ToolContext{Identity: tools.InvocationIdentity{Agent: agent,
		SessionID: sessionID},
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: "r1"}}
}

func TestPersistToolReviewsTheWorkflowFileBeforeItAppears(t *testing.T) {
	manifest := `id: hotfix
version: 1.0.0
extends: plan@1.0.0
trigger: /hotfix
initial_posture: spec
agents:
  - { id: plan-writer, tools: profile }
  - { id: implementer, tools: profile }
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: gates_satisfied
    gates:
      - delegation_closeout_complete
      - evidence_passed:verify
`
	refusal := errors.New("refused by review")
	for _, answer := range []error{refusal, nil} {
		p, store := testPersister(t, "sess-1")
		reg := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register persist tool", RegisterPersistTool(reg, p))
		testutil.FailErr(t, "store draft", store.Upsert(t.Context(), "sess-1", []byte(manifest), workflowdrafts.Coordinator, nil))
		dir := t.TempDir()
		target := filepath.Join(dir, settingsoverlay.DirName(), "workflows", "hotfix", "workflow.yaml")
		tctx := toolContext(orchestration.ProfileCoordinator, "sess-1", dir)
		var reviewed []tools.FileChange
		tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed = append(reviewed, changes...)
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Errorf("project changed before review: %v, %v", entries, err)
			}
			return answer
		}
		_, err := reg.Run(t.Context(), "workflow_persist", map[string]any{"workflow_id": "hotfix", "version": "1.0.0", "confirm": true}, tctx)
		if !errors.Is(err, answer) {
			t.Fatalf("persist err = %v, want %v", err, answer)
		}
		if len(reviewed) != 1 || reviewed[0].Path != target || reviewed[0].Preview.After == "" {
			t.Fatalf("reviewed = %+v, want %s once", reviewed, target)
		}
		data, readErr := os.ReadFile(target)
		if answer != nil && !errors.Is(readErr, fs.ErrNotExist) {
			t.Fatalf("refused workflow was saved: %v", readErr)
		}
		if answer == nil && string(data) != reviewed[0].Preview.After {
			t.Fatalf("saved = %q, reviewed %q, %v", data, reviewed[0].Preview.After, readErr)
		}
	}
}
