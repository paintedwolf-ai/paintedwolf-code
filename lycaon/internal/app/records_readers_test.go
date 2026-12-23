package app

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubScaffoldVars struct {
	vars map[string]any
}

func (s *stubScaffoldVars) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return s.vars, nil
}

func openHostRecordsTestDB(t *testing.T) *db.Store {
	t.Helper()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "coord-1", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, store, "child-1", "coord-1")
	return store
}

// noResults is a complete set of result sources over a host with no workers.
func noResults(store *db.Store) resultrelations.Sources {
	tasks := worker.NewSQLServices(store, 1).Tasks
	return resultrelations.Sources{
		Tasks: func(tx *sql.Tx) resultrelations.Tasks { return tasks.In(tx) },
		Workers: func(tx *sql.Tx) workerops.Reader {
			return workerops.NewReader(workerrecords.New(db.InSnapshot(tx)), tasks.In(tx), nil, nil)
		},
		Roots:     func(context.Context, *api.WorkerTask) []projectroot.RootRef { return nil },
		Promotion: promotionstate.New(),
		Preview: func(context.Context, *api.WorkerTask) (worker.PreviewFindings, bool) {
			return worker.PreviewFindings{}, false
		},
	}
}

func hostRecordReaders(t *testing.T, store *db.Store, workflows recordsScaffoldVarsSource) func(recordrelations.Reach) *recordrelations.Readers {
	t.Helper()
	factory, err := newHostRecordReadersFactory(store, workflows, noResults(store))
	testutil.FailErr(t, "assemble record readers", err)
	return factory
}

// A source the host forgot stops it from starting: a relation without one
// would read as empty.
func TestRecordReadersNeedEveryResultSource(t *testing.T) {
	store := openHostRecordsTestDB(t)
	sources := reflect.TypeFor[resultrelations.Sources]()
	for i := range sources.NumField() {
		// The factory takes its own snapshots.
		if sources.Field(i).Name == "Snapshot" {
			continue
		}
		src := noResults(store)
		reflect.ValueOf(&src).Elem().Field(i).SetZero()
		if _, err := newHostRecordReadersFactory(store, nil, src); err == nil {
			t.Fatalf("the host starts without %s", sources.Field(i).Name)
		}
	}
}

func TestHostRecordReadersAssemblyAndGuardFacts(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	wf := &stubScaffoldVars{vars: map[string]any{}}

	factory := hostRecordReaders(t, store, wf)
	reach := recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	}
	readers := factory(reach)

	// 1. Fresh session: workers_idle=met, scans_settled=met, user_input=met.
	reqs, err := readers.Requirements(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read initial requirements", err)
	got := map[string]string{}
	for _, r := range reqs {
		got[r.Kind] = r.State
	}
	if got["workers_idle"] != "met" || got["scans_settled"] != "met" || got["user_input"] != "met" {
		t.Fatalf("initial requirements = %v, want all met", got)
	}

	// 2. Pending user input flips user_input to open via real scaffoldvars.HasPendingUserInput.
	wf.vars = map[string]any{"user_feedback": map[string]any{"phase-1": map[string]any{"pending": true}}}
	reqs, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "user_input"}})
	testutil.FailErr(t, "read user_input open", err)
	if len(reqs) != 1 || reqs[0].State != "open" {
		t.Fatalf("user_input with pending feedback = %+v, want open", reqs)
	}

	// 3. Running worker flips workers_idle to open; terminal worker WITHOUT
	// worker_outcome_deliveries stays open until delivery is acknowledged!
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, workspace_key, created_at)
		VALUES ('job-idle-1', ?, 'coord-1', 'child-1', 'implementer', 'complete', 'work', 'work', 'ws-1', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed completed unacknowledged job", err)
	reqs, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}})
	testutil.FailErr(t, "read workers_idle before delivery ack", err)
	if len(reqs) != 1 || reqs[0].State != "open" {
		t.Fatalf("workers_idle before outcome delivery = %+v, want open", reqs)
	}

	_, err = store.ExecContext(ctx, `
		INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES ('job-idle-1', ?)`, now)
	testutil.FailErr(t, "ack worker outcome delivery", err)
	reqs, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}})
	testutil.FailErr(t, "read workers_idle after delivery ack", err)
	if len(reqs) != 1 || reqs[0].State != "met" {
		t.Fatalf("workers_idle after outcome delivery = %+v, want met", reqs)
	}
}

