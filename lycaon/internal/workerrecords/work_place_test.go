package workerrecords

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestJobWorkPlace(t *testing.T) {
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	readScope := &api.TaskScope{Mode: api.TaskScopeModeRead}
	reviewRound := &Round{JobID: "j-rev", ReviewSubject: `{"result_id":"res-1","checkpoint_id":"cp-1"}`}
	badReviewRound := &Round{JobID: "j-bad", ReviewSubject: `{not-json`}

	cases := []struct {
		name string
		in   JobWorkPlaceInput
		want api.WorkerWorkspaceKind
	}{
		{
			name: "nil task is unreadable",
			in:   JobWorkPlaceInput{},
			want: api.WorkerWorkspaceKindUnreadable,
		},
		{
			name: "explicit unreadable flag is never project",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope}, Unreadable: true},
			want: api.WorkerWorkspaceKindUnreadable,
		},
		{
			name: "task already marked unreadable stays unreadable",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope, WorkspaceKind: api.WorkerWorkspaceKindUnreadable}},
			want: api.WorkerWorkspaceKindUnreadable,
		},
		{
			name: "corrupt round review subject is unreadable",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope}, Round: badReviewRound},
			want: api.WorkerWorkspaceKindUnreadable,
		},
		{
			name: "ordinary read job uses project",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope}},
			want: api.WorkerWorkspaceKindProject,
		},
		{
			name: "read job with isolated workspace uses own folder",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope, WorkerFolders: api.WorkerFolders{IsolatedWorkspace: true}}},
			want: api.WorkerWorkspaceKindOwnFolder,
		},
		{
			name: "write job uses own folder",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: writeScope}},
			want: api.WorkerWorkspaceKindOwnFolder,
		},
		{
			name: "job with preparation ref uses own folder",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope}, Preparation: &Preparation{PreparationRef: "/tmp/branch"}},
			want: api.WorkerWorkspaceKindOwnFolder,
		},
		{
			name: "reviewer round uses reviewed state even with preparation",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope}, Round: reviewRound, Preparation: &Preparation{PreparationRef: "/tmp/rev"}},
			want: api.WorkerWorkspaceKindReviewedState,
		},
		{
			name: "task with ReviewOf uses reviewed state",
			in:   JobWorkPlaceInput{Task: &api.WorkerTask{Scope: readScope, ReviewOf: "res-1"}},
			want: api.WorkerWorkspaceKindReviewedState,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := JobWorkPlace(tc.in)
			if got.Kind != tc.want {
				t.Fatalf("JobWorkPlace() = %q, want %q", got.Kind, tc.want)
			}
		})
	}
}
