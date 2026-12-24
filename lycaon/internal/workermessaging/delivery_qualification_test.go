package workermessaging_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type multiWorkerMessagingFixture struct {
	sqlDB   *db.Store
	records *workerrecords.Store
	coord   workerrecords.Actor
	alpha   workerrecords.Actor
	beta    workerrecords.Actor
	alphaID string
	betaID  string
}

func newMultiWorkerMessagingFixture(t *testing.T) *multiWorkerMessagingFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "messaging-qual.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	for _, id := range []string{"child-alpha", "child-beta"} {
		_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, id, testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert child "+id, err)
	}
	records := workerrecords.New(sqlDB)
	f := &multiWorkerMessagingFixture{
		sqlDB:   sqlDB,
		records: records,
		coord:   workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		alpha:   workerrecords.Actor{SessionID: "child-alpha", Role: workerrecords.RoleWorker, PrincipalID: "child-alpha"},
		beta:    workerrecords.Actor{SessionID: "child-beta", Role: workerrecords.RoleWorker, PrincipalID: "child-beta"},
	}
	wa, err := records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-alpha"}, workerrecords.WorkerSpec{
		Name: "alpha", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-alpha", Charter: api.WorkerTaskCharter{Goal: "Fix parser alpha"},
	})
	testutil.FailErr(t, "create alpha", err)
	wb, err := records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-beta"}, workerrecords.WorkerSpec{
		Name: "beta", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-beta", Charter: api.WorkerTaskCharter{Goal: "Fix parser beta"},
	})
	testutil.FailErr(t, "create beta", err)
	f.alphaID, f.betaID = wa.WorkerID, wb.WorkerID

	for _, pair := range []struct{ job, child, wid string }{
		{"job-alpha-1", "child-alpha", f.alphaID},
		{"job-beta-1", "child-beta", f.betaID},
	} {
		_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, 'coord', ?, 'implementer', 'running', 'work', 'work', ?)`, pair.job, testdbseed.DefaultProjectID, pair.child, now)
		testutil.FailErr(t, "insert "+pair.job, err)
		_, err = records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + pair.job}, pair.wid, workerrecords.RoundSpec{
			JobID: pair.job, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+pair.job, err)
	}
	return f
}

type staticWorkerLegCtx struct {
	leg inject.WorkerLegContext
}

func (c staticWorkerLegCtx) BuildWorkerPromptContext(context.Context, string, *api.Session) (inject.WorkerLegContext, error) {
	return c.leg, nil
}

// Every instruction stays in the conversation, the round keeps its brief, and
// only an answered request settles them.
func TestSaturatedInstructionsSettleOnlyWithAnAnswer(t *testing.T) {
	f := newMultiWorkerMessagingFixture(t)
	delivery := newDelivery(t, f.sqlDB)

	for i := 1; i <= 70; i++ {
		_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "sat-in-" + strconv.Itoa(i)}, f.alphaID, workerrecords.MessageSpec{
			Body: "instruction-token-" + strconv.Itoa(i),
		})
		testutil.FailErr(t, "append instruction", err)
	}

	moduleRoot := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: moduleRoot})
	inj := prompts.NewInjectRenderer(pe)

	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(assembly.AssemblyDeps{
		Prompts:    pe,
		Injects:    inj,
		TurnReader: turnreadertest.Fixture{}.TurnReader,
		Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		Workers:    assembly.Workers{Leg: staticWorkerLegCtx{leg: inject.WorkerLegContext{LegID: "job-alpha-1", Checklist: []string{"step"}}}},
		Deliveries: assembly.Deliveries{Messages: delivery},
	})
	sess := &api.Session{
		ID: "child-alpha", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}

	taken, err := delivery.TakeInstructions(t.Context(), sess.ID)
	testutil.FailErr(t, "take instructions", err)
	conversation := append([]api.Message{{Role: api.MessageRoleUser, Content: "work"}}, taken...)
	request := func() []api.Message {
		eng.BeginPromptTurn(sess.ID)
		msgs, err := eng.BuildCompletionMessages(t.Context(), sess, conversation, nil)
		testutil.FailErr(t, "assemble request", err)
		assertWorkerStreamParts(t, msgs, "instruction-token-1", "Fix parser alpha")
		assertWorkerStreamParts(t, msgs, "instruction-token-70", "Fix parser alpha")
		return msgs
	}
	reads := func() int {
		stored, err := f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, sess.ID)
		testutil.FailErr(t, "reads", err)
		return len(stored)
	}

	for range 2 {
		request()
	}
	if reads() != 0 {
		t.Fatalf("unanswered requests settled %d instructions", reads())
	}
	testutil.FailErr(t, "commit answer", eng.CommitTurnContext(t.Context(), sess.ID, "resp-1", request()))
	if reads() != 70 {
		t.Fatalf("answer settled %d of 70 instructions", reads())
	}
}

func assertWorkerStreamParts(t *testing.T, msgs []api.Message, wantPageToken, wantRoundToken string) {
	t.Helper()
	var sawMessagePage, sawRoundFrame bool
	for _, msg := range msgs {
		if msg.ContextPinned && strings.Contains(msg.Content, wantRoundToken) {
			sawRoundFrame = true
		}
		for _, part := range msg.ContentParts {
			switch part.Source {
			case "worker_messages":
				if part.Authority != api.ContentAuthorityUser || part.TrustTier != api.ContentTrustTierTrusted {
					t.Fatalf("worker_messages authority = %+v", part)
				}
				sawMessagePage = sawMessagePage || strings.Contains(part.Content, wantPageToken)
			}
		}
	}
	if !sawMessagePage || !sawRoundFrame {
		t.Fatalf("missing stream in assembled request: messagePage=%v roundFrame=%v", sawMessagePage, sawRoundFrame)
	}
}
