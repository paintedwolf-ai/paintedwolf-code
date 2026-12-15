package turnsettlement

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type deliveryCheck func([]api.Message, string, []string) *promptresult.EligibilityDisposition

func (check deliveryCheck) CheckReportEligibility(_ context.Context, _ *api.Session, history []api.Message, surface string, tools []string) *promptresult.EligibilityDisposition {
	return check(history, surface, tools)
}

func TestBlockedDeliveryOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		queued, changed, resolved    bool
		drift, generation, successor bool
	}{
		{name: "direct delivery"},
		{name: "consumed phase wake", queued: true},
		{name: "new work at idle write", changed: true, successor: true},
		{name: "progress resolved at idle write", resolved: true},
		{name: "worker generation advanced", generation: true, successor: true},
		{name: "eligibility changed during drain", queued: true, drift: true, successor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var successors atomic.Int32
			var h *quiescenceHarness
			h = newQuiescenceHarness(t, progress.Snapshot{}, func(context.Context, loopwake.HostWakeActionableInput) api.WakeReason {
				return api.WakeReasonNonActionable
			}, func(_ context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
				if wake.Wake != anchor.LoopWake {
					t.Errorf("unexpected successor wake %s", wake.Wake)
				}
				successors.Add(1)
				h.svc.Begin(h.sess.ID)
				return &promptresult.Result{}, nil
			})
			id := h.sess.ID
			testdbseed.InsertWorkflowRun(t, h.store.DB(), "run-1", id, h.sess.ProjectID)
			plan := progress.NewSQLStore(h.store.DB(), h.store)
			h.svc.SetProgress(plan)
			mutate := func(spec progress.RowSpec) progress.Snapshot {
				got, err := plan.Apply(ctx, id, progress.Mutation{Replace: []progress.RowSpec{spec}}, progress.ApplyOptions{})
				testutil.FailErr(t, "update checklist", err)
				return got.Snapshot
			}
			snap := mutate(progress.RowSpec{Label: "Verify"})
			report := api.Message{
				ID: "report", Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
				Content: "Verification failed.", DraftStatus: api.DraftStatusCommitted,
				WorkflowRunID: snap.RunID, CompletionReport: &api.CompletionReportMeta{SurfaceID: "implement_investigate"},
			}
			testutil.FailErr(t, "publish report", h.store.AppendMessages(ctx, id, report))
			admitted := &promptresult.EligibilityDisposition{
				Status: promptresult.EligibilityStatusBlockedReport, RunID: snap.RunID, IntentID: "intent",
				ProgressVersion: int64(snap.DocumentVersion()), PendingProgressCount: 1, TurnTools: []string{"command"},
			}
			h.deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				state := workeroutcomes.ParentReading{Known: true, CoordinatorSessionID: id}
				if tc.generation {
					state.Generation++
				}
				return state, nil
			}
			h.svc.BindReportDelivery(h.store.Sessions, deliveryCheck(func(history []api.Message, surface string, tools []string) *promptresult.EligibilityDisposition {
				if surface != report.CompletionReport.SurfaceID || !slices.Equal(tools, admitted.TurnTools) || history[len(history)-1].ID != report.ID {
					t.Error("lost delivery identity")
				}
				current := *admitted
				switch {
				case tc.changed:
					mutate(progress.RowSpec{Label: "Repair"})
				case tc.resolved:
					mutate(progress.RowSpec{Label: "Verified", State: progress.ProgressStateDone})
				case tc.drift:
					current.SubstantiveKey = "new obligation"
				}
				return &current
			}))
			loop := h.rt.CoordinatorLoop()
			release := loop.Admission.BeginPromptExecution(ctx, id)
			h.svc.Begin(id)
			h.svc.NoteEligibility(id, admitted)
			if tc.queued {
				loop.Nudges.Nudge(ctx, id, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			}
			testutil.FailErr(t, "finish", h.svc.Finish(ctx, id, false, false, report.ID))
			release()
			testutil.FailErr(t, "drain", h.svc.Drain(ctx, id))
			loop.Turns.WaitForAsyncTurns(ctx)
			sess, err := h.store.Sessions.Get(ctx, id)
			testutil.FailErr(t, "read status", err)
			events := collectIdleDispositions(t, h.eventCh)
			if tc.successor {
				if sess.Status != api.SessionStatusBusy || successors.Load() != 1 || len(events) != 0 {
					t.Fatalf("new work status=%s prompts=%d idle=%v", sess.Status, successors.Load(), events)
				}
			} else if sess.Status != api.SessionStatusIdle || successors.Load() != 0 || !slices.Equal(events, []api.SessionIdleDisposition{api.SessionIdleDispositionCompleted}) {
				t.Fatalf("delivery status=%s prompts=%d idle=%v", sess.Status, successors.Load(), events)
			}
		})
	}
}
