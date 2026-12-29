package promptloop

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type overflowOnceStreamLLM struct {
	calls int
}

func (s *overflowOnceStreamLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "done"}, nil
}

func (s *overflowOnceStreamLLM) Stream(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	s.calls++
	if s.calls == 1 {
		return nil, &failure.ProviderContextTooSmallError{ProviderID: "mock", Model: "mock-model"}
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: "done", Done: true}
	close(ch)
	return ch, nil
}

func completeSummaryMessage(id, jobID, state, legStatus string) api.Message {
	env := ""
	if state != "" || legStatus != "" {
		env = workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
			State:  state,
			Report: workercompletion.WorkerCompletionReport{LegStatus: legStatus},
		})
	}
	return api.Message{
		ID:      id,
		Role:    api.MessageRoleTool,
		Content: "result",
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: jobID, ResultHandle: "result-" + jobID,
			Status:   api.WorkerSummaryStatus(state),
			Envelope: env,
		},
	}
}

func TestObservePromptStampsActualRequestWorkerJobIDsAfterFit(t *testing.T) {
	t.Run("fit_request_omission_and_envelope_filtering", func(t *testing.T) {
		var observed []string
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Model: ModelDeps{
				LLM: successStreamLLM{},
				FitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
					// Simulate projection/compaction dropping job-dropped between admission and submission.
					kept := make([]api.Message, 0, len(req.Messages))
					for _, m := range req.Messages {
						if m.WorkerSummary != nil && m.WorkerSummary.WorkerID == "job-dropped" {
							continue
						}
						kept = append(kept, m)
					}
					req.Messages = kept
					return req, nil
				},
			},
			Context: ContextDeps{
				BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return history, nil
				},
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		})

		history := []api.Message{
			completeSummaryMessage("m0", "job-pre-intent", string(api.WorkerSummaryStatusComplete), "complete"),
			{ID: "m1", Role: api.MessageRoleUser, Content: "intent"},
			completeSummaryMessage("m2", "job-visible", string(api.WorkerSummaryStatusComplete), "complete"),
			completeSummaryMessage("m3", "job-dropped", string(api.WorkerSummaryStatusComplete), "complete"),
			{ID: "m4", Role: api.MessageRoleTool, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-no-envelope", Status: api.WorkerSummaryStatusComplete}},
			completeSummaryMessage("m5", "job-partial", string(api.WorkerSummaryStatusComplete), "partial"),
			{ID: "m6", Role: api.MessageRoleTool, WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID:        "job-decision",
				Status:          api.WorkerSummaryStatusComplete,
				Envelope:        workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{State: "complete", Report: workercompletion.WorkerCompletionReport{LegStatus: "complete"}}),
				DecisionRequest: &api.WorkerDecisionRequest{Question: "proceed?"},
			}},
		}
		st := &promptLoopTurnState{
			turnStreamState: turnStreamState{
				observePrompt: func(frame inject.CoordinatorTurnFrame) error {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
					return nil
				},
			},
		}
		sess := &api.Session{ID: "session-1", ProjectID: "project-1"}
		var records actionoutcome.Sessions
		leaseCtx := openWaitResumeTurn(t.Context(), records.For(sess.ID).Turns, sess.ID, "lease-1")
		if _, _, err := loop.Model.runAssistantStreamTurn(leaseCtx, sess.ID, sess, history, st, "implement", 0, 3, true); err != nil {
			t.Fatalf("runAssistantStreamTurn: %v", err)
		}
		if !slices.Equal(observed, []string{"job-visible"}) {
			t.Fatalf("ObservedWorkerResults = %v, want [job-visible]", observed)
		}
	})

	t.Run("compaction_view_without_inline_marker_omits_covered_job", func(t *testing.T) {
		var observed []string
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Model: ModelDeps{LLM: successStreamLLM{}},
			Context: ContextDeps{
				// Persisted CompactionView projection yields only post-watermark history (no inline CompactionCheckpoint).
				BuildMessages: func(_ context.Context, _ *api.Session, _ []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return []api.Message{
						{ID: "v1", Role: api.MessageRoleUser, Content: "intent"},
						completeSummaryMessage("v2", "job-recent", string(api.WorkerSummaryStatusComplete), "complete"),
					}, nil
				},
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		})

		rawHistory := []api.Message{
			{ID: "r1", Role: api.MessageRoleUser, Content: "intent"},
			completeSummaryMessage("r2", "job-compacted-by-view", string(api.WorkerSummaryStatusComplete), "complete"),
			completeSummaryMessage("r3", "job-recent", string(api.WorkerSummaryStatusComplete), "complete"),
		}
		st := &promptLoopTurnState{
			turnStreamState: turnStreamState{
				observePrompt: func(frame inject.CoordinatorTurnFrame) error {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
					return nil
				},
			},
		}
		sess := &api.Session{ID: "session-1", ProjectID: "project-1"}
		var records actionoutcome.Sessions
		leaseCtx := openWaitResumeTurn(t.Context(), records.For(sess.ID).Turns, sess.ID, "lease-1")
		if _, _, err := loop.Model.runAssistantStreamTurn(leaseCtx, sess.ID, sess, rawHistory, st, "implement", 0, 3, true); err != nil {
			t.Fatalf("runAssistantStreamTurn: %v", err)
		}
		if !slices.Equal(observed, []string{"job-recent"}) {
			t.Fatalf("ObservedWorkerResults = %v, want [job-recent] (job-compacted-by-view must stay deliverable)", observed)
		}
	})
}

