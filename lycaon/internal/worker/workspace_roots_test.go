package worker

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

type panicProjectStore struct{ t *testing.T }

func (p panicProjectStore) Get(context.Context, string) (*project.Project, error) {
	p.t.Fatalf("TaskRootRefs must not read registered project folders for a chat job")
	return nil, nil
}

func TestTaskRootRefsNeverReadsProjectStoreForChatJob(t *testing.T) {
	t.Run("uses recorded workspace roots", func(t *testing.T) {
		task := &api.WorkerTask{
			ProjectID:       "proj-1",
			ParentSessionID: "chat-1",
			WorkspaceRootID: "r1",
			WorkspacePath:   "/wt/repo",
			WorkspaceRoots: []api.WorkerWorkspaceRoot{
				{ID: "r1", Label: "repo", Path: "/wt/repo", IsPrimary: true},
				{ID: "r2", Label: "extra", Path: "/other/extra"},
			},
		}
		refs := TaskRootRefs(t.Context(), task, panicProjectStore{t: t})
		if len(refs) != 2 || refs[0].Path != "/wt/repo" || refs[1].Path != "/other/extra" {
			t.Fatalf("TaskRootRefs = %+v, want recorded chat roots", refs)
		}
	})

	t.Run("falls back to task workspace path without reading project store", func(t *testing.T) {
		task := &api.WorkerTask{
			ProjectID:       "proj-1",
			ParentSessionID: "chat-1",
			WorkspaceRootID: "r1",
			WorkspacePath:   "/wt/repo",
		}
		refs := TaskRootRefs(t.Context(), task, panicProjectStore{t: t})
		if len(refs) != 1 || refs[0].Path != "/wt/repo" || refs[0].ID != "r1" {
			t.Fatalf("TaskRootRefs = %+v, want single task path", refs)
		}
	})
}
