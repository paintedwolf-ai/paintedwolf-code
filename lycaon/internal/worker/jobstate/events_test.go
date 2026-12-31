package jobstate_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingOutbox struct {
	topics []api.EventTopic
	keys   []events.PublishKey
	events []api.WorkerEvent
}

func (r *recordingOutbox) EnqueueTx(_ context.Context, _ *sql.Tx, topic api.EventTopic, key events.PublishKey, data any) error {
	r.topics = append(r.topics, topic)
	r.keys = append(r.keys, key)
	if ev, ok := data.(api.WorkerEvent); ok {
		r.events = append(r.events, ev)
	}
	return nil
}

func (r *recordingOutbox) Notify() {}

func TestEnqueueJobEventTxCarriesDistinctWorkerRecordIDWhenPresentAndEmptyWhenAbsent(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	const (
		projectID  = "proj-wire"
		sessionID  = "sess-parent"
		jobWithRec = "job-with-record"
		jobNoRec   = "job-without-record"
		recordID   = "rec-distinct-001"
	)
	testdbseed.InsertProject(t, store, projectID)
	testdbseed.InsertSession(t, store, sessionID, projectID)
	now := timelayout.Format(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))

	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)
	defer func() { _ = tx.Rollback() }()

	q := db.New(tx)

	insertJob := func(jobID string) {
		testutil.FailErr(t, "insert worker job "+jobID, q.InsertWorkerJob(ctx, db.InsertWorkerJobParams{
			ID:              jobID,
			ProjectID:       projectID,
			WorkspacePath:   "/tmp/ws",
			WorkspaceKey:    "ws-" + jobID,
			ParentSessionID: db.NullString(sessionID),
			ExecutionTarget: "local",
			Attempt:         1,
			AgentType:       "reviewer",
			Status:          string(api.WorkerStatusRunning),
			Prompt:          "check wire",
			Brief:           "check wire",
			CreatedAt:       now,
		}))
	}

	insertJob(jobWithRec)
	testutil.FailErr(t, "insert worker record", q.InsertWorker(ctx, db.InsertWorkerParams{
		ID:           recordID,
		ProjectID:    projectID,
		SessionID:    sessionID,
		Name:         "reviewer-wire",
		AgentType:    "reviewer",
		ScopeMode:    "read",
		CharterJson:  "{}",
		FilesJson:    "[]",
		CriteriaJson: "[]",
		OperationID:  "op-worker-1",
		CreatedAt:    now,
		UpdatedAt:    now,
	}))
	testutil.FailErr(t, "insert worker round", q.InsertWorkerRound(ctx, db.InsertWorkerRoundParams{
		WorkerID:        recordID,
		Ordinal:         2,
		StartedBy:       string(api.WorkerRoundStartedByDispatch),
		JobID:           jobWithRec,
		ExecutionTarget: "local",
		OperationID:     "op-round-2",
		CreatedAt:       now,
		Brief:           "round two",
	}))
	insertJob(jobNoRec)

	outbox := &recordingOutbox{}
	reader := jobstate.Reader{}
	testutil.FailErr(t, "enqueue job with record", reader.EnqueueJobEventTx(ctx, tx, outbox, jobWithRec))
	testutil.FailErr(t, "enqueue job without record", reader.EnqueueJobEventTx(ctx, tx, outbox, jobNoRec))

	if len(outbox.events) != 2 {
		t.Fatalf("enqueued events = %d want 2", len(outbox.events))
	}
	withRec := outbox.events[0]
	if outbox.topics[0] != api.EventTopicWorker ||
		withRec.WorkerID != jobWithRec ||
		withRec.WorkerRecordID != recordID ||
		withRec.WorkerRecordID == withRec.WorkerID ||
		withRec.WorkerName != "reviewer-wire" ||
		withRec.Round != 2 {
		t.Fatalf("job-with-record outbox event = %+v", withRec)
	}
	withoutRec := outbox.events[1]
	if outbox.topics[1] != api.EventTopicWorker ||
		withoutRec.WorkerID != jobNoRec ||
		withoutRec.WorkerRecordID != "" {
		t.Fatalf("job-without-record outbox event = %+v", withoutRec)
	}
}
