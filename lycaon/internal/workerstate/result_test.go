package workerstate

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestDeriveResultMatrix(t *testing.T) {
	settled := &Round{Settled: true, Reported: true}
	working := &Round{}
	asking := &Round{DecisionPending: true}

	workerCases := []struct {
		name           string
		facts          Facts
		blocksAll      bool
		laterUnsettled bool
	}{
		{"idle", Facts{Latest: settled}, false, false},
		{"delivered_open", Facts{Latest: settled, OpenChanges: true}, false, false},
		{"failed_with_changes", Facts{Latest: &Round{Settled: true}, OpenChanges: true}, false, false},
		{"working", Facts{Latest: working, OpenChanges: true}, false, true},
		{"working_queued", Facts{Latest: &Round{Queued: true}, OpenChanges: true}, false, true},
		{"working_parked", Facts{Latest: &Round{Parked: true}, OpenChanges: true}, false, true},
		{"asking", Facts{Latest: asking, OpenChanges: true}, false, true},
		{"waiting", Facts{Latest: &Round{Held: true}, OpenChanges: true}, false, true},
		{"recovering", Facts{Recovery: RecoveryNeeded, Latest: settled, OpenChanges: true}, true, false},
		{"closed", Facts{Closed: true, Latest: settled, OpenChanges: true}, false, false},
		{"session_unusable", Facts{Closed: true, SessionUnusable: true, Latest: settled, OpenChanges: true}, false, false},
	}

	for _, wc := range workerCases {
		for _, settledRes := range []bool{false, true} {
			for _, change := range AllResultChangeValues() {
				for _, reviewable := range []bool{false, true} {
					for _, accounted := range []bool{false, true} {
						for _, laterOpen := range []bool{false, true} {
							for _, inFlight := range []bool{false, true} {
								rf := ResultFacts{
									Settled:             settledRes,
									Change:              change,
									Reviewable:          reviewable,
									Accounted:           accounted,
									LaterRoundUnsettled: laterOpen,
									PromotionInFlight:   inFlight,
								}
								got := DeriveResult(wc.facts, rf)
								if wc.blocksAll || !settledRes {
									if len(got) != 0 {
										t.Fatalf("worker=%s rf=%+v: got %v, want empty", wc.name, rf, got)
									}
									continue
								}
								later := laterOpen || wc.laterUnsettled
								hasActiveChanges := change == ResultChangeOpen || change == ResultChangeShelved
								wantPreview := hasActiveChanges
								wantReview := hasActiveChanges && reviewable
								wantPromote := hasActiveChanges && !inFlight
								wantReject := hasActiveChanges && !later && !inFlight
								wantShelve := change == ResultChangeOpen && !later && !inFlight
								wantAccount := !accounted

								checkOp := func(op Operation, want bool) {
									t.Helper()
									if slices.Contains(got, op) != want {
										t.Fatalf("worker=%s rf=%+v: op %s admitted=%v want %v (got=%v)", wc.name, rf, op, !want, want, got)
									}
								}
								checkOp(OpPreview, wantPreview)
								checkOp(OpReview, wantReview)
								checkOp(OpPromote, wantPromote)
								checkOp(OpReject, wantReject)
								checkOp(OpShelve, wantShelve)
								checkOp(OpAccount, wantAccount)
							}
						}
					}
				}
			}
		}
	}
}

func TestRoundChange(t *testing.T) {
	cases := []struct {
		name string
		in   RoundChangeFacts
		want ResultChange
	}{
		{"checkpoint open", RoundChangeFacts{HasCheckpoint: true}, ResultChangeOpen},
		{"checkpoint landed", RoundChangeFacts{HasCheckpoint: true, ChangeState: "landed"}, ResultChangeLanded},
		{"checkpoint merged", RoundChangeFacts{HasCheckpoint: true, MergeStatus: api.WorkerMergeStatusMerged}, ResultChangeLanded},
		{"checkpoint shelved", RoundChangeFacts{HasCheckpoint: true, ChangeState: "shelved"}, ResultChangeShelved},
		{"checkpoint rejected disp", RoundChangeFacts{HasCheckpoint: true, ChangeState: "rejected"}, ResultChangeRejected},
		{"checkpoint rejected merge", RoundChangeFacts{HasCheckpoint: true, MergeStatus: api.WorkerMergeStatusRejected}, ResultChangeRejected},
		{"checkpoint orphaned merge", RoundChangeFacts{HasCheckpoint: true, MergeStatus: api.WorkerMergeStatusOrphaned}, ResultChangeRejected},
		{"legacy pending write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusPending}, ResultChangeOpen},
		{"legacy applying write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusApplying}, ResultChangeOpen},
		{"legacy rebasing write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusRebasing}, ResultChangeOpen},
		{"legacy merged write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusMerged}, ResultChangeLanded},
		{"legacy rejected write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusRejected}, ResultChangeRejected},
		{"legacy orphaned write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusOrphaned}, ResultChangeRejected},
		{"legacy shelved write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusPending, ChangeState: "shelved"}, ResultChangeShelved},
		{"legacy landed disp", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusPending, ChangeState: "landed"}, ResultChangeLanded},
		{"legacy aborted write", RoundChangeFacts{WriteScope: true, MergeStatus: api.WorkerMergeStatusAborted}, ResultChangeNone},
		{"legacy empty write", RoundChangeFacts{WriteScope: true}, ResultChangeNone},
		{"read scope pending ignored", RoundChangeFacts{WriteScope: false, MergeStatus: api.WorkerMergeStatusPending}, ResultChangeNone},
	}
	for _, tc := range cases {
		if got := RoundChange(tc.in); got != tc.want {
			t.Errorf("%s: RoundChange(%+v) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}
