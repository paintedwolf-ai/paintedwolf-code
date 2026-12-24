package watch

import "testing"

func TestOnlyAdmittedUnsettledRunsAreIsActive(t *testing.T) {
	statuses := []WatchRunStatus{RunPending, RunQueued, RunRunning, RunWaitingForOwner, RunCompleted, RunFailed, RunFenced,
		RunCanceled, RunSkippedOverlap, RunSkippedUnchanged, RunSkippedDailyCap, RunSkippedBusy, RunMissed}
	for _, status := range statuses {
		want := status == RunQueued || status == RunRunning || status == RunWaitingForOwner
		if status.IsActive() != want {
			t.Errorf("%q active=%v", status, status.IsActive())
		}
	}
	if WatchRunStatus("undeclared").IsActive() {
		t.Fatal("an undeclared run status must not be shown as the active run")
	}
}
