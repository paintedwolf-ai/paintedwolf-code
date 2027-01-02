package api

import (
	"cmp"
	"slices"
	"testing"
)

func TestSessionIsWorkerChild(t *testing.T) {
	if (&Session{ParentSessionID: "parent-1"}).IsWorkerChild() != true {
		t.Fatal("child session")
	}
	if (&Session{ID: "coord-1"}).IsWorkerChild() {
		t.Fatal("coordinator session")
	}
	var nilSess *Session
	if nilSess.IsWorkerChild() {
		t.Fatal("nil session")
	}
}

func TestWorkerTaskLegStatusUsesHostGrade(t *testing.T) {
	t.Parallel()
	statuses, legs := AllWorkerStatusValues(), AllCompletionLegStatusValues()
	if !slices.Contains(statuses, WorkerStatusComplete) || !WorkerStatusComplete.IsTerminal() ||
		!slices.Contains(legs, CompletionLegStatusComplete) || len(legs) < 2 {
		t.Fatal("worker lifecycle must support both full and unfinished host grades")
	}
	reachable := map[string]bool{}
	check := func(task WorkerTask, want string, success bool) {
		t.Helper()
		got := WorkerTaskLegStatus(task)
		if got != want || WorkerReviewSucceeded(task) != success {
			t.Fatalf("worker %q with grade %q: leg %q, review success %v", task.Status, want, got, WorkerReviewSucceeded(task))
		}
		if task.Status.IsTerminal() && (want == WorkerLegUnreported || task.Status != WorkerStatusComplete || slices.Contains(legs, CompletionLegStatus(want))) {
			reachable[got] = true
		}
	}
	for _, status := range append(statuses, "", "future") {
		task := WorkerTask{Status: status}
		missing := string(status)
		if status == WorkerStatusComplete {
			missing = WorkerLegUnreported
		}
		check(task, missing, false)
		task.Result = &WorkerResult{}
		check(task, missing, false)
		for _, leg := range append(legs, "", "future_grade") {
			task.Result.CompletionReport = &WorkerCompletionReport{LegStatus: leg}
			want := string(status)
			if status == WorkerStatusComplete {
				want = cmp.Or(string(leg), WorkerLegUnreported)
			}
			check(task, want, status == WorkerStatusComplete && leg == CompletionLegStatusComplete)
		}
	}
	outcomes := WorkerLegOutcomes()
	if len(outcomes) != len(reachable) {
		t.Fatalf("terminal outcomes %v, reachable grades %v", outcomes, reachable)
	}
	for _, outcome := range outcomes {
		if !reachable[outcome] {
			t.Fatalf("unreachable or duplicate terminal outcome %q", outcome)
		}
		delete(reachable, outcome)
	}
}

func TestReviewSettlementRequiresClosedOverlay(t *testing.T) {
	t.Parallel()
	task := WorkerTask{Status: WorkerStatusComplete, Result: &WorkerResult{
		CompletionReport: &WorkerCompletionReport{LegStatus: CompletionLegStatusComplete},
	}}
	if WorkerTaskOverlayOpen(nil) {
		t.Fatal("missing task held a write overlay")
	}
	const unknown WorkerMergeStatus = "future"
	for _, merge := range append(AllWorkerMergeStatusValues(), "", unknown) {
		task.MergeStatus = merge
		if err := ValidateWorkerMergeStatus(merge); (err != nil) != (merge == unknown) {
			t.Fatalf("merge %q storage acceptance mismatch: %v", merge, err)
		}
		wantOpen := merge == unknown || slices.Contains(WorkerMergeStatusInFlightValues(), merge)
		for _, status := range append(AllWorkerStatusValues(), "", "future") {
			if status == WorkerStatusComplete {
				continue
			}
			stale := task
			stale.Status = status
			wantStaleOpen := status.IsTerminal() && wantOpen
			if WorkerTaskOverlayOpen(&stale) != wantStaleOpen || WorkerReviewSucceeded(stale) {
				t.Errorf("stale grade on %q with merge %q: open=%v (want %v), review success=%v", status, merge, WorkerTaskOverlayOpen(&stale), wantStaleOpen, WorkerReviewSucceeded(stale))
			}
		}
		if WorkerTaskOverlayOpen(&task) != wantOpen || WorkerReviewSucceeded(task) == wantOpen {
			t.Errorf("merge %q: open=%v, review success=%v", merge, WorkerTaskOverlayOpen(&task), WorkerReviewSucceeded(task))
		}
	}
}
