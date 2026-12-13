package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticProjectRegistry struct {
	proj *project.Project
}

func (r staticProjectRegistry) Get(_ context.Context, id string) (*project.Project, error) {
	if r.proj != nil && r.proj.ID == id {
		return r.proj, nil
	}
	return nil, os.ErrNotExist
}

func TestWorkerAndParentSameNameScratchPersistReloadAndOpenDistinctBytes(t *testing.T) {
	ctx := t.Context()
	f := newScratchFixture(t)

	parentAreas, err := f.folders.SessionAreasFor(ctx, f.root.ID)
	testutil.FailErr(t, "parent session areas", err)
	workerAreas, err := f.folders.SessionAreasFor(ctx, f.worker.ID)
	testutil.FailErr(t, "worker session areas", err)

	testutil.FailErr(t, "mkdir parent scratch", os.MkdirAll(parentAreas.Scratch, 0700))
	testutil.FailErr(t, "mkdir worker scratch", os.MkdirAll(workerAreas.Scratch, 0700))

	const workerBytes = "worker-secret-bytes\n"
	const parentBytes = "parent-distinct-bytes\n"
	testutil.FailErr(t, "write worker x", os.WriteFile(filepath.Join(workerAreas.Scratch, "x"), []byte(workerBytes), 0600))
	testutil.FailErr(t, "write parent x", os.WriteFile(filepath.Join(parentAreas.Scratch, "x"), []byte(parentBytes), 0600))

	workerOutsideRel, ok := workerAreas.ToOutsideRel("$scratch/x")
	if !ok {
		t.Fatalf("worker ToOutsideRel failed for %+v", workerAreas)
	}
	parentOutsideRel, ok := parentAreas.ToOutsideRel("$scratch/x")
	if !ok {
		t.Fatalf("parent ToOutsideRel failed for %+v", parentAreas)
	}

	const outsideRootID = "outside-root"
	f.mgr.Runner.Transcript.SetProjects(staticProjectRegistry{
		proj: &project.Project{
			ID:      testdbseed.DefaultProjectID,
			Outside: project.Root{ID: outsideRootID},
		},
	})

	workerTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    outsideRootID,
		Path:      workerOutsideRel,
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-worker-x",
	}
	parentTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    outsideRootID,
		Path:      parentOutsideRel,
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-parent-x",
	}

	// Persist worker's own reply through the production transcript door (computes & persists NavigationRefs).
	workerReply := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Worker wrote $scratch/x and @scratch/x.",
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		CreatedAt:     time.Now().UTC(),
	}
	testutil.FailErr(t, "persist worker reply", f.mgr.Runner.Transcript.Append(ctx, f.worker.ID, workerReply))

	// Persist delivered worker summary and parent's own reply through the production transcript door.
	deliveredSummary := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Delivered summary references $scratch/x and @scratch/x.",
		WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: f.worker.ID, WorkerID: "job-1"},
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		CreatedAt:     time.Now().UTC(),
	}
	parentReply := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Parent wrote $scratch/x and @scratch/x.",
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentTarget}},
		CreatedAt:     time.Now().UTC(),
	}
	testutil.FailErr(t, "persist parent transcript", f.mgr.Runner.Transcript.Append(ctx, f.root.ID, deliveredSummary, parentReply))

	// Reload worker transcript from SQLite and verify persisted NavigationRefs open the worker's bytes.
	workerMsgs, err := f.store.Transcript.GetMessages(ctx, f.worker.ID)
	testutil.FailErr(t, "reload worker transcript", err)
	if len(workerMsgs) != 1 || len(workerMsgs[0].NavigationRefs) != 2 {
		t.Fatalf("worker reloaded refs = %+v", workerMsgs)
	}
	for _, ref := range workerMsgs[0].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != workerTarget.FileID || ref.Path != workerOutsideRel {
			t.Fatalf("worker ref = %+v, want %+v", ref, workerTarget)
		}
		got, err := os.ReadFile(projectroot.OutsideAbs(ref.Path))
		testutil.FailErr(t, "open worker file", err)
		if string(got) != workerBytes {
			t.Fatalf("worker opened bytes = %q, want %q", got, workerBytes)
		}
	}

	// Reload parent transcript from SQLite and verify delivered summary vs parent reply open distinct bytes.
	parentMsgs, err := f.store.Transcript.GetMessages(ctx, f.root.ID)
	testutil.FailErr(t, "reload parent transcript", err)
	if len(parentMsgs) != 2 {
		t.Fatalf("parent reloaded msgs = %d, want 2", len(parentMsgs))
	}
	if len(parentMsgs[0].NavigationRefs) != 2 {
		t.Fatalf("delivered worker summary refs = %+v, want 2", parentMsgs[0].NavigationRefs)
	}
	for _, ref := range parentMsgs[0].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != workerTarget.FileID || ref.Path != workerOutsideRel {
			t.Fatalf("delivered summary ref = %+v, want worker %+v", ref, workerTarget)
		}
		got, err := os.ReadFile(projectroot.OutsideAbs(ref.Path))
		testutil.FailErr(t, "open delivered worker file", err)
		if string(got) != workerBytes {
			t.Fatalf("delivered worker bytes = %q, want %q", got, workerBytes)
		}
	}
	if len(parentMsgs[1].NavigationRefs) != 2 {
		t.Fatalf("parent reply refs = %+v, want 2", parentMsgs[1].NavigationRefs)
	}
	for _, ref := range parentMsgs[1].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != parentTarget.FileID || ref.Path != parentOutsideRel {
			t.Fatalf("parent reply ref = %+v, want parent %+v", ref, parentTarget)
		}
		got, err := os.ReadFile(projectroot.OutsideAbs(ref.Path))
		testutil.FailErr(t, "open parent file", err)
		if string(got) != parentBytes {
			t.Fatalf("parent opened bytes = %q, want %q", got, parentBytes)
		}
	}
}
