package workeroutcomes_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSessions struct{ sessions map[string]*api.Session }

func (s stubSessions) Get(_ context.Context, id string) (*api.Session, error) {
	return s.sessions[id], nil
}
func (s stubSessions) UpdateSessionUntrusted(_ context.Context, _ string, _ bool) error { return nil }
func (s stubSessions) UpdateSessionSecretExposure(_ context.Context, _ string, _ bool) error {
	return nil
}

type stubTranscript struct{}

func (stubTranscript) GetMessages(context.Context, string) ([]api.Message, error) { return nil, nil }
func (stubTranscript) AppendMessage(_ context.Context, _ string, m api.Message) (api.Message, error) {
	return m, nil
}
func (stubTranscript) AppendMessageAfter(_ context.Context, _ string, _ int64, m api.Message) (api.Message, error) {
	return m, nil
}

type stubEvidence struct{}

func (stubEvidence) HasUntrustedContent(context.Context, string) (bool, error) { return false, nil }
func (stubEvidence) HasSecretExposure(context.Context, string) (bool, error)   { return false, nil }

type stubLimits struct{}

func (stubLimits) Compaction(context.Context, *api.Session) compaction.CompactionConfig {
	return compaction.CompactionConfig{}
}

type stubVerification struct{}

func (stubVerification) Revision(context.Context, string) (string, string) { return "", "" }
func (stubVerification) SourceVerifyCommand(context.Context, string) string {
	return ""
}
func (stubVerification) WorkerSourceRuns(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error) {
	return nil, nil
}

type stubCards struct{ projected []*api.WorkerSummaryMeta }

func (c *stubCards) Project(_ context.Context, _, _ string, meta *api.WorkerSummaryMeta) error {
	c.projected = append(c.projected, meta)
	return nil
}

type controllableResources struct {
	err   error
	calls int
}

func (r *controllableResources) DisposeRuntime(context.Context, string) error {
	r.calls++
	return r.err
}

type deliveryFixture struct {
	db      db.Handle
	q       *worker.SQLQueue
	records *workerrecords.Store
	coord   workerrecords.Actor
	worker  workerrecords.WorkerReceipt
	res     *controllableResources
	cards   *stubCards
	sums    *workeroutcomes.Summaries
}

func newDeliveryFixture(t *testing.T, delivery workeroutcomes.SummaryDelivery) *deliveryFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-1", t.TempDir())
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, ?, 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', 'default')`,
		testdbseed.DefaultProjectID, testdbseed.DefaultPersonID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	q := worker.NewSQLServices(sqlDB, 4).Queue
	records := workerrecords.New(sqlDB)
	worker.SetSettlementContinuation(q, records, nil)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-w"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, Goal: "Ship the parser",
	})
	testutil.FailErr(t, "create worker", err)
	testutil.FailErr(t, "bind child", records.BindChildSession(t.Context(), w.WorkerID, "child"))

	res := &controllableResources{}
	cards := &stubCards{}
	sums := workeroutcomes.NewSummaries(workeroutcomes.SummaryPorts{
		SessionStore: stubSessions{sessions: map[string]*api.Session{
			"coord": {ID: "coord", ProjectID: testdbseed.DefaultProjectID},
			"child": {ID: "child", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", AgentType: "implementer"},
		}},
		TranscriptStore: stubTranscript{},
		EvidenceStore:   stubEvidence{},
		Tasks:           q,
		Limits:          stubLimits{},
		Verification:    stubVerification{},
		Resources:       res,
		Delivery:        delivery,
		Cards:           cards,
		Digests:         workeroutcomes.NewDigests(),
	})
	return &deliveryFixture{db: sqlDB, q: q, records: records, coord: coord, worker: w, res: res, cards: cards, sums: sums}
}

func (f *deliveryFixture) settlePartialRound1(t *testing.T) string {
	t.Helper()
	task := api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Prompt: "part 1", Brief: "Ship the parser", ExecutionTarget: api.ExecutionTargetLocal,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "enqueue job-1", func() error { _, err := f.q.Enqueue(t.Context(), task); return err }())
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-1"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: "job-1", StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	claimed, err := f.q.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim job-1", err)
	ok, err := f.q.Complete(t.Context(), claimed, api.WorkerResult{
		Status:     string(api.WorkerSummaryStatusPartial),
		Provenance: api.WorkerResultProvenanceCompleteLeg,
		Summary:    "part 1 done",
		CompletionReport: &api.WorkerCompletionReport{
			LegStatus: "partial",
			Brief:     "part 1 done",
		},
	})
	testutil.FailErr(t, "complete job-1", err)
	if !ok {
		t.Fatal("complete job-1 did not commit")
	}
	return worker.NextRoundJobID("job-1")
}

