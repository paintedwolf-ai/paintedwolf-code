package workerworkspace

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type reservationRows struct {
	Calls
	rows    []call.ActiveReservation
	err     error
	session string
}

type reservationRoots []projectroot.RootRef

func (r reservationRoots) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return r, nil
}

func (r *reservationRows) ListActiveReservations(_ context.Context, id string) ([]call.ActiveReservation, error) {
	r.session = id
	return r.rows, r.err
}

type reservationJobs struct {
	Tasks
	jobs map[string]*api.WorkerTask
}

func (q reservationJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, nil
}

func (j reservationJobs) Get(id string) (*api.WorkerTask, bool) { t, ok := j.jobs[id]; return t, ok }

type reservationSessions struct{}

func (reservationSessions) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ID: "child", ParentSessionID: "parent"}, nil
}

func TestPeerReservationsHideOwnHoldsAndRetainSiblingLabels(t *testing.T) {
	rows := &reservationRows{rows: []call.ActiveReservation{{RootID: "app", Path: " own.txt ", Agent: " own "}, {RootID: "app", Path: "peer.txt ", Agent: "peer"}, {RootID: "docs", Path: "other.txt", Agent: "elsewhere"}, {RootID: "app", Path: "brief.txt", Agent: "brief"}, {RootID: "app", Path: "invalid.txt"}, {RootID: "app", Agent: "peer"}, {RootID: "app", Path: "orphan.txt", Agent: "gone"}, {RootID: "app", Path: "rootless.txt", Agent: "rootless"}}}
	jobs := reservationJobs{jobs: map[string]*api.WorkerTask{"own": {ID: "own", LegID: "local", WorkspaceRootID: "app", WorkspaceKind: api.WorkerWorkspaceKindProject}, "peer": {ID: "peer", LegID: "review", WorkspaceRootID: "app", WorkspaceKind: api.WorkerWorkspaceKindProject}, "elsewhere": {ID: "elsewhere", WorkspaceRootID: "docs", WorkspaceKind: api.WorkerWorkspaceKindProject}, "rootless": {ID: "rootless", WorkspaceKind: api.WorkerWorkspaceKindProject}, "brief": {ID: "brief", WorkspaceRootID: "app", Brief: "inspect changed bytes\nmore details", WorkspaceKind: api.WorkerWorkspaceKindProject}}}
	service := New(reservationSessions{}, reservationRoots{{ID: "app", Label: "app", Path: t.TempDir()}}, nil)
	service.calls = rows
	service.SetTasks(jobs)
	service.SetWorkerNames(func(_ context.Context, jobID string) (string, bool, error) {
		return map[string]string{"peer": "reviewer"}[jobID], jobID == "peer", nil
	})
	ctx := workercontext.WithJob(t.Context(), "own")
	peers, err := service.PeerReservations(ctx, "child")
	testutil.FailErr(t, "peer holds", err)
	if rows.session != "parent" || len(peers) != 4 || peers[2].Path != "orphan.txt" || peers[3].Path != "rootless.txt" || peers[0].Path != "peer.txt " || peers[0].Worker != "reviewer" || peers[0].LegLabel != "review" || peers[1].LegLabel != "inspect changed bytes" {
		t.Fatalf("peer holds=%+v lookup=%q", peers, rows.session)
	}
	board, err := service.Reservations(ctx, " parent ")
	testutil.FailErr(t, "board holds", err)
	if rows.session != "parent" || len(board) != 6 || board[0].RootID != "app" || board[0].Path != " own.txt " || board[0].JobID != "own" || board[0].LegLabel != "local" || board[1].Path != "peer.txt " {
		t.Fatalf("board holds=%+v lookup=%q", board, rows.session)
	}

	// Holds that cannot be read are not the same as no holds.
	rows.err = errors.New("store unread")
	if peers, err := service.PeerReservations(ctx, "child"); !errors.Is(err, rows.err) || peers != nil {
		t.Fatalf("unread holds = %+v, %v", peers, err)
	}
}

type siblingJobs struct {
	jobs []api.WorkerTask
	err  error
}

func (s siblingJobs) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.jobs, s.err
}

func TestOtherWorkersAreTheOpenOnesOfTheChat(t *testing.T) {
	own := api.WorkerTask{ID: "own", WorkerRecordID: "worker", ChildSessionID: "child", Status: api.WorkerStatusRunning}
	next := api.WorkerTask{ID: "next", WorkerRecordID: "worker", Status: api.WorkerStatusPending}
	ended := api.WorkerTask{ID: "ended", ChildSessionID: "other", Status: api.WorkerStatusComplete}
	open := api.WorkerTask{ID: "open", ChildSessionID: "other", WorkerRecordID: "peer", Status: api.WorkerStatusPending}
	failure := errors.New("store unread")
	for _, tc := range []struct {
		jobs siblingJobs
		want inject.OtherWorkers
	}{
		{siblingJobs{}, inject.OtherWorkersNone},
		{siblingJobs{jobs: []api.WorkerTask{own, ended}}, inject.OtherWorkersNone},
		{siblingJobs{jobs: []api.WorkerTask{next, own}}, inject.OtherWorkersNone},
		{siblingJobs{jobs: []api.WorkerTask{own, next, open}}, inject.OtherWorkersOpen},
		{siblingJobs{jobs: []api.WorkerTask{own, ended, open}}, inject.OtherWorkersOpen},
		{siblingJobs{err: failure}, inject.OtherWorkersUnread},
	} {
		service := New(reservationSessions{}, nil, nil)
		service.SetSiblings(tc.jobs)
		got, err := service.OtherWorkers(workercontext.WithJob(t.Context(), "own"), "child")
		service.Close()
		if got != tc.want || !errors.Is(err, tc.jobs.err) {
			t.Errorf("jobs %+v: %q, %v; want %q", tc.jobs, got, err, tc.want)
		}
	}
}
