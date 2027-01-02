package turnsettlement

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type deliveryGate struct {
	noopWorkflowPolicy
	err error
}

func (g deliveryGate) AssertSessionCompletion(context.Context, string) error {
	return g.err
}

type deliveryFixture struct {
	*quiescenceHarness
	t          *testing.T
	plan       *progresstest.Store
	run        db.WorkflowRuns
	report     api.Message
	after      []api.Message
	closeout   string
	generation int64
	admitted   promptresult.EligibilityDisposition
	candidate  promptresult.EligibilityDisposition
	atCheck    func(*deliveryFixture)
	rechecks   atomic.Int32
	successors atomic.Int32
}

func (f *deliveryFixture) CheckReportEligibility(_ context.Context, _ *api.Session, history []api.Message, surface string, tools []string) *promptresult.EligibilityDisposition {
	f.rechecks.Add(1)
	lastID := f.report.ID
	if len(f.after) > 0 {
		lastID = f.after[len(f.after)-1].ID
	}
	if surface != f.report.CompletionReport.SurfaceID || !slices.Equal(tools, f.admitted.TurnTools) || len(history) == 0 || history[len(history)-1].ID != lastID {
		f.t.Error("lost delivery identity")
	}
	if f.atCheck != nil {
		f.atCheck(f)
	}
	return &f.candidate
}

func (f *deliveryFixture) replaceProgress(spec progresstest.Item) progress.Snapshot {
	got, err := f.plan.Apply(f.t.Context(), f.sess.ID, progresstest.Edit{Replace: []progresstest.Item{spec}}, progresstest.Turn{})
	if err != nil {
		f.t.Errorf("update checklist: %v", err)
	}
	return got.Snapshot
}

func (f *deliveryFixture) advancePhase() {
	run := f.run
	changed, err := db.New(f.store.DB()).UpdateWorkflowRun(f.t.Context(), db.UpdateWorkflowRunParams{
		ID: run.ID, Revision: run.Revision, Status: run.Status, CurrentPhase: "next", UpdatedAt: run.UpdatedAt,
	})
	if err != nil || changed != 1 {
		f.t.Errorf("advance changed=%d err=%v", changed, err)
	}
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	t.Helper()
	f := &deliveryFixture{t: t}
	f.quiescenceHarness = newQuiescenceHarness(t, progress.Snapshot{}, func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
		return api.WakeReasonNonActionable, nil
	}, func(_ context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
		if wake.Wake != anchor.LoopWake {
			t.Errorf("unexpected successor wake %s", wake.Wake)
		}
		f.successors.Add(1)
		f.svc.Begin(f.sess.ID)
		return &promptresult.Result{}, nil
	})
	id := f.sess.ID
	testdbseed.InsertWorkflowRun(t, f.store.DB(), "run-1", id, f.sess.ProjectID)
	f.plan = progresstest.Over(f.store.DB(), progress.NewSQLStore(f.store.DB(), f.store))
	f.svc.SetProgress(f.plan)
	snap := f.replaceProgress(progresstest.Item{Label: "Verify"})
	run, err := db.New(f.store.DB()).ActiveWorkflowRunBySession(t.Context(), id)
	testutil.FailErr(t, "active workflow", err)
	f.run = run
	f.report = api.Message{
		ID: "report", Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
		Content: "Verification failed.", DraftStatus: api.DraftStatusCommitted,
		WorkflowRunID: snap.RunID, CompletionReport: &api.CompletionReportMeta{SurfaceID: "reporting", Phase: run.CurrentPhase},
	}
	f.closeout = f.report.ID
	v := snap.DocumentVersion()
	if v == 0 || v > math.MaxInt64 {
		t.Fatalf("invalid progress version %d", v)
	}
	f.admitted = promptresult.EligibilityDisposition{
		Status: promptresult.EligibilityStatusBlockedReport, RunID: snap.RunID, IntentID: "intent",
		ProgressVersion: int64(v), PendingProgressCount: 1, TurnTools: []string{"command"},
	}
	f.candidate = f.admitted
	f.deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ParentReading{Known: true, CoordinatorSessionID: id, Generation: f.generation}, nil
	}
	f.svc.BindReportDelivery(f.store.Sessions, f)
	return f
}

func (f *deliveryFixture) gateFailure(err error) {
	f.svc.SetWorkflow(&WorkflowDomains{Phases: stubWorkflowPhases{}, Reports: stubWorkflowReports{}, Policy: deliveryGate{err: err}})
}

