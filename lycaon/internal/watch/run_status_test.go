package watch

import "testing"

func TestOnlyAdmittedUnsettledRunsAreUnderway(t *testing.T) {
	statuses := []WatchRunStatus{RunPending, RunQueued, RunRunning, RunWaitingForOwner, RunCompleted, RunFailed, RunFenced,
		RunCanceled, RunSkippedOverlap, RunSkippedUnchanged, RunSkippedDailyCap, RunSkippedBusy, RunMissed}
	for _, status := range statuses {
		want := status == RunQueued || status == RunRunning || status == RunWaitingForOwner
		if status.Underway() != want {
			t.Errorf("%q underway=%v", status, status.Underway())
		}
	}
	if WatchRunStatus("undeclared").Underway() {
		t.Fatal("an undeclared run status must not be shown as the active run")
	}
}
