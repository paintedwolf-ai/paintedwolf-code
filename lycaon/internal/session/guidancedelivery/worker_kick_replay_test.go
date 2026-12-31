package guidancedelivery

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

type replayTranscriptAdapter struct {
	st *store.Repositories
}

func (a replayTranscriptAdapter) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return a.st.Transcript.AppendMessages(ctx, sessionID, msgs...)
}

func (a replayTranscriptAdapter) AppendWorkerNotice(
	ctx context.Context,
	sessionID string,
	msg api.Message,
	notice api.WorkerResultRef,
) (api.Message, error) {
	return a.st.Transcript.AppendWorkerNotice(ctx, sessionID, msg, notice)
}

type replaySessionLoader struct {
	st *store.Repositories
}

func (l replaySessionLoader) Get(ctx context.Context, id string) (*api.Session, error) {
	return l.st.Sessions.Get(ctx, id)
}

type replayJobMap map[string]*api.WorkerTask

func (j replayJobMap) Get(id string) (*api.WorkerTask, bool) {
	task, ok := j[id]
	return task, ok
}

func (j replayJobMap) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := j[id]
	return task, ok, nil
}

type replayDecisionLookup map[string]api.WorkerDecisionRequest

func (d replayDecisionLookup) Get(_ context.Context, child string) (api.WorkerDecisionRequest, bool, error) {
	req, ok := d[child]
	return req, ok, nil
}

type replayTouchLookup map[string][]string

func (t replayTouchLookup) Paths(jobID string) []string { return t[jobID] }

type workerKickReplayHarness struct {
	t         *testing.T
	db        *db.Store
	st        *store.Repositories
	records   *workerrecords.Store
	sess      *api.Session
	coord     workerrecords.Actor
	jobs      replayJobMap
	decisions *mutableDecisions
	svc       *Service
}

func newWorkerKickReplayHarness(t *testing.T, decisionPending bool) *workerKickReplayHarness {
	t.Helper()
	ctx := t.Context()
	database := testdbfixture.Open(t, "worker-kick-replay.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(database)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create coordinator session", err)

	records := workerrecords.New(database)
	jobs := replayJobMap{}
	roster := workerroster.Source{
		Reader: workerops.Reader{
			Records:   records,
			Jobs:      jobs,
			Decisions: replayDecisionLookup{},
		},
		Touches: replayTouchLookup{},
		Shown:   workerroster.NewShownQuestions(),
	}

	decisions := &mutableDecisions{pending: decisionPending}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
		Tasks:        &workerGeneration{generation: 1},
		Digests:      workeroutcomes.NewDigests(),
		Decisions:    decisions,
		Presentation: st.WorkerPresentation,
	})
	results.SetResultNotices(roster.ResultNotice)

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)

	svc := New(replaySessionLoader{st: st}, st.Transcript, replayTranscriptAdapter{st: st}, &mutableCycleState{}, results, nil)
	reader := br07CoordinatorReader(t)
	svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) { return reader, nil })
	svc.Bind(kicks, anchor.NewBus(kicks))
	testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())

	return &workerKickReplayHarness{
		t:         t,
		db:        database,
		st:        st,
		records:   records,
		sess:      sess,
		coord:     workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID},
		jobs:      jobs,
		decisions: decisions,
		svc:       svc,
	}
}

type settledWorkerRoundSpec struct {
	name             string
	jobID            string
	jobAttempt       int
	resultAttempt    int
	resultID         string
	checkpointID     string
	markPresented    bool
	priorRecordJobID string
	priorStatus      api.WorkerSummaryStatus
}