func (f *deliveryFixture) finish(queued bool) {
	t := f.t
	t.Helper()
	ctx := t.Context()
	id := f.sess.ID
	rows := append([]api.Message{f.report}, f.after...)
	testutil.FailErr(t, "publish report", f.store.AppendMessages(ctx, id, rows...))
	loop := f.rt.CoordinatorLoop()
	release := loop.Admission.BeginPromptExecution(ctx, id)
	f.svc.Begin(id)
	f.svc.NoteEligibility(id, &f.admitted)
	if queued {
		loop.Nudges.Nudge(ctx, id, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	}
	err := f.svc.Finish(ctx, id, false, false, f.closeout)
	release()
	testutil.FailErr(t, "finish", err)
	testutil.FailErr(t, "drain", f.svc.Drain(ctx, id))
	loop.Turns.WaitForAsyncTurns(ctx)
}

func TestBlockedDeliveryOwnership(t *testing.T) {
	note := api.Message{
		ID: api.MidTurnNoteID("carrier"), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote,
		NoteCarrierID: "carrier", Visibility: api.MessageVisibilityTranscript, Content: "Checking the result.",
	}
	for _, tc := range []struct {
		name              string
		before, atCheck   func(*deliveryFixture)
		queued, successor bool
		rechecks          int32
	}{
		{name: "direct delivery", rechecks: 1},
		{name: "consumed phase wake", queued: true, rechecks: 1},
		{name: "repaired note after report", rechecks: 1, before: func(f *deliveryFixture) {
			f.after = []api.Message{note}
		}},
		{name: "later answer before note", successor: true, before: func(f *deliveryFixture) {
			f.after = []api.Message{{ID: "later", Role: api.MessageRoleAssistant, Content: "Next result."}, note}
		}},
		{name: "later rejected answer", successor: true, before: func(f *deliveryFixture) {
			f.after = []api.Message{{ID: "later", Role: api.MessageRoleAssistant, Content: "Rejected result.", DraftStatus: api.DraftStatusRejected}}
		}},
		{name: "obsolete report", successor: true, before: func(f *deliveryFixture) { f.closeout = "different" }},
		{name: "earlier run", successor: true, before: func(f *deliveryFixture) {
			testdbseed.InsertSessionWorkflowRun(f.t, f.store.DB(), "prior", f.sess.ID, string(api.WorkflowRunStatusComplete))
			f.report.WorkflowRunID = "prior"
		}},
		{name: "earlier phase", successor: true, before: (*deliveryFixture).advancePhase},
		{name: "worker generation advanced", successor: true, before: func(f *deliveryFixture) { f.generation++ }},
		{name: "open workflow gate", successor: true, rechecks: 1, before: func(f *deliveryFixture) {
			f.gateFailure(&workflowfacts.IncompleteCloseoutError{})
		}},
		{name: "new intent", successor: true, rechecks: 1, atCheck: func(f *deliveryFixture) { f.candidate.IntentID = "next" }},
		{name: "eligibility changed during drain", queued: true, successor: true, rechecks: 1, atCheck: func(f *deliveryFixture) {
			f.candidate.SubstantiveKey = "new obligation"
		}},
		{name: "stale report stays retired across a wake", successor: true, rechecks: 1, atCheck: func(f *deliveryFixture) {
			f.candidate = f.admitted
			if f.rechecks.Load() == 1 {
				f.candidate.IntentID = "next"
				loop := f.rt.CoordinatorLoop()
				release := loop.Admission.BeginPromptExecution(f.t.Context(), f.sess.ID)
				loop.Nudges.Nudge(f.t.Context(), f.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
				release()
			}
		}},
		{name: "phase advances at commit", successor: true, rechecks: 1, atCheck: (*deliveryFixture).advancePhase},
		{name: "transcript changes at commit", successor: true, rechecks: 1, atCheck: func(f *deliveryFixture) {
			err := f.store.AppendMessages(f.t.Context(), f.sess.ID, api.Message{ID: "next", Role: api.MessageRoleUser, Content: "Continue"})
			if err != nil {
				f.t.Errorf("new intent: %v", err)
			}
		}},
		{name: "new work at idle write", successor: true, rechecks: 1, atCheck: func(f *deliveryFixture) {
			f.replaceProgress(progresstest.Item{Label: "Repair"})
		}},
		{name: "new work before finish", successor: true, before: func(f *deliveryFixture) {
			f.replaceProgress(progresstest.Item{Label: "Repair"})
		}},
		{name: "progress resolved before finish", before: func(f *deliveryFixture) {
			f.replaceProgress(progresstest.Item{Label: "Verified", State: progress.ProgressStateDone})
		}},
		{name: "progress resolved at idle write", rechecks: 1, atCheck: func(f *deliveryFixture) {
			f.replaceProgress(progresstest.Item{Label: "Verified", State: progress.ProgressStateDone})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			if tc.before != nil {
				tc.before(f)
			}
			f.atCheck = tc.atCheck
			f.finish(tc.queued)
			sess, err := f.store.Sessions.Get(t.Context(), f.sess.ID)
			testutil.FailErr(t, "read status", err)
			if f.rechecks.Load() != tc.rechecks {
				t.Fatalf("report eligibility calls=%d want %d", f.rechecks.Load(), tc.rechecks)
			}
			events := collectIdleDispositions(t, f.eventCh)
			if tc.successor {
				if sess.Status != api.SessionStatusBusy || f.successors.Load() != 1 || len(events) != 0 {
					t.Fatalf("new work status=%s prompts=%d idle=%v", sess.Status, f.successors.Load(), events)
				}
			} else if sess.Status != api.SessionStatusIdle || f.successors.Load() != 0 || !slices.Equal(events, []api.SessionIdleDisposition{api.SessionIdleDispositionCompleted}) {
				t.Fatalf("delivery status=%s prompts=%d idle=%v", sess.Status, f.successors.Load(), events)
			}
		})
	}
}

// A report whose reads fail stays with its turn until they can be answered. One
// that only a repair can answer ends the turn, which says so.
func TestABlockedReportWaitsForItsReads(t *testing.T) {
	eligibility := func(f *deliveryFixture, err error) {
		f.candidate.Status, f.candidate.Unread = f.admitted.Status, err
		if err != nil {
			f.candidate.Status = promptresult.EligibilityStatusUnknown
		}
	}
	for name, read := range map[string]func(*deliveryFixture, error){
		"eligibility": eligibility, "workflow gate": (*deliveryFixture).gateFailure,
	} {
		t.Run(name+" is not answered", func(t *testing.T) {
			f := newDeliveryFixture(t)
			read(f, errors.New("the store does not answer"))
			f.finish(false)
			loop := f.rt.CoordinatorLoop()
			for range 3 {
				loop.Subscriptions.AskAgain(t.Context())
				loop.Turns.WaitForAsyncTurns(t.Context())
			}
			if !f.svc.Pending(f.sess.ID) || f.successors.Load() != 0 || len(collectIdleEvents(t, f.eventCh)) != 0 {
				t.Fatal("an unread report ended its turn")
			}
			read(f, nil)
			loop.Subscriptions.AskAgain(t.Context())
			loop.Turns.WaitForAsyncTurns(t.Context())
			f.assertEnded(api.SessionIdleDispositionCompleted)
		})
		t.Run(name+" is damaged", func(t *testing.T) {
			f := newDeliveryFixture(t)
			read(f, fmt.Errorf("read the report's state: %w", db.ErrDamaged))
			f.finish(false)
			f.assertEnded(api.SessionIdleDispositionTurnError)
		})
	}
}

func (f *deliveryFixture) assertEnded(want api.SessionIdleDisposition) {
	f.t.Helper()
	loop := f.rt.CoordinatorLoop()
	idle := collectIdleEvents(f.t, f.eventCh)
	if len(idle) != 1 || idle[0].IdleDisposition != want || (want == api.SessionIdleDispositionTurnError && idle[0].LastMessage == "") {
		f.t.Fatalf("the turn ended with %+v, want one %s", idle, want)
	}
	if f.successors.Load() != 0 || f.svc.Pending(f.sess.ID) || loop.Nudges.HasPendingLoopWakes(f.sess.ID) {
		f.t.Fatal("the ended turn still holds the session")
	}
}

func TestCommittedReportForPhase_InconsistentKindAndPayload(t *testing.T) {
	t.Parallel()

	base := api.Message{
		ID:            "r-1",
		Role:          api.MessageRoleAssistant,
		DraftStatus:   api.DraftStatusCommitted,
		WorkflowRunID: "run-1",
	}

	// Payload present without completion_report kind must fail closed.
	wrongKind := base
	wrongKind.Kind = api.MessageKindDraft
	wrongKind.CompletionReport = &api.CompletionReportMeta{Phase: "deliver", SurfaceID: "s-1"}
	if got, ok := committedReportForPhase(wrongKind, "r-1", "run-1", "deliver"); ok || got != nil {
		t.Fatalf("wrong kind with payload = (%+v, %v), want (nil, false)", got, ok)
	}

	// completion_report kind with nil payload must fail closed without panic.
	nilPayload := base
	nilPayload.Kind = api.MessageKindCompletionReport
	if got, ok := committedReportForPhase(nilPayload, "r-1", "run-1", "deliver"); ok || got != nil {
		t.Fatalf("completion_report kind with nil payload = (%+v, %v), want (nil, false)", got, ok)
	}

	// Consistent kind and payload succeeds.
	valid := base
	valid.Kind = api.MessageKindCompletionReport
	valid.CompletionReport = &api.CompletionReportMeta{Phase: "deliver", SurfaceID: "s-1"}
	if got, ok := committedReportForPhase(valid, "r-1", "run-1", "deliver"); !ok || got == nil || got.SurfaceID != "s-1" {
		t.Fatalf("valid completion report = (%+v, %v), want SurfaceID s-1", got, ok)
	}
}

func TestSourceBlockerRevalidationAtDelivery(t *testing.T) {
	verifyGateErr := &workflowfacts.IncompleteCloseoutError{
		State: workflowfacts.WorkflowCloseoutGateState{Gated: true, Phase: "implement", OpenLeaves: []string{"evidence_passed:verify"}},
	}
	for _, tc := range []struct {
		name      string
		gateErr   error
		admitted  func(*promptresult.EligibilityDisposition)
		atCheck   func(*deliveryFixture)
		successor bool
	}{
		{
			name:    "unchanged genuine source failure delivers cleanly",
			gateErr: verifyGateErr,
			admitted: func(d *promptresult.EligibilityDisposition) {
				d.SourceVerifyBlocked = true
				d.SourceVerifyBlockerKey = "go test ./a|.|@rev-1/root-1:chk-a1=failed"
			},
			successor: false,
		},
		{
			name:    "removed source blocker with unchanged progress row does not deliver",
			gateErr: verifyGateErr,
			admitted: func(d *promptresult.EligibilityDisposition) {
				d.SourceVerifyBlocked = true
				d.SourceVerifyBlockerKey = "go test ./a|.|@rev-1/root-1:chk-a1=failed"
			},
			atCheck: func(f *deliveryFixture) {
				// Progress row and worker generation stay identical, but source blocker is gone.
				f.candidate.SourceVerifyBlocked = false
				f.candidate.SourceVerifyBlockerKey = ""
			},
			successor: true,
		},
		{
			name:    "replaced source blocker A->B with unchanged progress and worker state does not deliver",
			gateErr: verifyGateErr,
			admitted: func(d *promptresult.EligibilityDisposition) {
				d.SourceVerifyBlocked = true
				d.SourceVerifyBlockerKey = "go test ./a|.|@rev-1/root-1:chk-a1=failed"
			},
			atCheck: func(f *deliveryFixture) {
				f.candidate.SourceVerifyBlocked = true
				f.candidate.SourceVerifyBlockerKey = "go test ./b|.|@rev-1/root-1:chk-b1=failed"
			},
			successor: true,
		},
		{
			name: "unrelated open gate leaf stays blocked even with unchanged source blocker",
			gateErr: &workflowfacts.IncompleteCloseoutError{
				State: workflowfacts.WorkflowCloseoutGateState{Gated: true, Phase: "review", OpenLeaves: []string{"evidence_passed:verify", "verdict"}},
			},
			admitted: func(d *promptresult.EligibilityDisposition) {
				d.SourceVerifyBlocked = true
				d.SourceVerifyBlockerKey = "go test ./a|.|@rev-1/root-1:chk-a1=failed"
			},
			successor: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.gateFailure(tc.gateErr)
			tc.admitted(&f.admitted)
			f.candidate = f.admitted
			if tc.atCheck != nil {
				f.atCheck = tc.atCheck
			}
			f.finish(false)
			// The stub successor begins a turn and never finishes it.
			wantSuccessors, wantStatus := int32(0), api.SessionStatusIdle
			if tc.successor {
				wantSuccessors, wantStatus = 1, api.SessionStatusBusy
			}
			if got := f.successors.Load(); got != wantSuccessors {
				t.Fatalf("successors = %d, want %d", got, wantSuccessors)
			}
			sess, err := f.store.Sessions.Get(t.Context(), f.sess.ID)
			testutil.FailErr(t, "reload session after delivery", err)
			if sess.Status != wantStatus {
				t.Fatalf("final session status = %q, want %q", sess.Status, wantStatus)
			}
		})
	}
}