func TestSQ97EventProducersRetainedCheckpointsLegsNoticesAndBlocked(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	workerStore := worker.NewSQLStore(store)

	// Seed a running job with a leg_id and active attempt, then fail it WITH a
	// retained checkpoint -> must emit worker_finished, promotion_opened, and leg_finished.
	_, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type,
			status, prompt, brief, claim_token, leg_id, workspace_key, created_at
		) VALUES ('job-fail-cp', ?, 'coord-1', 'child-1', 'implementer',
		          'running', 'work', 'work', 'tok-fail', 'leg-alpha', 'ws-1', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed failing job", err)
	_, err = store.ExecContext(ctx, `
		INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at)
		VALUES ('att-fail', 'job-fail-cp', 1, 'tok-fail', 'running', ?)`, now)
	testutil.FailErr(t, "seed failing attempt", err)

	ok, err := workerStore.FailJob(ctx, &api.WorkerTask{ID: "job-fail-cp", ClaimToken: "tok-fail"}, "boom", nil, "cp-retained-fail", "")
	testutil.FailErr(t, "FailJob with retained checkpoint", err)
	if !ok {
		t.Fatal("FailJob did not commit")
	}

	// Seed a pending job and cancel it WITH a retained checkpoint -> must emit
	// worker_finished (canceled) and promotion_opened.
	_, err = store.ExecContext(ctx, `
		INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type,
			status, prompt, brief, workspace_key, created_at
		) VALUES ('job-cancel-cp', ?, 'coord-1', 'child-1', 'implementer',
		          'pending', 'work', 'work', 'ws-1', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed cancel job", err)
	canceled, err := workerStore.CancelJob(ctx, "job-cancel-cp", nil, "cp-retained-cancel")
	testutil.FailErr(t, "CancelJob with retained checkpoint", err)
	if !canceled {
		t.Fatal("CancelJob did not commit")
	}

	// Exercise notice and worker_blocked producers through coordinatorcontrol.Workers.
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
		GetSession:  func(context.Context, string) (*api.Session, error) { return &api.Session{ID: "coord-1"}, nil },
		Limits:      func(context.Context, *api.Session) settings.SessionLimits { return settings.SessionLimits{} },
		QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) {},
	})
	w := &coordinatorcontrol.Workers{
		Runtime:  rt,
		EventsDB: store,
	}
	w.RoundNotice(ctx, "coord-1", kick.WorkerRoundNoticeFacts{
		JobID:      "job-cancel-cp",
		Kind:       kick.RoundNoticeConsumption,
		ModelCalls: 12,
	})
	w.PrerequisiteBlocked(ctx, "coord-1", "job-cancel-cp", "job-fail-cp", "failed")

	// Read events through the real host records assembly to verify every producer!
	factory := hostRecordReaders(t, store, &stubScaffoldVars{})
	readers := factory(recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	})
	evs, err := readers.Events(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read events", err)

	counts := map[string]int{}
	for _, ev := range evs {
		counts[ev.Kind]++
	}
	for _, want := range []struct {
		kind string
		min  int
	}{
		{"worker_finished", 2},
		{"promotion_opened", 2},
		{"leg_finished", 1},
		{"notice", 1},
		{"worker_blocked", 1},
	} {
		if counts[want.kind] < want.min {
			t.Fatalf("event kind %q count = %d, want >= %d (all=%v)", want.kind, counts[want.kind], want.min, counts)
		}
	}
}