func (h *workerKickReplayHarness) seedSettledRound(spec settledWorkerRoundSpec) {
	h.t.Helper()
	ctx := h.t.Context()
	now := timelayout.Format(time.Now().UTC())
	childID := "child-" + spec.jobID
	_, err := h.db.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, 'implementer', ?, ?, ?, ?, NULL)`,
		childID, testdbseed.DefaultProjectID, h.sess.ID, now, now, now, h.sess.ID)
	testutil.FailErr(h.t, "insert worker child session", err)

	w, err := h.records.CreateWorker(ctx, h.coord, workerrecords.Op{ID: "create-" + spec.jobID}, workerrecords.WorkerSpec{
		Name:           spec.name,
		AgentType:      "implementer",
		ScopeMode:      "write",
		Charter:        api.WorkerTaskCharter{Goal: "inspect"},
		ChildSessionID: childID,
	})
	testutil.FailErr(h.t, "create worker", err)

	_, err = h.db.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', 'inspect', 'brief', ?)`,
		spec.jobID, testdbseed.DefaultProjectID, h.sess.ID, childID, now)
	testutil.FailErr(h.t, "insert worker job", err)

	attemptID := uuid.NewString()
	resultAttempt := spec.resultAttempt
	if resultAttempt <= 0 {
		resultAttempt = 1
	}
	_, err = h.db.ExecContext(ctx, `INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at)
		VALUES (?, ?, ?, ?, 'succeeded', ?)`,
		attemptID, spec.jobID, resultAttempt, uuid.NewString(), now)
	testutil.FailErr(h.t, "insert worker attempt", err)

	_, err = h.records.AdmitRound(ctx, h.coord, workerrecords.Op{ID: "admit-" + spec.jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID:           spec.jobID,
		ExecutionTarget: "local",
	})
	testutil.FailErr(h.t, "admit worker round", err)
	_, err = h.db.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, spec.jobID)
	testutil.FailErr(h.t, "complete worker job", err)

	if spec.resultID != "" {
		_, err = h.db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, worker_attempt_id, status, created_at)
			VALUES (?, ?, ?, 'complete', ?)`,
			spec.resultID, spec.jobID, attemptID, now)
		testutil.FailErr(h.t, "insert worker result", err)
	}

	settled, err := db.New(h.db).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(now),
		CheckpointID: spec.checkpointID,
		JobID:        spec.jobID,
	})
	testutil.FailErr(h.t, "settle worker round", err)
	if settled != 1 {
		h.t.Fatalf("settled %d rounds for %s, want 1", settled, spec.jobID)
	}

	if spec.markPresented {
		if spec.resultID == "" {
			h.t.Fatal("markPresented requires a non-empty resultID")
		}
		_, err = h.db.ExecContext(ctx, `INSERT INTO worker_result_presentations (result_id, notice_id, lease_id)
			VALUES (?, 'prior-notice', '')`,
			spec.resultID)
		testutil.FailErr(h.t, "insert committed worker presentation", err)
	}

	jobAttempt := spec.jobAttempt
	if jobAttempt <= 0 {
		jobAttempt = resultAttempt
	}
	h.jobs[spec.jobID] = &api.WorkerTask{
		ID:              spec.jobID,
		ParentSessionID: h.sess.ID,
		Status:          api.WorkerStatusComplete,
		Attempt:         jobAttempt,
		Result: &api.WorkerResult{
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		},
	}

	seedMsgs := []api.Message{
		{
			ID:        uuid.NewString(),
			Role:      api.MessageRoleUser,
			Origin:    api.MessageOriginUser,
			Content:   "please inspect",
			CreatedAt: time.Now().UTC(),
		},
	}
	if spec.priorRecordJobID != "" {
		if spec.priorRecordJobID != spec.jobID {
			_, err = h.db.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
				VALUES (?, ?, ?, ?, 'implementer', 'complete', 'other', 'brief', ?)`,
				spec.priorRecordJobID, testdbseed.DefaultProjectID, h.sess.ID, childID, now)
			testutil.FailErr(h.t, "insert unrelated prior worker job", err)
		}
		seedMsgs = append(seedMsgs, api.Message{
			ID:         uuid.NewString(),
			Role:       api.MessageRoleUser,
			Origin:     api.MessageOriginHost,
			Authority:  api.ContentAuthorityNone,
			TrustTier:  api.ContentTrustTierTrusted,
			Visibility: api.MessageVisibilityInternal,
			WorkerID:   spec.priorRecordJobID,
			Content:    "Worker summary.",
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID:       spec.priorRecordJobID,
				ChildSessionID: "child-" + spec.priorRecordJobID,
				AgentType:      "implementer",
				Status:         spec.priorStatus,
				Envelope:       "Worker summary.",
			},
			CreatedAt: time.Now().UTC(),
		})
	}
	testutil.FailErr(h.t, "seed transcript", h.st.Transcript.AppendMessages(ctx, h.sess.ID, seedMsgs...))
}

