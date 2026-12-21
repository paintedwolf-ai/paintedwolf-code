package workerroster_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	wID := f.worker(t, "builder", "implementer")
	f.admit(t, wID, "job-next", api.WorkerStatusRunning)
	f.settle(t, wID, "job-next", "cp-next", []string{"src/part.go"})

	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET next_round = 2 WHERE job_id = 'job-next'`)
	testutil.FailErr(t, "set next_round", err)
	notice, ok, err := f.source.ResultNotice(t.Context(), "job-next")
	testutil.FailErr(t, "ResultNotice next_round", err)
	if !ok || notice["next_round"] != int64(2) {
		t.Fatalf("next_round notice = %#v, want next_round=2", notice)
	}

	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET next_round = NULL, next_refused = 'results_waiting' WHERE job_id = 'job-next'`)
	testutil.FailErr(t, "set next_refused", err)
	notice, ok, err = f.source.ResultNotice(t.Context(), "job-next")
	testutil.FailErr(t, "ResultNotice next_refused", err)
	if !ok || notice["next_refused"] != "results_waiting" {
		t.Fatalf("next_refused notice = %#v, want next_refused=results_waiting", notice)
	}
}