func TestObservePromptStampsActualRequestWorkerJobIDsAfterRetryAndNonWait(t *testing.T) {
	t.Run("overflow_retry_binds_observed_ids_to_succeeding_request", func(t *testing.T) {
		var observed []string
		llmStub := &overflowOnceStreamLLM{}
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Model: ModelDeps{
				LLM: llmStub,
				CompactAfterContextOverflow: func(_ context.Context, _ *api.Session, _ []api.Message, _ int) ([]api.Message, error) {
					return []api.Message{
						{ID: "o1", Role: api.MessageRoleUser, Content: "intent"},
						completeSummaryMessage("o2", "job-a", string(api.WorkerSummaryStatusComplete), "complete"),
					}, nil
				},
			},
			Context: ContextDeps{
				BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return history, nil
				},
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		})

		initialHistory := []api.Message{
			{ID: "o1", Role: api.MessageRoleUser, Content: "intent"},
			completeSummaryMessage("o2", "job-a", string(api.WorkerSummaryStatusComplete), "complete"),
			completeSummaryMessage("o3", "job-b-overflow-dropped", string(api.WorkerSummaryStatusComplete), "complete"),
		}
		st := &promptLoopTurnState{
			turnStreamState: turnStreamState{
				observePrompt: func(frame inject.CoordinatorTurnFrame) error {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
					return nil
				},
			},
		}
		sess := &api.Session{ID: "session-1", ProjectID: "project-1"}
		var records actionoutcome.Sessions
		leaseCtx := openWaitResumeTurn(t.Context(), records.For(sess.ID).Turns, sess.ID, "lease-1")
		if _, _, err := loop.Model.runAssistantStreamTurn(leaseCtx, sess.ID, sess, initialHistory, st, "implement", 0, 3, true); err != nil {
			t.Fatalf("runAssistantStreamTurn: %v", err)
		}
		if llmStub.calls != 2 {
			t.Fatalf("expected 2 LLM attempts (initial overflow + retry), got %d", llmStub.calls)
		}
		if !slices.Equal(observed, []string{"job-a"}) {
			t.Fatalf("ObservedWorkerResults = %v, want [job-a] from succeeding retry request", observed)
		}
	})

	t.Run("non_wait_stream_skips_parsing_and_clears_stale_observed_ids", func(t *testing.T) {
		var observed []string
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Model: ModelDeps{LLM: successStreamLLM{}},
			Context: ContextDeps{
				BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return history, nil
				},
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		})

		history := []api.Message{
			{ID: "n1", Role: api.MessageRoleUser, Content: "intent"},
			completeSummaryMessage("n2", "job-visible", string(api.WorkerSummaryStatusComplete), "complete"),
		}
		st := &promptLoopTurnState{
			coordinatorFrame: inject.CoordinatorTurnFrame{
				ObservedWorkerResults: []api.WorkerResultRef{{JobID: "job-stale-from-prior-attempt"}},
			},
			turnStreamState: turnStreamState{
				observePrompt: func(frame inject.CoordinatorTurnFrame) error {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
					return nil
				},
			},
		}
		sess := &api.Session{ID: "session-1", ProjectID: "project-1"}
		if _, _, err := loop.Model.runAssistantStreamTurn(t.Context(), sess.ID, sess, history, st, "implement", 0, 3, false); err != nil {
			t.Fatalf("runAssistantStreamTurn: %v", err)
		}
		if len(observed) != 0 {
			t.Fatalf("expected non-wait stream to clear stale IDs and skip parsing, got %v", observed)
		}
	})
}

