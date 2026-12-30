package workeroutcomes_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type progressSessions struct{ historyErr error }

func (p *progressSessions) Get(_ context.Context, id string) (*api.Session, error) {
	parent := ""
	if id == "child" {
		parent = "root"
	}
	return &api.Session{ID: id, ParentSessionID: parent}, nil
}

func (p *progressSessions) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, p.historyErr
}

type staticJobNames map[string]workerrecords.JobNames

func (s staticJobNames) NamesByJob(_ context.Context, jobID string) (workerrecords.JobNames, bool, error) {
	names, ok := s[jobID]
	return names, ok, nil
}

func TestCurrentProgressSnapshotUsesRootStoreIndependentlyOfHistory(t *testing.T) {
	store := progresstest.New(t, "root", "child")
	progresstest.SeedRows(t, store, "root",
		progress.RowSpec{Label: "Deliver"},
		progress.RowSpec{Label: "Verify"},
	)
	progresstest.SeedRows(t, store, "child", progress.RowSpec{Label: "Wrong scope"})

	closure := progressclosure.New(workerrecords.New(testdbfixture.Open(t, "worker-progress.db")))
	closure.SetProgress(store)
	closure.SetNames(staticJobNames{"worker-one": {Worker: "scout", Handle: "scout#1"}})
	closure.Arm(t.Context(), "root", "worker-one")

	sessions := &progressSessions{}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{SessionStore: sessions, TranscriptStore: sessions})
	state.SetProgress(store)
	state.SetProgressReconciliation(closure)

	var previousLabel string
	for _, historyErr := range []error{nil, errors.New("transcript unavailable")} {
		sessions.historyErr = historyErr
		current := state.ForSession(t.Context(), &api.Session{ID: "child", ParentSessionID: "root"})
		var snapshot progress.RequestSnapshot
		testutil.FailErr(t, "decode authoritative snapshot", json.Unmarshal([]byte(current.ProgressSnapshot), &snapshot))
		expected, err := store.Snapshot(t.Context(), "root")
		testutil.FailErr(t, "read stored snapshot", err)
		if snapshot.ScopeSessionID != "root" || snapshot.InitializationRequired || !slices.Equal(snapshot.Rows, expected.Rows) || current.ProgressOpenCount != 2 || current.ProgressMissing {
			t.Fatalf("stored facts were lost: %+v / %+v", snapshot, current)
		}
		if len(snapshot.UnaccountedResults) != 1 || snapshot.UnaccountedResults[0].Handle != "scout#1" || strings.Contains(current.ProgressSnapshot, "worker-one") {
			t.Fatalf("wrong root finish set: %+v", snapshot)
		}
		if previousLabel != "" && previousLabel == snapshot.Rows[0].Label {
			t.Fatal("current snapshot reused older transcript state")
		}
		previousLabel = snapshot.Rows[0].Label
		progresstest.UpdateRows(t, store, "root", progress.UpdateRowSpec{
			ID: "p1", Label: progresstest.Label("Deliver revised"),
		})
	}
	if state.ForSession(t.Context(), nil).ProgressSnapshot != "" {
		t.Fatal("nil session exposed progress state")
	}
}

func TestEmptyProgressExplicitlyRequiresInitialization(t *testing.T) {
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		SessionStore:    &progressSessions{},
		TranscriptStore: &progressSessions{},
		Progress:        progresstest.New(t, "root", "child"),
	})
	current := state.ForSession(t.Context(), &api.Session{ID: "child", ParentSessionID: "root"})
	var snapshot progress.RequestSnapshot
	testutil.FailErr(t, "decode empty checklist", json.Unmarshal([]byte(current.ProgressSnapshot), &snapshot))
	if snapshot.ScopeSessionID != "root" || !snapshot.InitializationRequired || !current.ProgressMissing || len(snapshot.Rows) != 0 {
		t.Fatalf("empty current checklist was ambiguous: %+v / %+v", snapshot, current)
	}
}

func TestSessionStateCountsDeliveredWorkers(t *testing.T) {
	for _, tc := range []struct {
		n    int
		err  error
		want int
	}{{2, nil, 2}, {5, errors.New("store closed"), 0}} {
		state := workeroutcomes.NewState(workeroutcomes.StatePorts{SessionStore: &progressSessions{}, TranscriptStore: &progressSessions{}})
		state.SetDeliveredWorkers(func(_ context.Context, sessionID string) (int, error) {
			if sessionID != "coord" {
				t.Fatalf("counted in session %q", sessionID)
			}
			return tc.n, tc.err
		})
		if got := state.ForSession(t.Context(), &api.Session{ID: "coord"}).WorkersDelivered; got != tc.want {
			t.Fatalf("delivered = %d want %d", got, tc.want)
		}
	}
}

type liveCountsLedger struct {
	workeroutcomes.CycleLedger
	tasks []api.WorkerTask
}

