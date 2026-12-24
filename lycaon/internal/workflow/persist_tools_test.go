package workflow

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

func TestPersistToolSavesOnlyWhatItsReviewAdmits(t *testing.T) {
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
	for _, tc := range []struct {
		name   string
		answer error
		// moved is what another writer saves while the first review waits.
		moved string
		// before lists the file each expected review replaces.
		before []string
	}{
		{name: "refused", answer: refusal, before: []string{""}},
		{name: "admitted", before: []string{""}},
		{name: "moved during the review", moved: "someone else's workflow\n", before: []string{"", "someone else's workflow\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, store := testPersister(t, "sess-1")
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register persist tool", RegisterPersistTool(reg, p))
			testutil.FailErr(t, "store draft", store.Upsert(t.Context(), "sess-1", []byte(manifest), workflowdrafts.Coordinator, nil))
			dir := t.TempDir()
			target := filepath.Join(dir, settingsoverlay.DirName(), "workflows", "hotfix", "workflow.yaml")
			tctx := toolContext(orchestration.ProfileCoordinator, "sess-1", dir)
			var before []string
			var after string
			tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
				if len(changes) != 1 || changes[0].Path != target {
					t.Fatalf("reviewed = %+v, want %s", changes, target)
				}
				if len(before) == 0 {
					if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
						t.Errorf("project changed before review: %v, %v", entries, err)
					}
					if tc.moved != "" {
						testutil.FailErr(t, "create workflow folder", os.MkdirAll(filepath.Dir(target), 0o750))
						testutil.FailErr(t, "save other workflow", os.WriteFile(target, []byte(tc.moved), 0o600))
					}
				}
				before, after = append(before, changes[0].Preview.Before), changes[0].Preview.After
				return tc.answer
			}
			_, err := reg.Run(t.Context(), "workflow_persist", map[string]any{"workflow_id": "hotfix", "version": "1.0.0", "confirm": true}, tctx)
			if !errors.Is(err, tc.answer) {
				t.Fatalf("persist err = %v, want %v", err, tc.answer)
			}
			if !slices.Equal(before, tc.before) {
				t.Fatalf("reviewed over %q, want %q", before, tc.before)
			}
			data, readErr := os.ReadFile(target)
			if tc.answer != nil {
				if !errors.Is(readErr, fs.ErrNotExist) {
					t.Fatalf("refused workflow was saved: %v", readErr)
				}
				return
			}
			if readErr != nil || after == "" || string(data) != after {
				t.Fatalf("saved = %q, reviewed %q, %v", data, after, readErr)
			}
		})
	}
}
