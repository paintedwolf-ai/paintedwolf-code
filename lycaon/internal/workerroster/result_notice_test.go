package workerroster_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultNotice reads live disposition and acknowledged state from workerrecords
// so kick delivery reflects mutations that happened after the worker finished.
func TestResultNoticeIncludesLiveDispositionAndAcknowledged(t *testing.T) {
	f := newFixture(t)
	wID := f.worker(t, "builder", "implementer")
	f.admit(t, wID, "job-1", api.WorkerStatusRunning)
	f.settle(t, wID, "job-1", "cp-1", []string{"src/app.go"})

	// 1. Initially pending + unacknowledged.
	notice, ok, err := f.source.ResultNotice(t.Context(), "job-1")
	testutil.FailErr(t, "ResultNotice pending", err)
	if !ok {
		t.Fatal("expected ResultNotice ok=true")
	}
	if notice["disposition"] != "pending" || notice["acknowledged"] != false {
		t.Fatalf("pending notice = %#v, want disposition=pending acknowledged=false", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-1"); err != nil || !ok || disp != "pending" || ack {
		t.Fatalf("pending ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}

	// 2. Landed, not yet acknowledged.
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('landed-1', 'job-1', '/repo', ?)`, now())
	testutil.FailErr(t, "insert landed_changes", err)
	_, err = f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "land-1"}, "result-job-1", workerrecords.Change{
		State: workerrecords.ChangeLanded, LandedChangeID: "landed-1",
	})
	testutil.FailErr(t, "SetChange landed", err)
	notice, ok, err = f.source.ResultNotice(t.Context(), "job-1")
	testutil.FailErr(t, "ResultNotice landed", err)
	if !ok || notice["disposition"] != "landed" || notice["acknowledged"] != false {
		t.Fatalf("landed notice = %#v, want disposition=landed acknowledged=false", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-1"); err != nil || !ok || disp != "landed" || ack {
		t.Fatalf("landed ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}

	// 3. Acknowledged after landing.
	_, err = f.records.AccountResult(t.Context(), f.coord, workerrecords.Op{ID: "ack-1"}, "result-job-1")
	testutil.FailErr(t, "AccountResult", err)
	notice, ok, err = f.source.ResultNotice(t.Context(), "job-1")
	testutil.FailErr(t, "ResultNotice landed+ack", err)
	if !ok || notice["disposition"] != "landed" || notice["acknowledged"] != true {
		t.Fatalf("landed+ack notice = %#v, want disposition=landed acknowledged=true", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-1"); err != nil || !ok || disp != "landed" || !ack {
		t.Fatalf("landed+ack ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}

	// 4. Read-only / no-checkpoint result starts as disposition=none, acknowledged=false.
	wRead := f.worker(t, "researcher", "explorer")
	f.admit(t, wRead, "job-2", api.WorkerStatusRunning)
	f.settle(t, wRead, "job-2", "", nil)

	notice, ok, err = f.source.ResultNotice(t.Context(), "job-2")
	testutil.FailErr(t, "ResultNotice none", err)
	if !ok || notice["disposition"] != "none" || notice["acknowledged"] != false {
		t.Fatalf("none notice = %#v, want disposition=none acknowledged=false", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-2"); err != nil || !ok || disp != "none" || ack {
		t.Fatalf("none ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}
}

func TestResultNoticeIncludesNextRoundAndNextRefused(t *testing.T) {
	f := newFixture(t)
	wNext := f.worker(t, "builder-next", "implementer")
	f.admit(t, wNext, "job-next", api.WorkerStatusRunning)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-job-next", "job-next", now())
	testutil.FailErr(t, "insert next result", err)
	_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(timelayout.Format(time.Now().UTC())),
		CheckpointID: "cp-next",
		NextRound:    sql.NullInt64{Int64: 2, Valid: true},
		JobID:        "job-next",
	})
	testutil.FailErr(t, "settle next_round", err)
	f.jobs["job-next"] = &api.WorkerTask{ID: "job-next", ParentSessionID: "coord", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"src/part.go"}},
	}}
	notice, ok, err := f.source.ResultNotice(t.Context(), "job-next")
	testutil.FailErr(t, "ResultNotice next_round", err)
	if !ok || notice["next_round"] != int64(2) {
		t.Fatalf("next_round notice = %#v, want next_round=2", notice)
	}

	wRefused := f.worker(t, "builder-refused", "implementer")
	f.admit(t, wRefused, "job-refused", api.WorkerStatusRunning)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-job-refused", "job-refused", now())
	testutil.FailErr(t, "insert refused result", err)
	_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(timelayout.Format(time.Now().UTC())),
		CheckpointID: "cp-refused",
		NextRefused:  string(workerstate.RefusalResultsWaiting),
		JobID:        "job-refused",
	})
	testutil.FailErr(t, "settle next_refused", err)
	f.jobs["job-refused"] = &api.WorkerTask{ID: "job-refused", ParentSessionID: "coord", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"src/part.go"}},
	}}
	notice, ok, err = f.source.ResultNotice(t.Context(), "job-refused")
	testutil.FailErr(t, "ResultNotice next_refused", err)
	if !ok || notice["next_refused"] != string(workerstate.RefusalResultsWaiting) {
		t.Fatalf("next_refused notice = %#v, want next_refused=%q", notice, workerstate.RefusalResultsWaiting)
	}
}
