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

type saturatedFindingsSpy struct {
	pages     [][]inject.SiblingNote
	cursor    int
	committed int
}

func (s *saturatedFindingsSpy) PrepareSiblingNotes(context.Context, string, int) (inject.SiblingNotePage, error) {
	if s.cursor >= len(s.pages) {
		return inject.SiblingNotePage{Cursor: int64(s.cursor)}, nil
	}
	notes := s.pages[s.cursor]
	return inject.SiblingNotePage{Notes: notes, Cursor: int64(s.cursor + 1)}, nil
}

func (s *saturatedFindingsSpy) CommitSiblingNotes(_ context.Context, _, _ string, cursor int64, notes []inject.SiblingNote) error {
	s.cursor = int(cursor)
	s.committed += len(notes)
	return nil
}

type staticWorkerLegCtx struct {
	leg inject.WorkerLegContext
}

func (c staticWorkerLegCtx) BuildWorkerPromptContext(context.Context, string, *api.Session) (inject.WorkerLegContext, error) {
	return c.leg, nil
}

// Findings page through requests while every instruction stays in the
// conversation and the round keeps its brief; neither settles the other.
func TestFindingsAndInstructionsNeverStarveOrCrossAcknowledge(t *testing.T) {
	f := newMultiWorkerMessagingFixture(t)
	delivery := newDelivery(t, f.sqlDB)

	for i := 1; i <= 70; i++ {
		_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "sat-in-" + strconv.Itoa(i)}, f.alphaID, workerrecords.MessageSpec{
			Body: "instruction-token-" + strconv.Itoa(i),
		})
		testutil.FailErr(t, "append instruction", err)
	}

	findings := &saturatedFindingsSpy{
		pages: [][]inject.SiblingNote{
			{{ID: 101, HasBody: true, Agent: "beta", Summary: "finding-page-one", Ref: "a.go:1"}},
			{{ID: 102, HasBody: true, Agent: "beta", Summary: "finding-page-two", Ref: "b.go:2"}},
		},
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
		Deliveries: assembly.Deliveries{
			SiblingNotes: findings,
			Messages:     delivery,
		},
	})
	sess := &api.Session{
		ID: "child-alpha", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}

	taken, err := delivery.TakeInstructions(t.Context(), sess.ID)
	testutil.FailErr(t, "take instructions", err)
	conversation := append([]api.Message{{Role: api.MessageRoleUser, Content: "work"}}, taken...)
	request := func(finding string) []api.Message {
		eng.BeginPromptTurn(sess.ID)
		msgs, err := eng.BuildCompletionMessages(t.Context(), sess, conversation, nil)
		testutil.FailErr(t, "assemble request", err)
		assertWorkerStreamParts(t, msgs, finding, "instruction-token-1", "Fix parser alpha")
		assertWorkerStreamParts(t, msgs, finding, "instruction-token-70", "Fix parser alpha")
		return msgs
	}
	reads := func() int {
		stored, err := f.records.Messages.Reads(t.Context(), f.alpha, f.alphaID, sess.ID)
		testutil.FailErr(t, "reads", err)
		return len(stored)
	}

	// An unanswered request settles neither stream.
	for range 2 {
		request("finding-page-one")
	}
	if findings.committed != 0 || reads() != 0 {
		t.Fatalf("unanswered request settled %d findings and %d instructions", findings.committed, reads())
	}
	for i, finding := range []string{"finding-page-one", "finding-page-two"} {
		delivered := request(finding)
		testutil.FailErr(t, "commit "+finding, eng.CommitTurnContext(t.Context(), sess.ID, "resp-"+strconv.Itoa(i+1), delivered))
		if findings.committed != i+1 || reads() != 70 {
			t.Fatalf("after answer %d: %d findings, %d instructions read", i+1, findings.committed, reads())
		}
	}
}

func assertWorkerStreamParts(t *testing.T, msgs []api.Message, wantFinding, wantPageToken, wantRoundToken string) {
	t.Helper()
	var sawFinding, sawMessagePage, sawRoundFrame bool
	for _, msg := range msgs {
		if msg.ContextPinned && strings.Contains(msg.Content, wantRoundToken) {
			sawRoundFrame = true
		}
		for _, part := range msg.ContentParts {
			switch part.Source {
			case "sibling_notes":
				if part.Authority != api.ContentAuthorityNone || part.TrustTier != api.ContentTrustTierUntrusted {
					t.Fatalf("sibling_notes authority = %+v", part)
				}
				sawFinding = sawFinding || strings.Contains(part.Content, wantFinding)
			case "worker_messages":
				if part.Authority != api.ContentAuthorityUser || part.TrustTier != api.ContentTrustTierTrusted {
					t.Fatalf("worker_messages authority = %+v", part)
				}
				sawMessagePage = sawMessagePage || strings.Contains(part.Content, wantPageToken)
			}
		}
	}
	if !sawFinding || !sawMessagePage || !sawRoundFrame {
		t.Fatalf("missing stream in assembled request: finding=%v messagePage=%v roundFrame=%v", sawFinding, sawMessagePage, sawRoundFrame)
	}
}