func (h *workerKickReplayHarness) countWorkerResultNotices(messageID string) int {
	h.t.Helper()
	var n int
	err := h.db.QueryRowContext(h.t.Context(), `SELECT COUNT(*) FROM worker_result_notices WHERE message_id = ?`, messageID).Scan(&n)
	testutil.FailErr(h.t, "count worker_result_notices", err)
	return n
}

func (h *workerKickReplayHarness) countWorkerPresentations(resultID string) int {
	h.t.Helper()
	var n int
	err := h.db.QueryRowContext(h.t.Context(), `SELECT COUNT(*) FROM worker_result_presentations WHERE result_id = ?`, resultID).Scan(&n)
	testutil.FailErr(h.t, "count worker_result_presentations", err)
	return n
}

func countHistoryKickDataParts(history []api.Message) int {
	count := 0
	for _, m := range history {
		if m.Kind != api.MessageKindHostKick {
			continue
		}
		for _, p := range m.ContentParts {
			if p.Source == api.ContentSourceWorkerResultData && strings.TrimSpace(p.Content) != "" {
				count++
			}
		}
	}
	return count
}

type workerKickReplayCase struct {
	name               string
	spec               settledWorkerRoundSpec
	decisionPending    bool
	wantNoticeRows     int
	wantHistDataParts  int
	wantPresentations  int
	wantTailNoticeSelf bool
}

