package api

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// roundHistory drives one worker's rounds through the queue that settles them.
type roundHistory struct {
	env     *workerHistoryTestEnv
	coord   workerrecords.Actor
	worker  workerrecords.WorkerReceipt
	childID string
	// refusal is what the host's admission check answers.
	refusal wire.WorkerRoundNextRefused
	// changed holds the files each settled job reported.
	changed map[string][]string
	// followed holds what the wire said followed each round when it settled.
	followed map[string]wire.WorkerHistoryRound
}

func newRoundHistory(t *testing.T, env *workerHistoryTestEnv, name string) *roundHistory {
	t.Helper()
	parent, err := env.store.Sessions.Get(t.Context(), env.sessionID)
	testutil.FailErr(t, "get session", err)
	child, err := env.store.Sessions.CreateChild(t.Context(), parent, wire.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child session", err)
	h := &roundHistory{
		env:      env,
		coord:    workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID},
		childID:  child.ID,
		changed:  map[string][]string{},
		followed: map[string]wire.WorkerHistoryRound{},
	}
	worker.SetSettlementContinuation(env.queue, env.records, func(context.Context, worker.SettlementAdmissionRequest) (wire.WorkerRoundNextRefused, error) {
		return h.refusal, nil
	})
	h.worker, err = env.records.CreateWorker(t.Context(), h.coord, workerrecords.Op{ID: uuid.NewString()}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: "read",
		Charter: wire.WorkerTaskCharter{Goal: "Deliver in parts"}, ChildSessionID: child.ID,
	})
	testutil.FailErr(t, "create worker", err)
	return h
}

