package api

import "testing"

func TestWorkerOutputReadyAndState(t *testing.T) {
	readScope := &TaskScope{Mode: TaskScopeModeRead}
	writeScope := &TaskScope{Mode: TaskScopeModeWrite}

	cases := []struct {
		name      string
		task      *WorkerTask
		wantReady bool
		wantState WorkerDependencyState
	}{
		{name: "nil", task: nil, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "pending read", task: &WorkerTask{Status: WorkerStatusPending, Scope: readScope}, wantReady: false, wantState: WorkerDependencyStateWaiting},
		{name: "running write", task: &WorkerTask{Status: WorkerStatusRunning, Scope: writeScope}, wantReady: false, wantState: WorkerDependencyStateWaiting},
		{name: "failed write", task: &WorkerTask{Status: WorkerStatusFailed, Scope: writeScope, MergeStatus: WorkerMergeStatusAborted}, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "canceled write", task: &WorkerTask{Status: WorkerStatusCanceled, Scope: writeScope, MergeStatus: WorkerMergeStatusAborted}, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "complete nil result", task: &WorkerTask{Status: WorkerStatusComplete, Scope: readScope}, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "complete read complete", task: &WorkerTask{Status: WorkerStatusComplete, Scope: readScope, Result: &WorkerResult{Status: "complete"}}, wantReady: true, wantState: WorkerDependencyStateReady},
		{name: "complete read open", task: &WorkerTask{Status: WorkerStatusComplete, Scope: readScope, Result: &WorkerResult{Status: "open"}}, wantReady: true, wantState: WorkerDependencyStateReady},
		{name: "complete read partial", task: &WorkerTask{Status: WorkerStatusComplete, Scope: readScope, Result: &WorkerResult{Status: "partial"}}, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "complete write pending", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusPending}, wantReady: false, wantState: WorkerDependencyStateWaiting},
		{name: "complete write applying", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusApplying}, wantReady: false, wantState: WorkerDependencyStateWaiting},
		{name: "complete write rebasing", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusRebasing}, wantReady: false, wantState: WorkerDependencyStateWaiting},
		{name: "complete write merged", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusMerged}, wantReady: true, wantState: WorkerDependencyStateReady},
		{name: "complete write aborted no changes", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusAborted}, wantReady: true, wantState: WorkerDependencyStateReady},
		{name: "open write aborted no changes", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "open"}, MergeStatus: WorkerMergeStatusAborted}, wantReady: true, wantState: WorkerDependencyStateReady},
		{name: "partial write aborted", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "partial"}, MergeStatus: WorkerMergeStatusAborted}, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "complete write rejected", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusRejected}, wantReady: false, wantState: WorkerDependencyStateBlocked},
		{name: "complete write orphaned", task: &WorkerTask{Status: WorkerStatusComplete, Scope: writeScope, Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusOrphaned}, wantReady: false, wantState: WorkerDependencyStateBlocked},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkerOutputReady(tc.task); got != tc.wantReady {
				t.Fatalf("WorkerOutputReady = %v, want %v", got, tc.wantReady)
			}
			if got := WorkerOutputState(tc.task); got != tc.wantState {
				t.Fatalf("WorkerOutputState = %q, want %q", got, tc.wantState)
			}
		})
	}
}

func TestWorkerAssignmentReadyAndState(t *testing.T) {
	writeScope := &TaskScope{Mode: TaskScopeModeWrite}
	abortedComplete := &WorkerTask{
		Status: WorkerStatusComplete, Scope: writeScope,
		Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusAborted,
	}
	rejectedComplete := &WorkerTask{
		Status: WorkerStatusComplete, Scope: writeScope,
		Result: &WorkerResult{Status: "complete"}, MergeStatus: WorkerMergeStatusRejected,
	}

	cases := []struct {
		name      string
		facts     WorkerAssignmentFacts
		wantReady bool
		wantState WorkerDependencyState
	}{
		{
			name:      "final no-change round with all earlier changes landed",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete, LatestChangedState: "landed"},
			wantReady: true, wantState: WorkerDependencyStateReady,
		},
		{
			name:      "final no-change round with no prior changes",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete},
			wantReady: true, wantState: WorkerDependencyStateReady,
		},
		{
			name:      "final no-change round after rejected changes is blocked",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete, LatestChangedState: "rejected"},
			wantReady: false, wantState: WorkerDependencyStateBlocked,
		},
		{
			name:      "final no-change round after rejected changes with earlier open changes is blocked",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete, HasUnlandedChanges: true, LatestChangedState: "rejected"},
			wantReady: false, wantState: WorkerDependencyStateBlocked,
		},
		{
			name:      "final no-change round with earlier changes still open or shelved",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete, HasUnlandedChanges: true, LatestChangedState: "shelved"},
			wantReady: false, wantState: WorkerDependencyStateWaiting,
		},
		{
			name:      "final no-change round with latest changed state open",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete, LatestChangedState: "open"},
			wantReady: false, wantState: WorkerDependencyStateWaiting,
		},
		{
			name:      "latest round unsettled holds dependent even if job looks complete",
			facts:     WorkerAssignmentFacts{LatestJob: abortedComplete, LatestRoundUnsettled: true},
			wantReady: false, wantState: WorkerDependencyStateWaiting,
		},
		{
			name:      "rejected latest round is blocked even when earlier changes are unlanded",
			facts:     WorkerAssignmentFacts{LatestJob: rejectedComplete, HasUnlandedChanges: true},
			wantReady: false, wantState: WorkerDependencyStateBlocked,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkerAssignmentReady(tc.facts); got != tc.wantReady {
				t.Fatalf("WorkerAssignmentReady = %v, want %v", got, tc.wantReady)
			}
			if got := WorkerAssignmentState(tc.facts); got != tc.wantState {
				t.Fatalf("WorkerAssignmentState = %q, want %q", got, tc.wantState)
			}
		})
	}
}
