package workermessaging_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerrecords/recordstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I1 (presented source) and I2 over opening instructions, mid-round
// instructions, failed requests, engine stops, in-flight arrivals, and answered
// requests: worker_message_reads equals the exact set of messages whose bodies
// reached the recipient's model in an answered request.
func TestPresentedReadInvariantAcrossRoundStartsFailuresRestartsAndInFlightArrivals(t *testing.T) {
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	anchor.SetDefaultRegistry(anchorReg)
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })

	f := newMultiWorkerMessagingFixture(t)
	// Settle alpha's initial round so we can start a fresh round with AdmitRound.
	now := timelayout.Format(time.Now().UTC())
	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-a1', 'job-alpha-1', 'complete', ?)`, now)
	testutil.FailErr(t, "insert result", err)
	_, err = db.New(f.sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), JobID: "job-alpha-1",
	})
	testutil.FailErr(t, "settle round 1", err)

	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-alpha-2', ?, 'coord', 'child-alpha', 'implementer', 'running', 'work', 'work', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job 2", err)

	start, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "start-r2"}, f.alphaID, workerrecords.RoundSpec{
		JobID: "job-alpha-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "opening instruction for round 2",
	})
	testutil.FailErr(t, "start round 2", err)

	// AdmitRound records no read.
	reads, err := f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, f.alpha.SessionID)
	testutil.FailErr(t, "reads after AdmitRound", err)
	if len(reads) != 0 {
		t.Fatalf("AdmitRound recorded reads: %+v", reads)
	}

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	moduleRoot := filepath.Join(filepath.Dir(file), "..", "..")
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: moduleRoot})
	inj := prompts.NewInjectRenderer(pe)

	newEngine := func() *assembly.AssemblyEngine {
		eng := &assembly.AssemblyEngine{}
		eng.SetDeps(assembly.AssemblyDeps{
			Prompts:    pe,
			Injects:    inj,
			TurnReader: turnreadertest.Fixture{}.TurnReader,
			Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
			Deliveries: assembly.Deliveries{Messages: &workermessaging.Delivery{Records: recordstest.New(t, f.sqlDB)}},
		})
		return eng
	}

	workerSess := &api.Session{
		ID: "child-alpha", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}

	// 1. Failed request (no CommitTurnContext) leaves opening instruction unread.
	eng := newEngine()
	eng.BeginPromptTurn(workerSess.ID)
	_, err = eng.BuildCompletionMessages(t.Context(), workerSess, []api.Message{{Role: api.MessageRoleUser, Content: "work"}}, nil)
	testutil.FailErr(t, "failed request assembly", err)
	reads, err = f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, f.alpha.SessionID)
	testutil.FailErr(t, "reads after failed request", err)
	if len(reads) != 0 {
		t.Fatalf("failed request recorded reads: %+v", reads)
	}

	// 2. Engine stop (fresh engine instance) drops pending state; nothing recorded.
	eng = newEngine()
	reads, err = f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, f.alpha.SessionID)
	testutil.FailErr(t, "reads after engine stop", err)
	if len(reads) != 0 {
		t.Fatalf("engine stop recorded reads: %+v", reads)
	}

	// 3. Answered request records opening instruction as read; a message arriving
	// while the request is in flight is NOT marked read by that response.
	eng.BeginPromptTurn(workerSess.ID)
	_, err = eng.BuildCompletionMessages(t.Context(), workerSess, []api.Message{{Role: api.MessageRoleUser, Content: "work"}}, nil)
	testutil.FailErr(t, "answered request assembly", err)

	inFlight, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "in-flight-1"}, f.alphaID, workerrecords.MessageSpec{
		Body: "arrived while request 1 was in flight",
	})
	testutil.FailErr(t, "append in-flight", err)

	testutil.FailErr(t, "commit response 1", eng.CommitTurnContext(t.Context(), workerSess.ID, "resp-1"))
	reads, err = f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, f.alpha.SessionID)
	testutil.FailErr(t, "reads after resp-1", err)
	if len(reads) != 1 {
		t.Fatalf("reads after resp-1 = %+v, want only opening seq %d", reads, start.InstructionSeq)
	}
	openingRead, ok := reads[start.InstructionSeq]
	if !ok || openingRead.Source != workerrecords.ReadSourcePresented || openingRead.Ref != "resp-1" {
		t.Fatalf("opening read = %+v, want source=presented ref=resp-1", openingRead)
	}
	if _, leaked := reads[inFlight.Seq]; leaked {
		t.Fatalf("in-flight message seq %d was marked read by resp-1", inFlight.Seq)
	}

	// 4. Next answered request shows the in-flight message and records it;
	// the opening instruction's first read (I2) stays untouched.
	eng.BeginPromptTurn(workerSess.ID)
	_, err = eng.BuildCompletionMessages(t.Context(), workerSess, []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil)
	testutil.FailErr(t, "request 2 assembly", err)
	testutil.FailErr(t, "commit response 2", eng.CommitTurnContext(t.Context(), workerSess.ID, "resp-2"))

	reads, err = f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, f.alpha.SessionID)
	testutil.FailErr(t, "reads after resp-2", err)
	if len(reads) != 2 {
		t.Fatalf("reads after resp-2 = %+v, want 2 rows", reads)
	}
	if reads[start.InstructionSeq] != openingRead {
		t.Fatalf("opening read changed on second request: got %+v, want %+v", reads[start.InstructionSeq], openingRead)
	}
	if reads[inFlight.Seq].Source != workerrecords.ReadSourcePresented || reads[inFlight.Seq].Ref != "resp-2" {
		t.Fatalf("in-flight read = %+v, want source=presented ref=resp-2", reads[inFlight.Seq])
	}

	// 5. Coordinator side: failed request drops set, answered request records exact presented set.
	coordSess := &api.Session{
		ID: "coord", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "coordinator", WorkspacePath: t.TempDir(),
	}
	wMsg1, err := f.records.AppendMessage(t.Context(), f.alpha, workerrecords.Op{ID: "w-msg-1"}, f.alphaID, workerrecords.MessageSpec{Body: "worker note 1"})
	testutil.FailErr(t, "append worker note 1", err)
	eng.BeginPromptTurn(coordSess.ID)
	_, err = eng.BuildCompletionMessages(t.Context(), coordSess, []api.Message{{Role: api.MessageRoleUser, Content: "check"}}, nil)
	testutil.FailErr(t, "coord failed assembly", err)
	wMsg2, err := f.records.AppendMessage(t.Context(), f.alpha, workerrecords.Op{ID: "w-msg-2"}, f.alphaID, workerrecords.MessageSpec{Body: "worker note 2"})
	testutil.FailErr(t, "append worker note 2", err)
	// Commit records only wMsg1 (wMsg2 arrived after assembly).
	testutil.FailErr(t, "commit coord resp-1", eng.CommitTurnContext(t.Context(), coordSess.ID, "coord-resp-1"))
	coordReads, err := f.records.Messages.Reads(t.Context(), f.coord, f.alphaID, f.coord.SessionID)
	testutil.FailErr(t, "coord reads", err)
	if len(coordReads) != 1 || coordReads[wMsg1.Seq].Ref != "coord-resp-1" {
		t.Fatalf("coord reads = %+v, want only seq %d (not %d)", coordReads, wMsg1.Seq, wMsg2.Seq)
	}
	_ = fmt.Sprintf("%d", wMsg2.Seq)
}
