package promptloop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

type partialFailingStreamLLM struct {
	err error
}

func (s partialFailingStreamLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, s.err
}

func (s partialFailingStreamLLM) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: "partial answer"}
	ch <- modelcall.StreamChunk{Err: s.err, Done: true}
	close(ch)
	return ch, nil
}

type successStreamLLM struct{}

func (s successStreamLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "final answer"}, nil
}

func (s successStreamLLM) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: "partial "}
	ch <- modelcall.StreamChunk{Content: "final answer", Done: true}
	close(ch)
	return ch, nil
}

func TestAssistantStreamSuccessClearsActiveProjectionBeforeCommit(t *testing.T) {
	var lifecycle []string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Model: ModelDeps{
			LLM: successStreamLLM{},
		},
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				lifecycle = append(lifecycle, "append")
				return nil
			},
			Streams: &testMessageStreams{
				cachelive: func(_, _, _ string, _ []string, _ int) {
					lifecycle = append(lifecycle, "live-cache")
				},
				cachereplay: func(_, _ string, _ []string) {
					lifecycle = append(lifecycle, "replay-cache")
				},
				project: func(_ context.Context, _ string, _ api.Message) error {
					lifecycle = append(lifecycle, "project")
					return nil
				},
				finish: func(_ context.Context, _ string) {
					lifecycle = append(lifecycle, "clear")
				},
			},
			UpdateMessage: func(_ context.Context, _, _ string, _ api.Message) error {
				lifecycle = append(lifecycle, "update")
				return nil
			},
		},
	})
	sess := &api.Session{ID: "session-1", ProjectID: "project-1"}

	_, _, err := loop.Model.runAssistantStreamTurn(
		context.Background(), sess.ID, sess, nil, &promptLoopTurnState{}, "worker", 0, 3, false,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	clearIdx, updateIdx := -1, -1
	for i, step := range lifecycle {
		switch step {
		case "clear":
			if clearIdx == -1 {
				clearIdx = i
			}
		case "update":
			if updateIdx == -1 {
				updateIdx = i
			}
		}
	}
	if clearIdx == -1 || updateIdx == -1 {
		t.Fatalf("lifecycle = %v, want both clear and update", lifecycle)
	}
	if clearIdx > updateIdx {
		t.Fatalf("clear must precede the durable commit: lifecycle = %v", lifecycle)
	}
}

func TestAssistantStreamFailureClearsActiveProjectionAfterPartialContent(t *testing.T) {
	providerErr := errors.New("provider disconnected")
	var lifecycle []string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Model: ModelDeps{
			LLM: partialFailingStreamLLM{err: providerErr},
		},
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				lifecycle = append(lifecycle, "append")
				return nil
			},
			Streams: &testMessageStreams{
				cachelive: func(_, _, _ string, _ []string, _ int) {
					lifecycle = append(lifecycle, "live-cache")
				},
				project: func(_ context.Context, _ string, _ api.Message) error {
					lifecycle = append(lifecycle, "project")
					return nil
				},
				finish: func(_ context.Context, _ string) {
					lifecycle = append(lifecycle, "clear")
				},
			},
		},
	})
	sess := &api.Session{ID: "session-1", ProjectID: "project-1"}

	_, _, err := loop.Model.runAssistantStreamTurn(
		context.Background(), sess.ID, sess, nil, &promptLoopTurnState{}, "worker", 0, 3, false,
	)
	if !errors.Is(err, providerErr) {
		t.Fatalf("error = %v, want provider disconnect", err)
	}

	want := []string{"live-cache", "append", "clear"}
	if len(lifecycle) != len(want) {
		t.Fatalf("lifecycle = %v, want %v", lifecycle, want)
	}
	for i := range want {
		if lifecycle[i] != want[i] {
			t.Fatalf("lifecycle = %v, want %v", lifecycle, want)
		}
	}
}

func TestCoordinatorStreamFailureWithdrawsPartialDraftAfterLiveFlush(t *testing.T) {
	providerErr := errors.New("provider disconnected")
	var lifecycle []string
	var withdrawn api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Model: ModelDeps{
			LLM: partialFailingStreamLLM{err: providerErr},
		},
		Context: ContextDeps{
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				lifecycle = append(lifecycle, "append")
				return nil
			},
			Streams: &testMessageStreams{
				cachelive: func(_, _, _ string, _ []string, _ int) {
					lifecycle = append(lifecycle, "live-cache")
				},
				project: func(_ context.Context, _ string, _ api.Message) error {
					lifecycle = append(lifecycle, "project")
					return nil
				},
				finish: func(_ context.Context, _ string) {
					lifecycle = append(lifecycle, "clear")
				},
			},
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				lifecycle = append(lifecycle, "withdraw")
				withdrawn = msg
				return nil
			},
		},
	})
	sess := &api.Session{ID: "session-1", ProjectID: "project-1"}

	_, _, err := loop.Model.runAssistantStreamTurn(
		context.Background(), sess.ID, sess, nil, &promptLoopTurnState{}, "coordinator", 0, 3, false,
	)
	if !errors.Is(err, providerErr) {
		t.Fatalf("error = %v, want provider disconnect", err)
	}
	if withdrawn.DraftStatus != api.DraftStatusWithdrawn || withdrawn.Content != "" {
		t.Fatalf("withdrawn draft = %+v", withdrawn)
	}
	want := []string{"live-cache", "append", "clear", "withdraw"}
	if len(lifecycle) != len(want) {
		t.Fatalf("lifecycle = %v, want %v", lifecycle, want)
	}
	for i := range want {
		if lifecycle[i] != want[i] {
			t.Fatalf("lifecycle = %v, want %v", lifecycle, want)
		}
	}
}