func (l *liveCountsLedger) ListBySession(_ context.Context, projectID, sessionID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var selected []api.WorkerTask
	for _, task := range l.tasks {
		if task.ProjectID == projectID && task.ParentSessionID == sessionID && (len(statuses) == 0 || slices.Contains(statuses, task.Status)) {
			selected = append(selected, task)
		}
	}
	return selected, nil
}

func (l *liveCountsLedger) ListPendingOutcomesForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (l *liveCountsLedger) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	return l.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
}

func (l *liveCountsLedger) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

func (l *liveCountsLedger) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := l.Get(id)
	return task, found, nil
}

func (l *liveCountsLedger) Get(id string) (*api.WorkerTask, bool) {
	for i := range l.tasks {
		if l.tasks[i].ID == id {
			t := l.tasks[i]
			return &t, true
		}
	}
	return nil, false
}

func (l *liveCountsLedger) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := l.Get(id)
	return task, ok, nil
}

type liveCountsBatch map[string]any

func (b liveCountsBatch) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return map[string]any{"coordinator_batch": map[string]any(b)}, nil
}

func TestCountsForSessionRefreshesWorkerAndBatchFactsWithoutReadingOverlays(t *testing.T) {
	session := &api.Session{ID: "coord", ProjectID: "project"}
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	ledger := &liveCountsLedger{tasks: []api.WorkerTask{
		{ID: "running", ProjectID: session.ProjectID, ParentSessionID: session.ID, Status: api.WorkerStatusRunning},
		{ID: " overlay ", ProjectID: session.ProjectID, ParentSessionID: session.ID, Status: api.WorkerStatusComplete,
			Scope: &scope, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/overlay"}, MergeStatus: api.WorkerMergeStatusPending},
		{ID: "foreign", ProjectID: session.ProjectID, ParentSessionID: "another", Status: api.WorkerStatusRunning},
	}}
	batchFacts := liveCountsBatch{"phase": batch.PhaseDispatch, "seq": 5}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers: ledger, Workflows: batchFacts,
		OverlayChanges: func(context.Context, *api.WorkerTask, []projectroot.RootRef) ([]string, error) {
			t.Fatal("lightweight counts read overlay contents")
			return nil, nil
		},
	})
	delivered := []string{"result-one"}
	state.SetDeliveredWorkerIDs(func(_ context.Context, sessionID string) ([]string, error) {
		if sessionID != session.ID {
			t.Fatalf("listed delivered jobs for session %q", sessionID)
		}
		return delivered, nil
	})

	first := state.CountsForSession(t.Context(), session)
	if first.WorkersInFlight != 1 || !slices.Equal(first.PendingOverlayIDs, []string{"overlay"}) ||
		first.WorkersDelivered != 1 || !slices.Equal(first.DeliveredJobIDs, delivered) ||
		first.BatchPhase != batch.PhaseDispatch || first.BatchSeq != 5 {
		t.Fatalf("initial live counts = %+v", first)
	}

	ledger.tasks[0].Status = api.WorkerStatusCanceled
	ledger.tasks[1].ID = "overlay-next"
	delivered = []string{"result-two", "result-three"}
	batchFacts["phase"], batchFacts["seq"] = batch.PhaseIntegrate, 6
	next := state.CountsForSession(t.Context(), session)
	if next.WorkersInFlight != 0 || !slices.Equal(next.PendingOverlayIDs, []string{"overlay-next"}) ||
		next.WorkersDelivered != 2 || !slices.Equal(next.DeliveredJobIDs, delivered) ||
		next.BatchPhase != batch.PhaseIntegrate || next.BatchSeq != 6 {
		t.Fatalf("refreshed live counts = %+v", next)
	}
}

func TestPendingPathsRequireEveryComparison(t *testing.T) {
	ctx := t.Context()
	sess := &api.Session{ID: "coord", ProjectID: "project"}
	ledger := &liveCountsLedger{}
	for _, id := range []string{"a", "b"} {
		ledger.tasks = append(ledger.tasks, api.WorkerTask{
			ID: id, ProjectID: sess.ProjectID, ParentSessionID: sess.ID, Status: api.WorkerStatusComplete,
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: t.TempDir()},
			MergeStatus: api.WorkerMergeStatusPending,
		})
	}
	failure := errors.New("branch disconnected")
	readErr := failure
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers: ledger,
		OverlayChanges: func(_ context.Context, task *api.WorkerTask, _ []projectroot.RootRef) ([]string, error) {
			if task.ID == "b" && readErr != nil {
				return nil, readErr
			}
			return []string{task.ID + ".go"}, nil
		},
	})
	first := state.ForSessionWithReading(ctx, sess)
	if !errors.Is(first.ParentErr, failure) || first.Parent.Known || !first.State.WorkerReadUnknown || len(first.State.PendingOverlayPaths) != 0 {
		t.Fatalf("partial comparison published: %+v", first)
	}
	readErr = nil
	next := state.ForSessionWithReading(ctx, sess)
	slices.Sort(next.State.PendingOverlayPaths)
	if next.ParentErr != nil || !next.Parent.Known || next.State.WorkerReadUnknown || !slices.Equal(next.State.PendingOverlayPaths, []string{"a.go", "b.go"}) {
		t.Fatalf("reconnected comparison: %+v", next)
	}
}