type turnOpening func(ctx context.Context, turns *actionoutcome.History[actionoutcome.TurnRecord], sessionID, leaseID string) context.Context

func openWaitResumeTurn(ctx context.Context, turns *actionoutcome.History[actionoutcome.TurnRecord], sessionID, leaseID string) context.Context {
	ctx, _ = actionoutcome.BeginTurn(actionoutcome.WithLease(ctx, leaseID, &actionoutcome.Handoff{}), turns, sessionID, uuid.NewString())
	return ctx
}

// A wait resume binds its lease before the executor opens the turn. Each
// output that turn settles presents every claimed result once on the lease
// route; a turn or independent work without that lease presents none.
func TestWakeTurnPresentsEachClaimedResultOnItsLease(t *testing.T) {
	const observed = 4
	openings := []struct {
		name   string
		leased bool
		open   turnOpening
	}{
		{"wait resume turn", true, openWaitResumeTurn},
		{"turn without a lease", false, func(ctx context.Context, turns *actionoutcome.History[actionoutcome.TurnRecord], sessionID, _ string) context.Context {
			ctx, _ = actionoutcome.BeginTurn(ctx, turns, sessionID, uuid.NewString())
			return ctx
		}},
		{"independent work inside a wait resume turn", false, func(ctx context.Context, turns *actionoutcome.History[actionoutcome.TurnRecord], sessionID, leaseID string) context.Context {
			return actionoutcome.IndependentWork(openWaitResumeTurn(ctx, turns, sessionID, leaseID))
		}},
	}
	for _, opening := range openings {
		for _, claimed := range []int{1, observed} {
			t.Run(fmt.Sprintf("%s/%d_claimed", opening.name, claimed), func(t *testing.T) {
				ctx := t.Context()
				directory := t.TempDir()
				database := testdbfixture.OpenPath(t, filepath.Join(directory, "store.db"))
				testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, directory)
				repos := store.NewSQL(database)
				sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				exec := func(query string, args ...any) {
					t.Helper()
					_, err := database.ExecContext(ctx, query, args...)
					testutil.FailErr(t, "arrange durable state", err)
				}
				history := []api.Message{{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "fan out"}}
				claims := await.BatchClaims{}
				want := map[string]bool{}
				for i := range observed {
					job := uuid.NewString()
					attempt := uuid.NewString()
					exec(`INSERT INTO worker_jobs(id,project_id,parent_session_id,agent_type,status,prompt,brief,created_at)
 VALUES(?,?,?,'researcher','complete','read','inspect',CURRENT_TIMESTAMP)`, job, testdbseed.DefaultProjectID, sess.ID)
					exec(`INSERT INTO worker_attempts(id,worker_job_id,attempt,claim_token,status,started_at)
 VALUES(?,?,1,?,'succeeded',CURRENT_TIMESTAMP)`, attempt, job, uuid.NewString())
					exec(`INSERT INTO worker_results(id,worker_job_id,worker_attempt_id,status,created_at)
 VALUES(?,?,?,'complete',CURRENT_TIMESTAMP)`, "result-"+job, job, attempt)
					history = append(history, completeSummaryMessage(uuid.NewString(), job, string(api.WorkerSummaryStatusComplete), "complete"))
					if i < claimed {
						claims[await.WorkerClaim{JobID: job, Attempt: 1}] = struct{}{}
						want["result-"+job] = true
					}
				}
				lease := uuid.NewString()
				winner, err := json.Marshal(await.Condition{Kind: await.AllWorkersIdle})
				testutil.FailErr(t, "encode winner", err)
				exec(`INSERT INTO wait_leases(id,session_id,project_id,tool_call_id,profile_id,status,until_complete,conditions_json,winner_json,created_at,updated_at,resume_delivered_at)
 VALUES(?,?,?,'wait','profile','resolved',1,'[]',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, lease, sess.ID, testdbseed.DefaultProjectID, string(winner))
				_, _, err = repos.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{ID: lease, SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, InputDigest: "wake", InputJSON: "{}", Origin: store.PromptSubmissionOriginLoopWake})
				testutil.FailErr(t, "admit wait resume", err)
				execution, err := repos.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginLoopWake, InputJSON: "{}", SubmissionIDs: []string{lease}})
				testutil.FailErr(t, "begin turn", err)

				var snapshots []string
				loop := NewPromptLoopForTest(PromptLoopDeps{
					Model: ModelDeps{LLM: successStreamLLM{}},
					Context: ContextDeps{
						BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
							return history, nil
						},
						ContextSurfaceDeps: ContextSurfaceDeps{BatchSnapshot: func(sessionID, leaseID string) (int, await.BatchClaims) {
							snapshots = append(snapshots, leaseID)
							if sessionID != sess.ID || leaseID != lease {
								return 0, nil
							}
							return claimed, maps.Clone(claims)
						}},
					},
					Projection: ProjectionDeps{
						SettleModelOutput: repos.Turns.SettleModelOutput,
						AppendMessages:    repos.Transcript.AppendMessages,
						UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
							_, err := repos.Transcript.UpdateMessage(ctx, sessionID, messageID, msg)
							return err
						},
					},
				})
				var records actionoutcome.Sessions
				turnCtx := opening.open(ctx, records.For(sess.ID).Turns, sess.ID, lease)
				st := &promptLoopTurnState{
					attemptID:       execution.Attempt.ID,
					turnStreamState: turnStreamState{observePrompt: func(inject.CoordinatorTurnFrame) error { return nil }},
				}
				if _, _, err := loop.Model.runAssistantStreamTurn(turnCtx, sess.ID, sess, history, st, "implement", 0, 3, true); err != nil {
					t.Fatalf("runAssistantStreamTurn: %v", err)
				}

				rows, err := database.QueryContext(ctx, "SELECT result_id, notice_id, lease_id FROM worker_result_presentations")
				testutil.FailErr(t, "read presentations", err)
				defer rows.Close()
				presented := map[string]bool{}
				for rows.Next() {
					var result, notice, leaseID string
					testutil.FailErr(t, "scan presentation", rows.Scan(&result, &notice, &leaseID))
					if notice != "" || leaseID != lease || presented[result] {
						t.Fatalf("presentation %s: notice=%q lease=%q repeated=%v, want one lease route on %s", result, notice, leaseID, presented[result], lease)
					}
					presented[result] = true
				}
				testutil.FailErr(t, "iterate presentations", rows.Err())
				if !opening.leased {
					want = map[string]bool{}
				}
				if !maps.Equal(presented, want) {
					t.Fatalf("presented %v, want %v", slices.Sorted(maps.Keys(presented)), slices.Sorted(maps.Keys(want)))
				}
				if opening.leased != (len(snapshots) > 0) || slices.ContainsFunc(snapshots, func(id string) bool { return id != lease }) {
					t.Fatalf("batch snapshots taken for %v; leased=%v", snapshots, opening.leased)
				}
			})
		}
	}
}
