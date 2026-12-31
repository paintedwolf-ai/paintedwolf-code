package jobstate_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEnqueueJobEventTxProjectsPublicResultThroughOutboxAndPreservesDurableSettlement(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	const (
		projectID        = "11111111-1111-4111-8111-111111111111"
		sessionID        = "22222222-2222-4222-8222-222222222222"
		jobID            = "job-event-public"
		sourceRevision   = "synthetic-rev-0001"
		sourceRootDigest = "synthetic-digest-0002"
		settledCheckID   = "synthetic-check-0003"
	)
	testdbseed.InsertProject(t, store, projectID)
	testdbseed.InsertSession(t, store, sessionID, projectID)
	now := timelayout.Format(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))

	durableResult := api.WorkerResult{
		Summary:  "completed synthetic check",
		Response: "ordinary response text",
		ChangeReport: &api.WorkerChangeReport{
			ChangedPaths:     []string{"pkg/sample.go"},
			WorkspaceDirty:   true,
			SourceRevision:   sourceRevision,
			SourceRootDigest: sourceRootDigest,
			SettledCheckIds:  []string{settledCheckID},
			MutationTools:    []string{"edit_file"},
			SurveyTools:      []string{"read_file"},
			ReceiptCount:     2,
			DiffStat:         []api.WorkerDiffStat{{Path: "pkg/sample.go", Insertions: 4, Deletions: 1}},
		},
	}
	resultJSON, err := json.Marshal(durableResult)
	testutil.FailErr(t, "marshal durable result", err)

	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)
	defer func() { _ = tx.Rollback() }()

	q := db.New(tx)
	testutil.FailErr(t, "insert worker job", q.InsertWorkerJob(ctx, db.InsertWorkerJobParams{
		ID:              jobID,
		ProjectID:       projectID,
		WorkspacePath:   "/tmp/ws",
		WorkspaceKey:    "ws-" + jobID,
		ParentSessionID: db.NullString(sessionID),
		ExecutionTarget: "local",
		Attempt:         1,
		AgentType:       "reviewer",
		ScopeJson:       db.NullString(`{"mode":"write","paths":["pkg/sample.go"]}`),
		Status:          string(api.WorkerStatusComplete),
		Prompt:          "verify report projection",
		Brief:           "verify report projection",
		CreatedAt:       now,
	}))
	_, err = tx.ExecContext(ctx, `UPDATE worker_jobs SET result_json = ? WHERE id = ?`, string(resultJSON), jobID)
	testutil.FailErr(t, "store result_json", err)

	outbox := eventoutbox.New(store, nil)
	reader := jobstate.Reader{}
	testutil.FailErr(t, "enqueue worker event", reader.EnqueueJobEventTx(ctx, tx, outbox, jobID))
	testutil.FailErr(t, "commit tx", tx.Commit())

	var topic, rawJSON string
	testutil.FailErr(t, "read outbox row",
		store.QueryRowContext(ctx, `SELECT topic, data_json FROM event_outbox WHERE facet = ?`, jobID).Scan(&topic, &rawJSON))
	if topic != string(api.EventTopicWorker) {
		t.Fatalf("outbox topic = %q, want %q", topic, api.EventTopicWorker)
	}
	for _, secret := range []string{sourceRevision, sourceRootDigest, settledCheckID, "source_revision", "source_root_digest", "settled_check_ids"} {
		if strings.Contains(rawJSON, secret) {
			t.Fatalf("outbox payload leaked host settlement field %q: %s", secret, rawJSON)
		}
	}

	var decoded api.WorkerEvent
	testutil.FailErr(t, "decode outbox WorkerEvent", json.Unmarshal([]byte(rawJSON), &decoded))
	if decoded.Scope == nil || decoded.Scope.Mode != api.TaskScopeModeWrite || !slices.Equal(decoded.Scope.Paths, []string{"pkg/sample.go"}) {
		t.Fatalf("decoded outbox event missing folder scope: %+v", decoded.Scope)
	}
	if decoded.WorkspaceKind != api.WorkerWorkspaceKindOwnFolder {
		t.Fatalf("decoded outbox event workspace_kind = %q, want %q", decoded.WorkspaceKind, api.WorkerWorkspaceKindOwnFolder)
	}
	if decoded.Result == nil || decoded.Result.ChangeReport == nil {
		t.Fatalf("decoded event missing result/change_report: %+v", decoded)
	}
	cr := decoded.Result.ChangeReport
	if cr.SourceRevision != "" || cr.SourceRootDigest != "" || len(cr.SettledCheckIds) != 0 {
		t.Fatalf("decoded change_report retained settlement metadata: %+v", cr)
	}
	if decoded.Result.Summary != durableResult.Summary ||
		decoded.Result.Response != durableResult.Response ||
		!slices.Equal(cr.ChangedPaths, []string{"pkg/sample.go"}) ||
		!cr.WorkspaceDirty ||
		!slices.Equal(cr.MutationTools, []string{"edit_file"}) ||
		!slices.Equal(cr.SurveyTools, []string{"read_file"}) ||
		cr.ReceiptCount != 2 ||
		len(cr.DiffStat) != 1 || cr.DiffStat[0].Insertions != 4 || cr.DiffStat[0].Deletions != 1 {
		t.Fatalf("decoded ordinary report data altered: %+v / %+v", decoded.Result, cr)
	}

	// Durable job row must retain host settlement metadata untouched.
	row, err := db.New(store).GetWorkerJob(ctx, jobID)
	testutil.FailErr(t, "reread durable job", err)
	task, err := reader.FromRow(ctx, store, row)
	testutil.FailErr(t, "decode durable job", err)
	if task.Result == nil || task.Result.ChangeReport == nil {
		t.Fatalf("durable task missing result/change_report: %+v", task)
	}
	if task.Result.ChangeReport.SourceRevision != sourceRevision ||
		task.Result.ChangeReport.SourceRootDigest != sourceRootDigest ||
		!slices.Equal(task.Result.ChangeReport.SettledCheckIds, []string{settledCheckID}) {
		t.Fatalf("durable settlement metadata was modified: %+v", task.Result.ChangeReport)
	}

	// Nil result and result without ChangeReport pass through without panicking.
	if evNil := jobstate.JobEvent(api.WorkerTask{ID: "job-nil"}); evNil.Result != nil {
		t.Fatalf("nil result became non-nil: %+v", evNil.Result)
	}
	plain := &api.WorkerResult{Summary: "plain summary", Response: "plain response"}
	evPlain := jobstate.JobEvent(api.WorkerTask{ID: "job-plain", Result: plain})
	if evPlain.Result == nil || evPlain.Result.Summary != "plain summary" || evPlain.Result.ChangeReport != nil {
		t.Fatalf("plain result altered: %+v", evPlain.Result)
	}
}