// begin starts a round the coordinator asked for; an instruction makes it a later one.
func (h *roundHistory) begin(t *testing.T, instruction string) string {
	t.Helper()
	jobID := uuid.NewString()
	_, err := h.env.queue.Enqueue(t.Context(), wire.WorkerTask{
		ID: jobID, ProjectID: h.env.projectID, ParentSessionID: h.env.sessionID, ChildSessionID: h.childID,
		AgentType: "implementer", ExecutionTarget: wire.ExecutionTargetLocal,
		Prompt: "Deliver in parts", Brief: "Deliver in parts", Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue", err)
	startedBy := wire.WorkerRoundStartedByDispatch
	if instruction != "" {
		startedBy = wire.WorkerRoundStartedByInstruction
	}
	_, err = h.env.records.AdmitRound(t.Context(), h.coord, workerrecords.Op{ID: uuid.NewString()}, h.worker.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, StartedBy: startedBy, Instruction: instruction, ExecutionTarget: string(wire.ExecutionTargetLocal),
	})
	testutil.FailErr(t, "admit round", err)
	return jobID
}

func (h *roundHistory) claim(t *testing.T, jobID string) *wire.WorkerTask {
	t.Helper()
	claimed, err := h.env.queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID: h.env.projectID, ClaimedBy: "test", ExecutionTarget: wire.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim", err)
	if claimed.ID != jobID {
		t.Fatalf("claimed %s, want %s", claimed.ID, jobID)
	}
	return claimed
}

// deliver settles a claimed round with a report and returns the round the
// settlement admitted, or empty.
func (h *roundHistory) deliver(t *testing.T, claimed *wire.WorkerTask, leg wire.CompletionLegStatus, changed []string) string {
	t.Helper()
	ok, err := h.env.queue.Complete(t.Context(), claimed, wire.WorkerResult{
		Status: string(leg), Provenance: wire.WorkerResultProvenanceCompleteLeg,
		CompletionReport: &wire.WorkerCompletionReport{LegStatus: leg},
		ChangeReport:     &wire.WorkerChangeReport{ChangedPaths: changed},
	})
	testutil.FailErr(t, "complete", err)
	if !ok {
		t.Fatalf("round of job %s did not settle", claimed.ID)
	}
	testutil.FailErr(t, "mark delivered", h.env.queue.MarkOutcomeDelivered(t.Context(), claimed.ID))
	h.changed[claimed.ID] = changed
	return h.openJob(t)
}

func (h *roundHistory) rounds(t *testing.T) []workerrecords.Round {
	t.Helper()
	rounds, err := h.env.records.Rounds(t.Context(), h.coord, h.worker.WorkerID)
	testutil.FailErr(t, "stored rounds", err)
	return rounds
}

func (h *roundHistory) openJob(t *testing.T) string {
	t.Helper()
	for _, r := range h.rounds(t) {
		if r.SettledAt == "" {
			return r.JobID
		}
	}
	return ""
}

// assertWire compares the worker's history on the wire with its records, and
// every settled round with what the wire said when it settled.
func (h *roundHistory) assertWire(t *testing.T) wire.WorkerHistoryResponse {
	t.Helper()
	rec, page := h.env.getHistory(t, url.Values{
		"project_id": {h.env.projectID}, "session_id": {h.env.sessionID}, "worker": {h.worker.WorkerID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("history status = %d: %s", rec.Code, rec.Body.String())
	}
	stored, err := h.env.records.Worker(t.Context(), h.coord, h.worker.WorkerID)
	testutil.FailErr(t, "stored worker", err)
	snap, err := workerops.Reader{Records: h.env.records, Jobs: h.env.queue}.Read(t.Context(), h.coord, stored)
	testutil.FailErr(t, "stored state", err)
	if page.State != wire.WorkerState(snap.View.State) || page.ResultsAhead == nil || int64(*page.ResultsAhead) != stored.ResultsAhead {
		t.Fatalf("wire state=%q results_ahead=%v, want %q and %d", page.State, page.ResultsAhead, snap.View.State, stored.ResultsAhead)
	}
	rounds := h.rounds(t)
	if len(page.Rounds) != len(rounds) {
		t.Fatalf("wire rounds = %d, want %d", len(page.Rounds), len(rounds))
	}
	for i, r := range rounds {
		got := page.Rounds[i]
		if got.WorkerID != r.JobID || got.StartedBy != r.StartedBy || int64(got.NextRound) != r.NextRound || got.NextRefused != r.NextRefused {
			t.Fatalf("wire round = %+v, want %+v", got, r)
		}
		var changed []string
		if got.Result != nil && got.Result.ChangeReport != nil {
			changed = got.Result.ChangeReport.ChangedPaths
		}
		if !slices.Equal(changed, h.changed[r.JobID]) {
			t.Fatalf("round %d changed = %v, want %v", r.Ordinal, changed, h.changed[r.JobID])
		}
		if r.SettledAt == "" {
			continue
		}
		if first, seen := h.followed[r.JobID]; !seen {
			h.followed[r.JobID] = got
		} else if got.NextRound != first.NextRound || got.NextRefused != first.NextRefused {
			t.Fatalf("round %d is now followed by (%d, %q), was (%d, %q)", r.Ordinal, got.NextRound, got.NextRefused, first.NextRound, first.NextRefused)
		}
	}
	return page
}

// The history wire equals the stored rounds and results at every step of a
// worker's life, and what followed a round does not change afterwards.
func TestWorkerHistoryRoundsMatchTheStore(t *testing.T) {
	env := newWorkerHistoryTestEnv(t)
	refusals := wire.AllWorkerRoundNextRefusedValues()
	for seed := range uint64(12) {
		rng := rand.New(rand.NewPCG(seed, 5)) //nolint:gosec // A repeatable sequence, not a secret.
		h := newRoundHistory(t, env, fmt.Sprintf("parts-%d", seed))
		_, err := env.records.SetResultsAhead(t.Context(), h.coord, workerrecords.Op{ID: uuid.NewString()}, h.worker.WorkerID, rng.Int64N(4))
		testutil.FailErr(t, "set results ahead", err)

		open := h.begin(t, "")
		for range 7 {
			h.assertWire(t)
			claimed := h.claim(t, open)
			leg := wire.CompletionLegStatusPartial
			if rng.IntN(4) == 0 {
				leg = wire.CompletionLegStatusComplete
			}
			if rng.IntN(4) == 0 {
				h.refusal = refusals[rng.IntN(len(refusals))]
			}
			var changed []string
			for n := range rng.IntN(3) {
				changed = append(changed, fmt.Sprintf("src/%s-%d.go", open[:8], n))
			}
			open = h.deliver(t, claimed, leg, changed)
			h.refusal = ""
			if open == "" {
				h.assertWire(t)
				open = h.begin(t, "Carry on")
			}
		}
		last := h.claim(t, open)
		h.refusal = refusals[rng.IntN(len(refusals))]
		if open = h.deliver(t, last, wire.CompletionLegStatusPartial, nil); open != "" {
			t.Fatalf("job %s started although the host refused a next round", open)
		}
		h.assertWire(t)
		_, err = env.records.Close(t.Context(), h.coord, workerrecords.Op{ID: uuid.NewString()}, h.worker.WorkerID, "done")
		testutil.FailErr(t, "close worker", err)
		if page := h.assertWire(t); page.State != wire.WorkerStateClosed {
			t.Fatalf("state after close = %q", page.State)
		}
	}
}
