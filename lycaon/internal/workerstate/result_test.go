package workerstate

import (
	"slices"
	"testing"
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
		{"closed", Facts{Closed: true, Latest: settled, OpenChanges: true}, true, false},
		{"session_unusable", Facts{Closed: true, SessionUnusable: true, Latest: settled, OpenChanges: true}, true, false},
	}

	for _, wc := range workerCases {
		for _, settledRes := range []bool{false, true} {
			for _, hasCP := range []bool{false, true} {
				for _, change := range AllResultChangeValues() {
					for _, accounted := range []bool{false, true} {
						for _, laterOpen := range []bool{false, true} {
							for _, inFlight := range []bool{false, true} {
								rf := ResultFacts{
									Settled:             settledRes,
									HasCheckpoint:       hasCP,
									Change:              change,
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
								hasActiveChanges := hasCP && (change == ResultChangeOpen || change == ResultChangeShelved)
								wantPreview := hasActiveChanges
								wantReview := hasActiveChanges
								wantPromote := hasActiveChanges && !inFlight
								wantReject := hasActiveChanges && !later && !inFlight
								wantShelve := hasCP && change == ResultChangeOpen && !later && !inFlight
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
