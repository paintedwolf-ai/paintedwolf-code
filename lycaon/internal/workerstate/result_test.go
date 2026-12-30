package workerstate

import (
	"github.com/lycaon/lycaon/pkg/api"
	"testing"
)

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
