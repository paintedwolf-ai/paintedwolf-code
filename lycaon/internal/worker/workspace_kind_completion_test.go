package worker

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnreadableWorkspaceKindFailsCompletion(t *testing.T) {
	q := newTestQueue(t, 2, "proj-unreadable-complete", "sess-unreadable-complete")
	dir := t.TempDir()

	cases := []struct {
		name string
		kind api.WorkerWorkspaceKind
	}{
		{name: "unreadable", kind: api.WorkerWorkspaceKindUnreadable},
		{name: "empty", kind: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &api.WorkerTask{
				ID:            "job-" + tc.name,
				ProjectID:     "proj-unreadable-complete",
				WorkspaceKind: tc.kind,
				WorkerFolders: api.WorkerFolders{WorkspaceRoot: dir},
			}
			_, err := q.Branches.prepareCompletion(t.Context(), task, &api.WorkerResult{
				Status:  string(api.WorkerSummaryStatusComplete),
				Summary: "done",
			})
			if err == nil {
				t.Fatalf("prepareCompletion(%q) succeeded, want error", tc.kind)
			}
		})
	}

	t.Run("corrupt_scope_from_row", func(t *testing.T) {
		id, err := q.EnqueueWithProjectID(t.Context(), "proj-unreadable-complete", api.WorkerTask{
			ParentSessionID: "sess-unreadable-complete",
			AgentType:       "implementer",
			Prompt:          "work",
			Brief:           "work",
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
		})
		if err != nil {
			t.Fatalf("EnqueueWithProjectID: %v", err)
		}
		if _, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '{bad' WHERE id = ?`, id); err != nil {
			t.Fatalf("corrupt scope_json: %v", err)
		}
		task, ok := q.store.getTask(t.Context(), id)
		if !ok || task == nil {
			t.Fatalf("Get(%q) missing", id)
		}
		if task.WorkspaceKind != api.WorkerWorkspaceKindUnreadable {
			t.Fatalf("WorkspaceKind = %q, want %q", task.WorkspaceKind, api.WorkerWorkspaceKindUnreadable)
		}
		_, err = q.Branches.prepareCompletion(t.Context(), task, &api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusComplete),
			Summary: "done",
		})
		if err == nil {
			t.Fatalf("prepareCompletion on corrupt scope succeeded, want error")
		}
	})
}

func TestUnreadableWorkspaceKindKeepsChangesUnsavedAndHeld(t *testing.T) {
	q := newTestQueue(t, 2, "proj-unreadable-keep", "sess-unreadable-keep")
	dir := t.TempDir()

	cases := []struct {
		name string
		kind api.WorkerWorkspaceKind
	}{
		{name: "unreadable", kind: api.WorkerWorkspaceKindUnreadable},
		{name: "empty", kind: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &api.WorkerTask{
				ID:            "job-keep-" + tc.name,
				ProjectID:     "proj-unreadable-keep",
				WorkspaceKind: tc.kind,
				WorkerFolders: api.WorkerFolders{WorkspaceRoot: dir},
			}
			kept := q.Branches.keepChanges(t.Context(), task)
			if kept.unsaved == nil {
				t.Fatalf("keepChanges(%q).unsaved = nil, want non-nil error", tc.kind)
			}
			if !kept.held {
				t.Fatalf("keepChanges(%q).held = false, want true", tc.kind)
			}
		})
	}
}
