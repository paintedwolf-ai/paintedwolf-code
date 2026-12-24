package app

import (
	"strconv"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func questionReaders(store *db.Store, reach recordrelations.Reach) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	noCommands := func(string) map[string]processruns.Live { return nil }
	newQuestionReadersBinder(store, noCommands)(reach, readers)
	return readers
}

func setPendingFeedback(t *testing.T, store *db.Store, sessionID string, pending bool) {
	t.Helper()
	_, err := store.ExecContext(t.Context(), `
		UPDATE workflow_runs SET vars_json = json_object('user_feedback', json_object('phase-1', json_object('pending', json(?))))
		WHERE session_id = ?`, strconv.FormatBool(pending), sessionID)
	testutil.FailErr(t, "set pending feedback", err)
}

func openHostRecordsTestDB(t *testing.T) *db.Store {
	t.Helper()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "coord-1", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, store, "child-1", "coord-1")
	return store
}

func TestHostRecordReadersAssemblyAndGuardFacts(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	testdbseed.InsertSessionWorkflowRun(t, store, "run-1", "coord-1", "running")

	reach := recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	}
	readers := questionReaders(store, reach)

	// 1. Fresh session: workers_idle=met, scans_settled=met, user_input=met.
	reqs, _, err := readers.Requirements(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read initial requirements", err)
	got := map[string]string{}
	for _, r := range reqs {
		got[r.Kind] = r.State
	}
	if got["workers_idle"] != "met" || got["scans_settled"] != "met" || got["user_input"] != "met" {
		t.Fatalf("initial requirements = %v, want all met", got)
	}

	// 2. Pending user input flips user_input to open.
	setPendingFeedback(t, store, "coord-1", true)
	reqs, _, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "user_input"}})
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
	reqs, _, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}})
	testutil.FailErr(t, "read workers_idle before delivery ack", err)
	if len(reqs) != 1 || reqs[0].State != "open" {
		t.Fatalf("workers_idle before outcome delivery = %+v, want open", reqs)
	}

	_, err = store.ExecContext(ctx, `
		INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES ('job-idle-1', ?)`, now)
	testutil.FailErr(t, "ack worker outcome delivery", err)
	reqs, _, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}})
	testutil.FailErr(t, "read workers_idle after delivery ack", err)
	if len(reqs) != 1 || reqs[0].State != "met" {
		t.Fatalf("workers_idle after outcome delivery = %+v, want met", reqs)
	}
}
