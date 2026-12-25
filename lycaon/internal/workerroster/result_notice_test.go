package workerroster_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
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

	task := f.jobs["job-1"]
	delete(f.jobs, "job-1")
	if notice, _, err := f.source.ResultNotice(t.Context(), "job-1"); err == nil || notice != nil {
		t.Fatal("known round lost its worker job without a retryable error")
	}
	if _, _, ok, err := f.source.ResultFacts(t.Context(), "job-1"); err == nil || ok {
		t.Fatal("ResultFacts hid missing worker job for known round without an error")
	}
	readErr := errors.New("worker job read failed")
	origJobs := f.source.Reader.Jobs
	f.source.Reader.Jobs = failingJobs{Jobs: origJobs, err: readErr}
	if _, _, ok, err := f.source.ResultFacts(t.Context(), "job-1"); !errors.Is(err, readErr) || ok {
		t.Fatalf("ResultFacts on read error = (ok=%v, err=%v), want ok=false err=%v", ok, err, readErr)
	}
	if notice, _, err := f.source.ResultNotice(t.Context(), "job-1"); !errors.Is(err, readErr) || notice != nil {
		t.Fatalf("ResultNotice on read error = (notice=%v, err=%v), want nil err=%v", notice, err, readErr)
	}
	f.source.Reader.Jobs = origJobs
	task.Attempt = 3
	f.jobs["job-1"] = task
	notice, attempt, err := f.source.ResultNotice(t.Context(), "job-1")
	testutil.FailErr(t, "ResultNotice pending", err)
	if notice == nil || attempt != task.Attempt {
		t.Fatalf("result notice attempt=%d, want %d", attempt, task.Attempt)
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
	notice, _, err = f.source.ResultNotice(t.Context(), "job-1")
	testutil.FailErr(t, "ResultNotice landed", err)
	if notice == nil || notice["disposition"] != "landed" || notice["acknowledged"] != false {
		t.Fatalf("landed notice = %#v, want disposition=landed acknowledged=false", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-1"); err != nil || !ok || disp != "landed" || ack {
		t.Fatalf("landed ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}

	// 3. Acknowledged after landing.
	_, err = f.records.AccountResult(t.Context(), f.coord, workerrecords.Op{ID: "ack-1"}, "result-job-1")
	testutil.FailErr(t, "AccountResult", err)
	notice, _, err = f.source.ResultNotice(t.Context(), "job-1")
	testutil.FailErr(t, "ResultNotice landed+ack", err)
	if notice == nil || notice["disposition"] != "landed" || notice["acknowledged"] != true {
		t.Fatalf("landed+ack notice = %#v, want disposition=landed acknowledged=true", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-1"); err != nil || !ok || disp != "landed" || !ack {
		t.Fatalf("landed+ack ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}

	// 4. Read-only / no-checkpoint result starts as disposition=none, acknowledged=false.
	wRead := f.worker(t, "researcher", "explorer")
	f.admit(t, wRead, "job-2", api.WorkerStatusRunning)
	f.settle(t, wRead, "job-2", "", nil)

	notice, _, err = f.source.ResultNotice(t.Context(), "job-2")
	testutil.FailErr(t, "ResultNotice none", err)
	if notice == nil || notice["disposition"] != "none" || notice["acknowledged"] != false {
		t.Fatalf("none notice = %#v, want disposition=none acknowledged=false", notice)
	}
	if disp, ack, ok, err := f.source.ResultFacts(t.Context(), "job-2"); err != nil || !ok || disp != "none" || ack {
		t.Fatalf("none ResultFacts = (%q, %v, %v, %v)", disp, ack, ok, err)
	}
}

type failingJobs struct {
	workerops.Jobs
	err error
}

func (f failingJobs) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, f.err
}