func runWorkerKickReplayCase(t *testing.T, tc workerKickReplayCase) {
	ctx := t.Context()
	h := newWorkerKickReplayHarness(t, tc.decisionPending)
	h.seedSettledRound(tc.spec)

	env := anchor.Envelope{Subject: tc.spec.jobID, WorkerAttempt: tc.spec.jobAttempt}
	if tc.decisionPending {
		env.WorkerDecisionRequest = map[string]any{
			"blocker_class": "decision",
			"worker":        tc.spec.name,
			"question":      "Proceed with option A?",
			"options":       []string{"A", "B"},
		}
	}
	h.svc.Emit(ctx, h.sess.ID, anchor.WorkerTaskFinished, env)
	testutil.FailErr(t, "deliver pending worker kick", h.svc.DeliverPending(ctx, h.sess.ID))

	// Reload from SQLite to verify durable replay across restart.
	reloaded, err := h.st.Transcript.GetMessages(ctx, h.sess.ID)
	testutil.FailErr(t, "reload transcript from sqlite", err)

	var storedKick *api.Message
	for i := range reloaded {
		if reloaded[i].Kind == api.MessageKindHostKick {
			storedKick = &reloaded[i]
		}
	}
	if storedKick == nil {
		t.Fatalf("expected persisted host_kick in sqlite, got %d messages", len(reloaded))
	}
	if storedKick.WorkerID != tc.spec.jobID {
		t.Fatalf("stored kick WorkerID = %q, want %q", storedKick.WorkerID, tc.spec.jobID)
	}
	if gotNotices := h.countWorkerResultNotices(storedKick.ID); gotNotices != tc.wantNoticeRows {
		t.Fatalf("worker_result_notices rows for %s = %d, want %d", storedKick.ID, gotNotices, tc.wantNoticeRows)
	}

	history := api.FilterProviderPromptHistory(reloaded)
	if gotData := countHistoryKickDataParts(history); gotData != tc.wantHistDataParts {
		t.Fatalf("provider history kick worker_result_data parts = %d, want %d", gotData, tc.wantHistDataParts)
	}

	tail := api.LiveHostSignalTailMessages(reloaded)
	if len(tail) != 1 {
		t.Fatalf("live tail len = %d, want 1", len(tail))
	}
	if tail[0].WorkerID != tc.spec.jobID {
		t.Fatalf("live tail WorkerID = %q, want %q", tail[0].WorkerID, tc.spec.jobID)
	}
	if tc.wantTailNoticeSelf && tail[0].RequestAssembly.NoticeMessageID != storedKick.ID {
		t.Fatalf("live tail NoticeMessageID = %q, want %q", tail[0].RequestAssembly.NoticeMessageID, storedKick.ID)
	}

	// Retry before assistant reply preserves one-turn authority idempotently.
	if retryTail := api.LiveHostSignalTailMessages(reloaded); len(retryTail) != 1 {
		t.Fatalf("retry live tail len = %d, want 1", len(retryTail))
	}

	assembled := append(append([]api.Message(nil), history...), tail...)
	currentNotices := workercompletion.CurrentWorkerNotices(assembled)
	if !slices.Equal(currentNotices, []string{storedKick.ID}) {
		t.Fatalf("CurrentWorkerNotices = %v, want [%s]", currentNotices, storedKick.ID)
	}

	if tc.spec.resultID != "" {
		if gotPres := h.countWorkerPresentations(tc.spec.resultID); gotPres != tc.wantPresentations {
			t.Fatalf("worker_result_presentations for %s = %d, want %d", tc.spec.resultID, gotPres, tc.wantPresentations)
		}
	}

	// Persisting an assistant reply and reloading from SQLite consumes live authority.
	testutil.FailErr(t, "append assistant reply", h.st.Transcript.AppendMessages(ctx, h.sess.ID, api.Message{
		ID:        uuid.NewString(),
		Role:      api.MessageRoleAssistant,
		Content:   "Acknowledged.",
		CreatedAt: time.Now().UTC(),
	}))
	afterReply, err := h.st.Transcript.GetMessages(ctx, h.sess.ID)
	testutil.FailErr(t, "reload transcript after reply", err)
	if consumedTail := api.LiveHostSignalTailMessages(afterReply); len(consumedTail) != 0 {
		t.Fatalf("live tail after assistant reply len = %d, want 0", len(consumedTail))
	}
}

func TestWorkerFinishedKickReplayThroughSQLiteAndProductionAdapters(t *testing.T) {
	cases := []workerKickReplayCase{
		{
			name: "unpresented_with_handle_dedups_and_binds_notice",
			spec: settledWorkerRoundSpec{
				name:             "scout",
				jobID:            "job-normal",
				jobAttempt:       1,
				resultAttempt:    1,
				resultID:         "res-normal",
				priorRecordJobID: "job-normal",
				priorStatus:      api.WorkerSummaryStatusComplete,
			},
			wantNoticeRows:     1,
			wantHistDataParts:  0,
			wantPresentations:  0,
			wantTailNoticeSelf: true,
		},
		{
			name: "presented_pending_overlay_attributes_without_manufacturing_notice",
			spec: settledWorkerRoundSpec{
				name:             "builder",
				jobID:            "job-overlay",
				jobAttempt:       1,
				resultAttempt:    1,
				resultID:         "res-overlay",
				checkpointID:     "cp-overlay",
				markPresented:    true,
				priorRecordJobID: "job-overlay",
				priorStatus:      api.WorkerSummaryStatusComplete,
			},
			wantNoticeRows:     0,
			wantHistDataParts:  0,
			wantPresentations:  1,
			wantTailNoticeSelf: true,
		},
		{
			name: "missing_result_handle_attributes_without_manufacturing_notice",
			spec: settledWorkerRoundSpec{
				name:             "reviewer",
				jobID:            "job-no-handle",
				jobAttempt:       1,
				resultAttempt:    1,
				resultID:         "",
				priorRecordJobID: "job-no-handle",
				priorStatus:      api.WorkerSummaryStatusComplete,
			},
			wantNoticeRows:     0,
			wantHistDataParts:  0,
			wantPresentations:  0,
			wantTailNoticeSelf: true,
		},
		{
			name: "nonterminal_decision_pending_retains_decision_data_without_notice",
			spec: settledWorkerRoundSpec{
				name:             "decider",
				jobID:            "job-decision",
				jobAttempt:       1,
				resultAttempt:    1,
				resultID:         "res-decision",
				priorRecordJobID: "job-decision",
				priorStatus:      api.WorkerSummaryStatusNeedsDecision,
			},
			decisionPending:    true,
			wantNoticeRows:     0,
			wantHistDataParts:  1,
			wantPresentations:  0,
			wantTailNoticeSelf: true,
		},
		{
			name: "unrelated_worker_terminal_record_does_not_dedup_target_kick",
			spec: settledWorkerRoundSpec{
				name:             "target",
				jobID:            "job-target",
				jobAttempt:       1,
				resultAttempt:    1,
				resultID:         "",
				priorRecordJobID: "job-unrelated",
				priorStatus:      api.WorkerSummaryStatusComplete,
			},
			wantNoticeRows:     0,
			wantHistDataParts:  1,
			wantPresentations:  0,
			wantTailNoticeSelf: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runWorkerKickReplayCase(t, tc)
		})
	}
}

