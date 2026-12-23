package app

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// sqlTranscript persists host-kick messages into the real SQLite session_entries
// and messages tables so durable admission recovery observes committed rows.
type sqlTranscript struct {
	database *db.Store
	nextOrd  atomic.Int64
}

func (s *sqlTranscript) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, msg := range msgs {
		entryID := uuid.NewString()
		ord := s.nextOrd.Add(1)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`,
			entryID, sessionID, ord, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (
				id, entry_id, session_id, role, content, origin, authority, trust_tier,
				kind, host_signal_id, ts
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.ID, entryID, sessionID, string(msg.Role), msg.Content,
			string(msg.Origin), string(msg.Authority), string(msg.TrustTier),
			string(msg.Kind), msg.HostSignalID, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqlTranscript) GetMessage(context.Context, string, string) (api.Message, error) {
	return api.Message{}, nil
}

func (s *sqlTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, nil
}

type testSessions struct{}

func (testSessions) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
}

type alwaysNudge struct{}

func (alwaysNudge) ShouldNudge(context.Context, string, string, string) bool { return true }

type testProgressClosureArm struct{}

func (testProgressClosureArm) Arm(context.Context, string, string) {}

// testTasks holds finished tasks as the worker task store does.
type testTasks map[string]api.WorkerTask

func (tasks testTasks) Get(id string) (*api.WorkerTask, bool) {
	task, ok := tasks[id]
	return &task, ok
}

// testWorkerResultProjection skips the transcript projection and keeps the
// real task facts and terminal envelope.
type testWorkerResultProjection struct{ *workeroutcomes.Results }

func (testWorkerResultProjection) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, res api.WorkerResult) (string, error) {
	return res.Status, nil
}
func (testWorkerResultProjection) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

func newTestWorkerResults(tasks testTasks) testWorkerResultProjection {
	return testWorkerResultProjection{workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: tasks, Digests: workeroutcomes.NewDigests()})}
}

type recordedInform struct {
	SessionID string
	Inform    anchor.ID
	Envelope  anchor.Envelope
}

// presentationHost is one run of the engine over a shared database: the real
// presenter, wake loop, kick queue, guidance delivery and redelivery. Its turns
// deliver the queued guidance, as a turn's opening does, while turnsOpen holds.
type presentationHost struct {
	rt            *coordinator.Runtime
	guidance      *guidancedelivery.Service
	presentations *questionledgers.TaskPresenter
	scans         *coordinatorcontrol.Scans
	workers       *worker.SessionOutcomeBridge
	redelivery    *PresentationRedelivery

	tasks          testTasks
	turnsOpen      atomic.Bool
	turns          atomic.Int64
	resumes        atomic.Int64
	failTurn       atomic.Bool
	failSettlement atomic.Bool

	mu      sync.Mutex
	informs []recordedInform
}

func (h *presentationHost) recorded() []recordedInform {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]recordedInform(nil), h.informs...)
}

func newPresentationHost(t *testing.T, database *db.Store, transcript *sqlTranscript, tasks testTasks) *presentationHost {
	t.Helper()
	h := &presentationHost{tasks: tasks}
	h.rt = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, id string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				WorkerCycleIdle:      func(context.Context, *api.Session, string) (bool, error) { return true, nil },
				RunPrompt: func(ctx context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
					if !h.turnsOpen.Load() {
						return nil, nil
					}
					h.turns.Add(1)
					if h.failTurn.Load() {
						return nil, errors.New("turn could not open")
					}
					return nil, h.guidance.DeliverPending(ctx, in.SessionID)
				},
				RunWaitResume: func(context.Context, string, loopwake.WaitDelivery) (*promptresult.Result, error) {
					h.resumes.Add(1)
					return nil, nil
				},
				QueueInform: func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
					h.mu.Lock()
					h.informs = append(h.informs, recordedInform{SessionID: sessionID, Inform: inform, Envelope: env})
					h.mu.Unlock()
					h.guidance.Emit(ctx, sessionID, inform, env)
				},
			}
		},
	})
	h.guidance = newTestGuidance(t, database, transcript, h.rt, &h.failSettlement)
	h.presentations = newTaskPresenter(database)
	h.scans = &coordinatorcontrol.Scans{
		Runtime:       h.rt,
		Presentations: h.presentations,
		Wait: coordinatorcontrol.ScanWaitState{
			Requested: func(context.Context, string, string) bool { return true },
		},
	}
	h.workers = &worker.SessionOutcomeBridge{
		Workers:       &coordinatorcontrol.Workers{Runtime: h.rt},
		Loop:          h.rt.CoordinatorLoop().Nudges,
		State:         alwaysNudge{},
		Closure:       testProgressClosureArm{},
		Presentations: h.presentations,
		Results:       newTestWorkerResults(tasks),
		TaskLookup: func(_ context.Context, jobID string) (*api.WorkerTask, error) {
			task, ok := tasks[jobID]
			if !ok {
				return nil, errors.New("task not found")
			}
			return &task, nil
		},
	}
	h.redelivery = &PresentationRedelivery{
		Database:      database,
		Presentations: h.presentations,
		Scans:         h.scans,
		Redeliverers:  []PresentationRedeliverer{h.scans, h.workers},
		Held:          bindPresentationClaims(h.presentations, h.rt.Kicks(), h.rt.CoordinatorLoop().Nudges),
	}
	return h
}

// turnsDone waits for every turn the host started.
func (h *presentationHost) turnsDone(ctx context.Context) {
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)
}

func newTestGuidance(t *testing.T, database *db.Store, transcript *sqlTranscript, rt *coordinator.Runtime, failSettlement *atomic.Bool) *guidancedelivery.Service {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   []string{"recall", "scan_compare", "update_progress", "wait"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	kicks := rt.Kicks()
	kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join("..", "..")}))
	svc := guidancedelivery.New(testSessions{}, transcript, transcript, nil, nil, nil)
	svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) {
		return reader, nil
	})
	svc.Bind(kicks, rt.Anchors())
	testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())
	svc.SetKickAdmittedWithClaimObserver(func(ctx context.Context, sessionID, _, _, receiptID string, claim kick.PresentationClaim) error {
		if failSettlement.Load() {
			return errors.New("injected settlement storage failure after transcript commit")
		}
		return settleAdmittedKickPresentation(ctx, database, sessionID, receiptID, claim)
	})
	return svc
}

func messageCount(t *testing.T, database *db.Store, sessionID string) int {
	t.Helper()
	var n int
	testutil.FailErr(t, "count messages", database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&n))
	return n
}

type presentationRow struct {
	arbitrationID, state, receipt string
	generation                    int64
}

func readPresentation(t *testing.T, database *db.Store, sessionID, occurrenceKey string) presentationRow {
	t.Helper()
	var row presentationRow
	testutil.FailErr(t, "read presentation "+occurrenceKey, database.QueryRowContext(t.Context(), `
		SELECT arbitration_id, state, receipt_id, claim_generation FROM presentation_arbitrations
		WHERE destination_session_id = ? AND occurrence_key = ?`, sessionID, occurrenceKey).
		Scan(&row.arbitrationID, &row.state, &row.receipt, &row.generation))
	return row
}

func workerOccurrenceKey(kind questionledgers.TaskPresentationKind, task api.WorkerTask) string {
	return "task:" + string(kind) + ":" + questionledgers.WorkerCompletionID(task.ID, task.CompletedAt)
}

// reserveAbandoned leaves the reservation a delivery that died makes.
func reserveAbandoned(t *testing.T, database *db.Store, kind questionledgers.TaskPresentationKind, id, sessionID string) string {
	t.Helper()
	occ, claimID, err := questionledgers.TaskOccurrence(kind, id)
	testutil.FailErr(t, "build occurrence", err)
	reserved, granted, err := questionledgers.ReservePresentation(t.Context(), database, occ, sessionID, questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient, ID: claimID, ReceiptID: claimID,
	})
	testutil.FailErr(t, "reserve presentation", err)
	if !granted {
		t.Fatalf("%s %s reservation not granted", kind, id)
	}
	return reserved.OccurrenceKey
}
