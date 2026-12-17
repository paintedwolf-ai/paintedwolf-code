package promptloop

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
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
				observePrompt: func(frame inject.CoordinatorTurnFrame) {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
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
				observePrompt: func(frame inject.CoordinatorTurnFrame) {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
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
				observePrompt: func(frame inject.CoordinatorTurnFrame) {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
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
				observePrompt: func(frame inject.CoordinatorTurnFrame) {
					for _, ref := range frame.ObservedWorkerResults {
						if ref.ResultID != "result-"+ref.JobID {
							t.Errorf("wrong result owner: %+v", ref)
						}
						observed = append(observed, ref.JobID)
					}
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