func TestWorkerFinishedKickStaleAttemptDoesNotConsumeOrFallback(t *testing.T) {
	ctx := t.Context()
	h := newWorkerKickReplayHarness(t, false)
	// Result row belongs to attempt 1 while job reports attempt 2: RecordWorkerResultNotice
	// rejects the stale attempt mismatch with ErrWorkerNoticeObsolete.
	h.seedSettledRound(settledWorkerRoundSpec{
		name:             "stale",
		jobID:            "job-stale",
		jobAttempt:       2,
		resultAttempt:    1,
		resultID:         "res-stale",
		priorRecordJobID: "job-stale",
		priorStatus:      api.WorkerSummaryStatusComplete,
	})

	h.svc.Emit(ctx, h.sess.ID, anchor.WorkerTaskFinished, anchor.Envelope{
		Subject:       "job-stale",
		WorkerAttempt: 1,
	})
	// Result row belongs to attempt 1 while job reports attempt 2: real
	// ObserveCompletion detects the attempt mismatch and returns ErrTornWorkerRead
	// without persisting a fallback kick or manufacturing a notice row.
	if err := h.svc.DeliverPending(ctx, h.sess.ID); !errors.Is(err, workeroutcomes.ErrTornWorkerRead) {
		t.Fatalf("DeliverPending stale attempt mismatch err = %v, want %v", err, workeroutcomes.ErrTornWorkerRead)
	}

	reloaded, err := h.st.Transcript.GetMessages(ctx, h.sess.ID)
	testutil.FailErr(t, "reload transcript", err)
	for _, msg := range reloaded {
		if msg.Kind == api.MessageKindHostKick {
			t.Fatalf("mismatched attempt persisted host_kick %s (WorkerID=%q), want rollback", msg.ID, msg.WorkerID)
		}
	}
	var noticeCount int
	err = h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_result_notices WHERE result_id = 'res-stale'`).Scan(&noticeCount)
	testutil.FailErr(t, "count stale worker_result_notices", err)
	if noticeCount != 0 {
		t.Fatalf("worker_result_notices for stale attempt = %d, want 0", noticeCount)
	}
}

func TestNonWorkerFinishedPhaseKickStaysUnattributed(t *testing.T) {
	ctx := t.Context()
	h := newWorkerKickReplayHarness(t, false)
	h.svc.kicks.QueueDeferredLatest(h.sess.ID, anchor.PhaseEntered.String(), "coordinator-phase-advanced")
	msgs, err := h.svc.TakePhase(ctx, h.sess.ID)
	testutil.FailErr(t, "take phase kick", err)
	if len(msgs) != 1 {
		t.Fatalf("TakePhase len = %d, want 1", len(msgs))
	}
	if msgs[0].WorkerID != "" {
		t.Fatalf("non-worker phase kick WorkerID = %q, want empty", msgs[0].WorkerID)
	}
}
