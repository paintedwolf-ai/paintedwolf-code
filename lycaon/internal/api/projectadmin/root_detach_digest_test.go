package projectadmin

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/api/editoradmin"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubRootWorkers struct {
	tasks []wire.WorkerTask
}

func (s *stubRootWorkers) List(_ context.Context, _ string, _ ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	return append([]wire.WorkerTask(nil), s.tasks...), nil
}

func TestNamesDigestOrOmitsIt(t *testing.T) {
	if !namesDigestOrOmitsIt(map[string]json.RawMessage{}, "") {
		t.Fatal("omitted dependents_digest should be accepted")
	}
	if !namesDigestOrOmitsIt(map[string]json.RawMessage{"dependents_digest": json.RawMessage(`"abc123"`)}, "abc123") {
		t.Fatal("non-empty dependents_digest should be accepted")
	}
	if namesDigestOrOmitsIt(map[string]json.RawMessage{"dependents_digest": json.RawMessage(`"  "`)}, "  ") {
		t.Fatal("blank dependents_digest should be rejected")
	}
}

func TestRemovalDependentsDigestGuardPaths(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	rootDir := t.TempDir()
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := created.Roots[0].ID

	workers := &stubRootWorkers{
		tasks: []wire.WorkerTask{{
			ID:              "job-1",
			ParentSessionID: "sess-1",
			ProjectID:       created.ID,
			WorkspaceRootID: rootID,
			WorkspacePath:   rootDir,
			Status:          wire.WorkerStatusRunning,
		}},
	}
	pc := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil)
	pc.SetProjects(registry)
	pc.SetWorkers(workers)

	removal := &Removal{
		Registry: registry,
		Roots: &Roots{
			sourceEditor: &editoradmin.Handler{},
			sourceWatch:  &sourceapi.Watch{},
		},
		Sessions: &session.Host{ProjectControl: pc},
	}

	// 1. Non-forced removal returns root_busy with dependents_digest.
	_, err = removal.dependents(t.Context(), projectremoval.Removal{
		ProjectID: created.ID,
		RootID:    rootID,
		Force:     false,
	})
	var failure *projectremoval.Failure
	if !errors.As(err, &failure) || failure.Code != wire.ApiErrorCodeRootBusy || failure.DependentsDigest == "" {
		t.Fatalf("guarded dependents err = %v, want root_busy failure with non-empty digest", err)
	}
	digest1 := failure.DependentsDigest

	// 2. Stale digest returns root_busy with refreshed digest when a second worker arrives.
	workers.tasks = append(workers.tasks, wire.WorkerTask{
		ID:              "job-2",
		ParentSessionID: "sess-1",
		ProjectID:       created.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   rootDir,
		Status:          wire.WorkerStatusRunning,
	})
	_, err = removal.dependents(t.Context(), projectremoval.Removal{
		ProjectID:        created.ID,
		RootID:           rootID,
		Force:            true,
		DependentsDigest: digest1,
	})
	var staleFailure *projectremoval.Failure
	if !errors.As(err, &staleFailure) || staleFailure.Code != wire.ApiErrorCodeRootBusy || staleFailure.DependentsDigest == "" || staleFailure.DependentsDigest == digest1 {
		t.Fatalf("stale digest err = %v, want root_busy failure with refreshed digest != %q", err, digest1)
	}
	digest2 := staleFailure.DependentsDigest

	// 3. Matching digest passes the guard.
	found, err := removal.dependents(t.Context(), projectremoval.Removal{
		ProjectID:        created.ID,
		RootID:           rootID,
		Force:            true,
		DependentsDigest: digest2,
	})
	if err != nil {
		t.Fatalf("matching digest err = %v, want nil", err)
	}
	if len(found.Workers) != 2 {
		t.Fatalf("workers = %d, want 2", len(found.Workers))
	}
}