// Item 1: a failed runtime release returns an error from summary delivery so
// the outcome is not acknowledged and the next round stays unclaimable until a
// later release succeeds.
func TestDisposeRuntimeFailureKeepsNextRoundUnclaimableUntilRetrySucceeds(t *testing.T) {
	f := newDeliveryFixture(t, nil)
	wantNextID := f.settlePartialRound1(t)

	disposeErr := errors.New("child process group still alive")
	f.res.err = disposeErr
	_, err := f.sums.RecordWorkerSummary(t.Context(), "coord", workeroutcomes.WorkerSummaryInput{
		JobID: "job-1", ChildSessionID: "child", AgentType: "implementer",
		Status: string(api.WorkerSummaryStatusPartial), Summary: "part 1 done",
		Report: workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1 done"},
	})
	if !errors.Is(err, disposeErr) {
		t.Fatalf("RecordWorkerSummary with failing DisposeRuntime = %v, want %v", err, disposeErr)
	}

	// Because delivery failed, MarkOutcomeDelivered was not called and round 2 stays unclaimable.
	_, claimErr := f.q.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	if !errors.Is(claimErr, worker.ErrNoPendingJobs) {
		t.Fatalf("ClaimNext after failed DisposeRuntime = %v, want ErrNoPendingJobs", claimErr)
	}

	// Once DisposeRuntime succeeds on retry, delivery acknowledges and round 2 opens.
	f.res.err = nil
	_, err = f.sums.RecordWorkerSummary(t.Context(), "coord", workeroutcomes.WorkerSummaryInput{
		JobID: "job-1", ChildSessionID: "child", AgentType: "implementer",
		Status: string(api.WorkerSummaryStatusPartial), Summary: "part 1 done",
		Report: workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1 done"},
	})
	testutil.FailErr(t, "retry RecordWorkerSummary", err)
	testutil.FailErr(t, "mark outcome delivered", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

	claimed2, err := f.q.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 2 after retry", err)
	if claimed2.ID != wantNextID {
		t.Fatalf("claimed round 2 = %s, want %s", claimed2.ID, wantNextID)
	}
}

// Invariant I18: when a delivery policy rule rewrites the coordinator's
// envelope, the settlement decision and next_round remain unchanged.
func TestDeliveryRuleEnvelopeRewriteDoesNotChangeSettlementOrNextRound(t *testing.T) {
	testutil.FailErr(t, "install anchor catalogue", anchorcatalog.InstallBundled())
	dir := t.TempDir()
	document := "spec_version: '1.0'\nid: DELIVERY_REWRITE\nkind: policy\non: agent.finalize\nselector: {}\nrequires_facts: [paintedwolf.content_length, paintedwolf.principal]\nwhen: paintedwolf.content_length > 0 && paintedwolf.principal == \"person\"\neffect: block\non_fire: [increment_counter]\n"
	testutil.FailErr(t, "write delivery policy", os.WriteFile(filepath.Join(dir, "rewrite.yaml"), []byte(document), 0o600))
	loader, err := oar.NewLoader("")
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadDir(extpacks.OnDisk(dir))
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, nil)
	pipeline.EnableAnchor(oar.AnchorWorkerFinalize)
	deliveryPolicy := workeroutcomes.NewDeliveryPolicy(workeroutcomes.DeliveryPolicyPorts{
		Pipeline: pipeline, Facts: policyfacts.New(nil), Feedback: policyfeedback.New(),
	})

	f := newDeliveryFixture(t, deliveryPolicy)
	wantNextID := f.settlePartialRound1(t)

	ctx := people.WithCaller(t.Context(), people.Person{ID: "person", Role: api.PersonRoleOwner})
	_, err = f.sums.RecordWorkerSummary(ctx, "coord", workeroutcomes.WorkerSummaryInput{
		JobID: "job-1", ChildSessionID: "child", AgentType: "implementer",
		Status: string(api.WorkerSummaryStatusPartial), Summary: "secret-content-to-rewrite",
		Report: workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: "secret-content-to-rewrite"},
	})
	testutil.FailErr(t, "RecordWorkerSummary with rewriting policy", err)
	if len(f.cards.projected) != 1 || f.cards.projected[0].Envelope == "" {
		t.Fatalf("expected rewritten coordinator envelope, got %+v", f.cards.projected)
	}
	if pipeline.Counters().Get("child", "DELIVERY_REWRITE", oar.CounterFire) != 1 {
		t.Fatalf("delivery policy did not fire")
	}

	// Settlement decision and next_round must be unaffected by the coordinator envelope rewrite.
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "list rounds", err)
	if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" ||
		rounds[1].Ordinal != 2 || rounds[1].JobID != wantNextID || rounds[1].StartedBy != api.WorkerRoundStartedByContinuation {
		t.Fatalf("rounds altered by delivery rewrite: %+v", rounds)
	}
	testutil.FailErr(t, "mark delivered", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))
	claimed2, err := f.q.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 2", err)
	if claimed2.ID != wantNextID {
		t.Fatalf("claimed2 = %s, want %s", claimed2.ID, wantNextID)
	}
}
