package composition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/internal/workflow/drafts/draftstest"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
)

func newInternalTestPersister(t *testing.T) (*Persister, *workflowdrafts.SQL) {
	t.Helper()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	store := draftstest.NewStore(t, "sess-1", "s")
	policy, err := workflowvalidation.LoadPolicy()
	testutil.FailErr(t, "load workflow validation policy", err)
	return &Persister{
		SessionStore: store,
		Registry:     reg,
		Agents:       agents,
		Policy:       policy,
	}, store
}

func testWorkflowManifest(id string) string {
	return "id: " + id + `
version: 1.0.0
extends: plan@1.0.0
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
}

func TestPersistCancellationAndRefusedTriggerFolders(t *testing.T) {
	t.Run("second publication canceled while waiting at lock leaves no folder and keeps draft", func(t *testing.T) {
		p, store := newInternalTestPersister(t)
		projectDir := t.TempDir()
		testutil.FailErr(t, "seed draft", store.Upsert(t.Context(), "sess-1", []byte(testWorkflowManifest("alpha")), workflowdrafts.Coordinator, nil))

		unlock, err := lockProjectPublish(t.Context(), projectDir)
		testutil.FailErr(t, "acquire project publish lock", err)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, pErr := p.Persist(ctx, PersistRequest{
				SessionID:  "sess-1",
				ProjectDir: projectDir,
				WorkflowID: "alpha",
				Version:    "1.0.0",
				Confirm:    true,
				Trigger:    "/alpha-lock",
			})
			done <- pErr
		}()

		key, absErr := filepath.Abs(filepath.Clean(projectDir))
		testutil.FailErr(t, "abs project dir", absErr)
		testutil.WaitFor(t, "second Persist waiting on project publish lock", func() bool {
			projectPublishLocksMu.Lock()
			defer projectPublishLocksMu.Unlock()
			e := projectPublishLocks[key]
			return e != nil && e.refs >= 2
		})
		cancel()
		pErr := <-done
		unlock()

		if !errors.Is(pErr, context.Canceled) {
			t.Fatalf("canceled Persist err = %v, want context.Canceled", pErr)
		}
		workflowDir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "alpha")
		if _, statErr := os.Stat(workflowDir); !os.IsNotExist(statErr) {
			t.Fatalf("workflow folder exists after canceled lock wait: %v", statErr)
		}
		if _, getErr := store.Get(t.Context(), "sess-1", "alpha", "1.0.0"); getErr != nil {
			t.Fatalf("draft missing after canceled lock wait: %v", getErr)
		}
	})

	t.Run("canceled after replacement removes draft and keeps new file", func(t *testing.T) {
		_, store := newInternalTestPersister(t)
		projectDir := t.TempDir()
		body := []byte(testWorkflowManifest("gamma"))
		testutil.FailErr(t, "seed draft", store.Upsert(t.Context(), "sess-1", body, workflowdrafts.Coordinator, nil))
		rec, err := store.Get(t.Context(), "sess-1", "gamma", "1.0.0")
		testutil.FailErr(t, "get draft", err)

		path := ProjectWorkflowOverlayPath("gamma")
		target := fseffect.Location{
			Root: filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "gamma"),
			Rel:  config.WorkflowManifestName,
		}
		testutil.FailErr(t, "publishManifest", publishManifest(t.Context(), projectDir, target, PersistFile{Rel: path, After: body}, nil, nil))

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		testutil.FailErr(t, "deletePublishedDraft with canceled ctx", deletePublishedDraft(canceledCtx, store, path, *rec))

		got, rErr := os.ReadFile(filepath.Join(target.Root, target.Rel))
		testutil.FailErr(t, "read published file", rErr)
		if string(got) != string(body) {
			t.Fatalf("published file content mismatch")
		}
		if _, getErr := store.Get(t.Context(), "sess-1", "gamma", "1.0.0"); getErr == nil {
			t.Fatal("draft still exists after canceled-post-replace cleanup")
		}
	})

	t.Run("refused trigger leaves no workflow folder with or without review", func(t *testing.T) {
		for _, withReview := range []bool{false, true} {
			name := "without review"
			if withReview {
				name = "with review"
			}
			t.Run(name, func(t *testing.T) {
				p, store := newInternalTestPersister(t)
				projectDir := t.TempDir()
				testutil.FailErr(t, "seed beta", store.Upsert(t.Context(), "sess-1", []byte(testWorkflowManifest("beta")), workflowdrafts.Coordinator, nil))
				_, err := p.Persist(t.Context(), PersistRequest{
					SessionID:  "sess-1",
					ProjectDir: projectDir,
					WorkflowID: "beta",
					Version:    "1.0.0",
					Confirm:    true,
					Trigger:    "/shared-trigger",
				})
				testutil.FailErr(t, "publish beta", err)

				testutil.FailErr(t, "seed alpha", store.Upsert(t.Context(), "sess-1", []byte(testWorkflowManifest("alpha")), workflowdrafts.Coordinator, nil))
				req := PersistRequest{
					SessionID:  "sess-1",
					ProjectDir: projectDir,
					WorkflowID: "alpha",
					Version:    "1.0.0",
					Confirm:    true,
					Trigger:    "/shared-trigger",
				}
				if withReview {
					req.Review = func(context.Context, PersistFile) error { return nil }
				}
				_, err = p.Persist(t.Context(), req)
				var vf *ComposeValidationFailed
				if !errors.As(err, &vf) || len(vf.Errors) == 0 || vf.Errors[0].Code != "trigger_collision" {
					t.Fatalf("Persist err = %v, want trigger_collision", err)
				}
				workflowDir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "alpha")
				if _, statErr := os.Stat(workflowDir); !os.IsNotExist(statErr) {
					t.Fatalf("refused trigger created workflow folder %q: %v", workflowDir, statErr)
				}
				if !strings.Contains(vf.Errors[0].Message, "/shared-trigger") {
					t.Fatalf("validation message = %q, want trigger name", vf.Errors[0].Message)
				}
			})
		}
	})
}
