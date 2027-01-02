package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnnudges"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

const noticeBase = 4

// roundHost is one process that runs the round job-1: its queue, its prompt
// loop and what it tells the coordinator, over a store that outlives it.
type roundHost struct {
	store   *db.Store
	queue   *worker.SQLQueue
	loop    *promptloop.PromptLoop
	claim   *api.WorkerTask
	events  *refusableEvents
	workers *coordinatorcontrol.Workers
	// calls counts the model's tool calls of this run, which stops after limit.
	calls, limit int
	told         *[]int64
}

type refusableEvents struct {
	*db.Store
	refuse bool
}

func (e *refusableEvents) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if e.refuse {
		return nil, errors.New("disk full")
	}
	return e.Store.BeginTx(ctx, opts)
}

func (h *roundHost) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if h.calls >= h.limit {
		return &modelcall.Completion{Content: "Stopping here."}, nil
	}
	h.calls++
	return &modelcall.Completion{ToolCalls: []api.ToolCall{{
		ID: fmt.Sprintf("call-%d", h.calls), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat %d.txt", h.calls)},
	}}}, nil
}

func (h *roundHost) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := h.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	chunks := make(chan modelcall.StreamChunk, 1)
	chunks <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true}
	close(chunks)
	return chunks, nil
}

type listedTools []tools.ToolMeta

func (l listedTools) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	return l, nil
}

func (listedTools) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func startRoundHost(t *testing.T, database *db.Store, told *[]int64) *roundHost {
	t.Helper()
	services := worker.NewSQLServices(database, 1)
	h := &roundHost{store: database, queue: services.Queue, events: &refusableEvents{Store: database}, told: told}
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{LoopWakeDeps: func() loopwake.LoopDeps {
		return loopwake.LoopDeps{
			GetSession: func(_ context.Context, id string) (*api.Session, error) {
				return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
			},
			IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ParentReading{Known: true}, nil
			},
			QueueInform: func(_ context.Context, sessionID string, id anchor.ID, env anchor.Envelope) {
				if sessionID == "coord-1" && id == anchor.WorkerRoundNotice {
					*told = append(*told, env.WorkerRoundNotice.Threshold)
				}
			},
		}
	}})
	workers := &coordinatorcontrol.Workers{Runtime: rt, EventsDB: h.events}
	h.workers = workers
	nudges := &promptsource.Nudges{
		Nudges: &turnnudges.Service{}, Workers: services.Tasks, Progress: services.Queue,
		Rounds: spawn.RoundPolicy{ConsumptionNoticeModelCalls: noticeBase}, RoundNotice: workers.RoundNotice,
	}
	deps := nudges.Build()
	deps.CheckSpendCeiling = nil
	registry := toolstest.NewRegistry()
	testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "file contents", nil
	}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	h.loop = promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			Tools: registry, Policy: listedTools(registry.List()),
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			HostFacts: func(context.Context, *api.Session, string) (prompts.HostFacts, error) {
				return prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: "agent"}, nil
			},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
		},
		Model: promptloop.ModelDeps{LLM: h},
		Closeout: promptloop.CloseoutDeps{
			EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) { return nil, nil },
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
		Nudges: deps,
		Control: promptloop.ControlDeps{WorkerGracefulCancelPending: func(context.Context, *api.Session) (string, bool, error) {
			return "interrupted", h.calls >= h.limit, nil
		}},
	})
	return h
}

// run claims the round and lets its worker call the model calls times.
func (h *roundHost) run(t *testing.T, calls int) {
	t.Helper()
	claim, err := h.queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "host", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim the round", err)
	if claim == nil {
		t.Fatal("the round is not runnable")
	}
	h.claim, h.calls, h.limit = claim, 0, calls
	child := &api.Session{ID: claim.ChildSessionID, ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}
	_, err = h.loop.Run(t.Context(), promptloop.PromptRunInput{
		SessionID: child.ID, Session: child, ProfileID: "implementer",
		History: []api.Message{{Role: api.MessageRoleUser, Content: "Read the files."}},
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: child.ID, WorkerJobID: claim.ID}},
	})
	testutil.FailErr(t, "run the round", err)
	if h.calls != calls {
		t.Fatalf("the worker called the model %d times, want %d", h.calls, calls)
	}
}

