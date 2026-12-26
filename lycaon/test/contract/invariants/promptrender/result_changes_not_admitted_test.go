package promptrender

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// Invariant I8 + P35: RESULT_CHANGES_NOT_ADMITTED routes must follow the
// operation asked for and the named result's own change state, not the
// worker's state alone. Every route the refusal shows must be admitted for
// that state and capable of unblocking or guiding the coordinator truthfully.
func TestResultChangesNotAdmittedRoutesMatchAdmittedOperations(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	s, err := LoadStock(ctx)
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	coordStates, err := hoststate.CoordinatorStates(ctx)
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		t.Fatalf("WorkerStates: %v", err)
	}
	cells, err := buildOARAuthorityCells(ctx, s, coordStates, workerStates)
	if err != nil {
		t.Fatalf("buildOARAuthorityCells: %v", err)
	}
	harness, err := oarproducers.NewHarness(s.Catalog, s.Schemas, s.Engine())
	if err != nil {
		t.Fatalf("NewHarness: %v", err)
	}

	var coordCell oarproducers.AuthCell
	var foundCell bool
	for _, c := range selectBoundedWorkerRejectionCells(cells) {
		if c.Role == "coordinator" && slices.Contains(c.Auth.Offered, "worker_cancel") && slices.Contains(c.Auth.Offered, "pack_board") {
			coordCell = c
			foundCell = true
			break
		}
	}
	if !foundCell {
		t.Fatal("no coordinator AuthCell with worker_cancel and pack_board")
	}

	workerCases := []struct {
		name           string
		facts          workerstate.Facts
		laterUnsettled bool
	}{
		{"working", workerstate.Facts{Latest: &workerstate.Round{}}, true},
		{"asking", workerstate.Facts{Latest: &workerstate.Round{DecisionPending: true}}, true},
		{"waiting", workerstate.Facts{Latest: &workerstate.Round{Held: true}}, true},
		{"delivered", workerstate.Facts{Latest: &workerstate.Round{Settled: true, Reported: true}}, false},
		{"failed", workerstate.Facts{Latest: &workerstate.Round{Settled: true, Reported: false}}, false},
		{"recovering", workerstate.Facts{Recovery: workerstate.RecoveryNeeded, Latest: &workerstate.Round{Settled: true, Reported: true}}, false},
		{"unreadable", workerstate.Facts{Recovery: workerstate.RecordUnavailable, Latest: &workerstate.Round{}}, true},
		{"closed", workerstate.Facts{Closed: true, Latest: &workerstate.Round{Settled: true, Reported: true}}, false},
	}

	opTools := []struct {
		op   workerstate.Operation
		tool string
	}{
		{workerstate.OpPreview, "preview_overlay"},
		{workerstate.OpPromote, "promote_overlay"},
		{workerstate.OpReject, "reject_overlay"},
		{workerstate.OpShelve, "shelve_overlay"},
	}

	for _, wc := range workerCases {
		view := workerstate.Derive(wc.facts)
		for _, change := range workerstate.AllResultChangeValues() {
			for _, inFlight := range []bool{false, true} {
				if inFlight && change != workerstate.ResultChangeOpen && change != workerstate.ResultChangeShelved {
					continue
				}
				rf := workerstate.ResultFacts{
					Settled:             true,
					HasCheckpoint:       change != workerstate.ResultChangeNone,
					Change:              change,
					LaterRoundUnsettled: wc.laterUnsettled,
					PromotionInFlight:   inFlight,
				}
				admitted := workerstate.DeriveResult(wc.facts, rf)
				for _, ot := range opTools {
					if slices.Contains(admitted, ot.op) {
						continue
					}
					ref := &workerops.Refusal{
						Worker:        "parser-fix",
						Op:            ot.op,
						View:          view,
						ChangedResult: "result-1",
						ResultScoped:  true,
						ResultOps:     admitted,
						ResultFacts:   rf,
					}
					var reject *toolrejection.ToolReject
					if !errors.As(worker.ToolRejectFromError(ot.tool, "parser-fix", "", ref, "result-1"), &reject) || reject.Code != policycode.ResultChangesNotAdmitted {
						t.Fatalf("state=%s change=%s inFlight=%v op=%s: producer did not emit RESULT_CHANGES_NOT_ADMITTED: %v", view.State, change, inFlight, ot.op, reject)
					}
					obs := harness.ObserveRejectedTool(ctx, coordCell, ot.tool, map[string]any{"overlay_id": "result-1"}, reject)
					if strings.TrimSpace(obs.HostActions) == "" {
						t.Fatalf("state=%s change=%s inFlight=%v op=%s: RESULT_CHANGES_NOT_ADMITTED rendered no host actions", view.State, change, inFlight, ot.op)
					}
					label := fmt.Sprintf("RESULT_CHANGES_NOT_ADMITTED/%s/%s/inFlight=%v/%s", wc.name, change, inFlight, ot.op)
					if viols := checkClaimsOnce(s, label, obs.HostActions, coordCell.Auth, coordCell.Mode, coordCell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false); len(viols) > 0 {
						t.Errorf("%s: claim violations: %v", label, viols)
					}

					// Stopping the worker is the right route ONLY when the operation
					// is reject (on open or shelved) or shelve (on open), no promotion
					// is in flight, the worker is not closed/recovering, and a later
					// round is unsettled.
					wantStop := !wc.facts.Closed && wc.facts.Recovery == workerstate.NoRecovery && !inFlight && wc.laterUnsettled &&
						((ot.op == workerstate.OpReject && (change == workerstate.ResultChangeOpen || change == workerstate.ResultChangeShelved)) ||
							(ot.op == workerstate.OpShelve && change == workerstate.ResultChangeOpen))

					offersCancel := strings.Contains(obs.HostActions, "worker_cancel")
					offersAnswer := strings.Contains(obs.HostActions, "answer_decision")

					if wantStop && !offersCancel {
						t.Errorf("%s: expected worker_cancel route, got: %s", label, obs.HostActions)
					}
					if !wantStop && offersCancel {
						t.Errorf("%s: unexpectedly offered worker_cancel for %s on %s result: %s", label, ot.op, change, obs.HostActions)
					}
					if offersAnswer {
						t.Errorf("%s: unexpectedly offered answer_decision (answering never unblocks %s): %s", label, ot.op, obs.HostActions)
					}
				}
			}
		}
	}
}