func TestSessionDecisionFollowsCurrentWorkerRound(t *testing.T) {
	sess := &api.Session{ID: "coord", ProjectID: "project"}
	ledger := &liveCountsLedger{tasks: []api.WorkerTask{
		{ID: "job", ProjectID: sess.ProjectID, ParentSessionID: sess.ID, ChildSessionID: "worker", Status: api.WorkerStatusRunning},
	}}
	decisions := &stubChildDecisions{byChild: map[string]api.WorkerDecisionRequest{"worker": {WorkerID: "job"}}}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers: ledger, WorkerFacts: workeroutcomes.WorkerFactsPort{Decisions: decisions},
		SessionStore: &progressSessions{}, TranscriptStore: &progressSessions{},
	})
	for _, check := range []struct {
		job  string
		want int
	}{{"job", 1}, {"next", 0}} {
		ledger.tasks[0].ID = check.job
		got := state.ForSession(t.Context(), sess)
		if got.WorkerReadUnknown || got.WorkersInFlight != 1 || got.WorkersAsking != check.want {
			t.Fatalf("job %s decision state %+v", check.job, got)
		}
	}
}

func TestCountsForSessionAndDeliveredIDsErrors(t *testing.T) {
	t.Parallel()
	sess := &api.Session{ID: "coord", ProjectID: "p1"}
	var nilState *workeroutcomes.State
	if got := nilState.CountsForSession(t.Context(), sess); got.WorkersInFlight != 0 {
		t.Fatalf("nil state = %+v", got)
	}

	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers: &liveCountsLedger{tasks: []api.WorkerTask{
			{ID: "run-1", ProjectID: sess.ProjectID, ParentSessionID: sess.ID, Status: api.WorkerStatusRunning},
			{ID: "ov-1", ProjectID: sess.ProjectID, ParentSessionID: sess.ID,
				Status: api.WorkerStatusComplete, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
				WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/wt"}, MergeStatus: api.WorkerMergeStatusPending},
		}},
		SessionStore:    &progressSessions{},
		TranscriptStore: &progressSessions{},
		Workflows:       liveCountsBatch{"phase": batch.PhaseIntegrate, "seq": 3},
	})
	if got := state.CountsForSession(t.Context(), nil); got.WorkersInFlight != 0 {
		t.Fatalf("nil session = %+v", got)
	}

	state.SetDeliveredWorkers(func(context.Context, string) (int, error) { return 2, nil })
	got := state.CountsForSession(t.Context(), sess)
	if got.WorkersInFlight != 1 || !slices.Equal(got.PendingOverlayIDs, []string{"ov-1"}) ||
		got.WorkersDelivered != 2 || len(got.DeliveredJobIDs) != 0 ||
		got.BatchPhase != batch.PhaseIntegrate || got.BatchSeq != 3 {
		t.Fatalf("CountsForSession fallback = %+v", got)
	}

	ids := []string{"ov-1", "job-2", "job-3"}
	state.SetDeliveredWorkerIDs(func(context.Context, string) ([]string, error) { return ids, nil })
	got = state.CountsForSession(t.Context(), sess)
	if got.WorkersDelivered != len(ids) || !slices.Equal(got.DeliveredJobIDs, ids) {
		t.Fatalf("CountsForSession delivered IDs = %+v", got)
	}

	state.SetDeliveredWorkerIDs(func(context.Context, string) ([]string, error) { return nil, errors.New("ledger down") })
	for _, read := range []func(context.Context, *api.Session) surface.ImplementSessionState{state.CountsForSession, state.ForSession} {
		got := read(t.Context(), sess)
		if got.WorkersDelivered != 0 || len(got.DeliveredJobIDs) != 0 || got.WorkersInFlight != 1 {
			t.Fatalf("counts after delivered IDs failure = %+v", got)
		}
	}

	unknownState := workeroutcomes.NewState(workeroutcomes.StatePorts{
		WorkerEnabled: true,
		Workflows:     liveCountsBatch{"phase": batch.PhaseIntegrate, "seq": 9},
	})
	unknownCounts := unknownState.CountsForSession(t.Context(), sess)
	if !unknownCounts.WorkerReadUnknown || unknownCounts.BatchPhase != batch.PhaseIntegrate || unknownCounts.BatchSeq != 9 {
		t.Fatalf("CountsForSession on worker read failure = %+v, want WorkerReadUnknown=true with preserved batch facts", unknownCounts)
	}
}