// A coordinator hears of each consumption threshold of a round once, however
// often the round is interrupted and resumed, and of one whose notice could
// not be stored as soon as it can be.
func TestAThresholdIsToldOnceHoweverTheRoundResumes(t *testing.T) {
	resumes := map[string]func(*testing.T, *roundHost) *roundHost{
		"retry": func(t *testing.T, h *roundHost) *roundHost {
			retried, err := h.queue.Retry(t.Context(), h.claim, errors.New("connection lost"))
			testutil.FailErr(t, "retry the round", err)
			if !retried {
				t.Fatal("the round was not retried")
			}
			return h
		},
		"answer": func(t *testing.T, h *roundHost) *roundHost {
			decisions := sessiondecisions.NewSQL(h.store)
			_, err := decisions.Put(t.Context(), api.WorkerDecisionRequest{
				ChildSessionID: h.claim.ChildSessionID, WorkerID: h.claim.ID, Question: "Which format?", Options: []string{"first", "second"},
			})
			testutil.FailErr(t, "ask", err)
			won, err := h.queue.Complete(t.Context(), h.claim, api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)})
			testutil.FailErr(t, "hold the round", err)
			if !won {
				t.Fatal("the round was not held")
			}
			asked, _, err := decisions.Get(t.Context(), h.claim.ChildSessionID)
			testutil.FailErr(t, "read the question", err)
			testutil.FailErr(t, "answer", worker.NewSQLDecisionResolver(store.NewSQL(h.store), h.queue).
				Resolve(t.Context(), asked, api.Message{Role: api.MessageRoleUser, Content: "first"}))
			return h
		},
		"restart": func(t *testing.T, h *roundHost) *roundHost {
			_, err := h.queue.Retry(t.Context(), h.claim, errors.New("host stopped"))
			testutil.FailErr(t, "release the round", err)
			return startRoundHost(t, h.store, h.told)
		},
	}
	for name, resume := range resumes {
		for _, first := range []int{noticeBase - 1, noticeBase, noticeBase + 1} {
			for _, refused := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s after %d calls, refused=%t", name, first, refused), func(t *testing.T) {
					database := openHostRecordsTestDB(t)
					startRound(t, database, api.WorkerTask{ID: "job-1"}, nil)
					var told []int64
					h := startRoundHost(t, database, &told)
					h.events.refuse = refused
					h.run(t, first)
					if refused && len(told) != 0 {
						t.Fatalf("told of %v without a record", told)
					}
					h = resume(t, h)
					h.events.refuse = false
					h.run(t, 1)
					if first+1 >= noticeBase && !slices.Equal(told, []int64{noticeBase}) {
						t.Fatalf("after the first resume the coordinator was told of %v, want [%d]", told, noticeBase)
					}
					h = resume(t, h)
					h.run(t, 2*noticeBase-first)
					resume(t, h).run(t, 1)
					want := []int64{noticeBase, 2 * noticeBase}
					if !slices.Equal(told, want) {
						t.Errorf("the coordinator was told of %v, want %v", told, want)
					}
					var recorded int
					testutil.FailErr(t, "count notices", database.QueryRowContext(t.Context(),
						`SELECT count(*) FROM event_log WHERE kind = 'notice' AND task_id = 'job-1'`).Scan(&recorded))
					if recorded != len(want) {
						t.Errorf("%d notices are recorded, want %d", recorded, len(want))
					}
				})
			}
		}
	}
}

// Each silence of a round is told at each of its thresholds, also when two of
// them last equally long between the same model calls.
func TestEachSilenceOfARoundIsTold(t *testing.T) {
	const after = 10 * time.Minute
	database := openHostRecordsTestDB(t)
	startRound(t, database, api.WorkerTask{ID: "job-1"}, nil)
	var told []int64
	h := startRoundHost(t, database, &told)
	watched := map[string]bool{}
	h.workers.OnWatchRunning = func(_ context.Context, _, _ string, _ watchkind.WorkerEvent, _, occurrence, _ string) {
		watched[occurrence] = true
	}
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now, progress := started, started
	rounds := &worker.QuietRounds{
		Jobs: func(context.Context) ([]api.WorkerTask, error) {
			return []api.WorkerTask{{
				ID: "job-1", ParentSessionID: "coord-1", ChildSessionID: "child-job-1", AgentType: "implementer",
				Status: api.WorkerStatusRunning, StartedAt: &started, CreatedAt: started, ToolLoopsUsed: 7,
			}}, nil
		},
		Progress: func(context.Context, string) (time.Time, error) { return progress, nil },
		Notify:   h.workers.RoundNotice, After: after, Now: func() time.Time { return now },
	}
	rounds.Check(t.Context())
	for _, step := range []struct {
		name       string
		progressed bool
		want       []int64
	}{
		{"the first tool is silent", false, []int64{int64(after)}},
		{"it ends, and the second is silent as long", true, []int64{int64(after), int64(after)}},
		{"the second stays silent", false, []int64{int64(after), int64(after), int64(2 * after)}},
	} {
		if step.progressed {
			progress = now
		}
		now = now.Add(after)
		rounds.Check(t.Context())
		if len(watched) != len(step.want) {
			t.Fatalf("%s sent %d distinct watch occurrences, want %d", step.name, len(watched), len(step.want))
		}
		if !slices.Equal(told, step.want) {
			t.Fatalf("%s: told %v, want %v", step.name, told, step.want)
		}
	}
}