func TestOps8StreamDecisionPrecedesEveryContentDelivery(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		name := "allow"
		if blocked {
			name = "block"
		}
		t.Run(name, func(t *testing.T) {
			reviewed := false
			updates, replays := 0, 0
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Model: ModelDeps{
					LLM: successStreamLLM{},
				},
				Context: ContextDeps{
					BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return history, nil
					},
				},
				Projection: ProjectionDeps{
					AppendMessages: func(_ context.Context, _ string, messages ...api.Message) error {
						for _, message := range messages {
							if message.Content != "" {
								t.Fatal("[OAR-OPS-6] placeholder published unreviewed content")
							}
						}
						return nil
					},
					Streams: &testMessageStreams{
						cachelive: func(_, _, content string, tokens []string, _ int) {
							if content != "" || len(tokens) != 0 {
								t.Fatal("[OAR-OPS-6] live cache exposed partial content")
							}
						},
						cachereplay: func(_, content string, tokens []string) {
							replays++
							if !reviewed || blocked || !strings.Contains(content, "final answer") || !strings.Contains(strings.Join(tokens, ""), "final answer") {
								t.Fatalf("[OAR-OPS-6] replay content=%q tokens=%v", content, tokens)
							}
						},
						project: func(_ context.Context, _ string, message api.Message) error {
							if message.Content != "" {
								t.Fatal("[OAR-OPS-6] live projection exposed content")
							}
							return nil
						},
						finish: func(context.Context, string) {},
					},
					UpdateMessage: func(_ context.Context, _, _ string, message api.Message) error {
						updates++
						if !reviewed || blocked || !strings.Contains(message.Content, "final answer") {
							t.Fatalf("[OAR-OPS-6] persisted content %q", message.Content)
						}
						return nil
					},
				},
				Closeout: CloseoutDeps{
					EvaluateContentAnchor: func(_ context.Context, _ *api.Session, anchor string, observation oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
						if anchor != oar.AnchorContentOutput {
							return nil, false
						}
						if len(observation.Segments) != 1 || !strings.Contains(observation.Segments[0].Content, "final answer") {
							t.Fatalf("[OAR-OPS-6] incomplete buffer: %#v", observation.Segments)
						}
						reviewed = true
						if blocked {
							return guidance.NewRefusal(policycode.ToolArgsInvalid, "withheld"), true
						}
						return nil, false
					},
				},
			})
			sess := &api.Session{ID: "buffer-test", ParentSessionID: "parent"}
			_, _, err := loop.Model.runAssistantStreamTurn(t.Context(), sess.ID, sess, nil, &promptLoopTurnState{}, "worker", 0, 3, false)
			if blocked {
				if err == nil || updates != 0 || replays != 0 {
					t.Fatalf("[OAR-OPS-6] blocked delivery: err=%v updates=%d replays=%d", err, updates, replays)
				}
			} else if err != nil || updates != 1 || replays != 1 {
				t.Fatalf("[OAR-OPS-6] reviewed delivery: err=%v updates=%d replays=%d", err, updates, replays)
			}
		})
	}
}

// Every streamed row outside a worker carries the live draft status Den reads,
// whichever tool profile the turn runs under (coordinator, editor actions, agents)
// and whether a person or the host started it. Model rounds and closeout turns
// both stream through runAssistantStreamTurn.
func TestStreamedRowCarriesLiveDraftStatusOutsideWorkers(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("load tool profiles: %v", err)
	}
	sessions := []*api.Session{
		{ID: "session-1", ProjectID: "project-1"},
		{ID: "worker-1", ProjectID: "project-1", ParentSessionID: "session-1"},
	}
	for _, profile := range profiles {
		for _, sess := range sessions {
			for _, hostTurn := range []bool{false, true} {
				var appended, projected []api.Message
				loop := NewPromptLoopForTest(PromptLoopDeps{
					Model: ModelDeps{LLM: successStreamLLM{}},
					Context: ContextDeps{
						BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
							return history, nil
						},
					},
					Projection: ProjectionDeps{
						AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
							appended = append(appended, msgs...)
							return nil
						},
						Streams: &testMessageStreams{
							project: func(_ context.Context, _ string, msg api.Message) error {
								projected = append(projected, msg)
								return nil
							},
						},
						UpdateMessage: func(context.Context, string, string, api.Message) error { return nil },
					},
				})
				_, _, err := loop.Model.runAssistantStreamTurn(
					t.Context(), sess.ID, sess, nil, &promptLoopTurnState{}, profile.ID, 0, 3, hostTurn,
				)
				if err != nil {
					t.Fatalf("%s/%s: stream: %v", profile.ID, sess.ID, err)
				}
				want := api.DraftStatus("")
				if !sess.IsWorkerChild() {
					want = api.DraftStatusLive
				}
				rows := slices.Concat(appended, projected)
				if len(rows) == 0 {
					t.Fatalf("%s/%s: no streamed row", profile.ID, sess.ID)
				}
				for _, row := range rows {
					if row.Role == api.MessageRoleAssistant && row.DraftStatus != want {
						t.Fatalf("%s/%s/host=%v: streamed row draft_status = %q, want %q", profile.ID, sess.ID, hostTurn, row.DraftStatus, want)
					}
				}
			}
		}
	}
}
