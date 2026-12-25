package promptloop_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/eval/episode"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInterruptedInvocationBeforeDuringAndAfterWork(t *testing.T) {
	for _, toolName := range []string{"read", "write"} {
		for _, stage := range []string{"before_start", "during_work", "after_work"} {
			for _, mode := range []string{"restart", "user_stop", "user_stop_cancel"} {
				if stage == "after_work" && mode == "user_stop_cancel" {
					continue
				}
				t.Run(toolName+"/"+stage+"/"+mode, func(t *testing.T) {
					database := testdbfixture.Open(t, "interrupted.db")
					recorder := invocation.NewSQLRecorder(database)
					sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()

					sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
					testutil.FailErr(t, "create session", err)
					testdbseed.InsertSession(t, database, sess.ID, testdbseed.DefaultProjectID)

					contract, ok := toolcontract.Lookup(toolName)
					if !ok {
						t.Fatalf("%s contract missing", toolName)
					}
					args := map[string]any{"path": "a.txt"}
					if toolName == "write" {
						args["content"] = "hello"
					}

					enteredHook := make(chan struct{})
					releaseHook := make(chan struct{})
					enteredHandler := make(chan struct{})
					releaseHandler := make(chan struct{})
					var handlerCalls atomic.Int32

					reg := toolstest.NewRegistry()
					testutil.FailErr(t, "register "+toolName, reg.Register(toolName, func(runCtx context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
						handlerCalls.Add(1)
						if stage == "during_work" {
							close(enteredHandler)
							select {
							case <-releaseHandler:
								return "done", nil
							case <-runCtx.Done():
								return "", runCtx.Err()
							}
						}
						return "done", nil
					}))

					deps := promptloop.StoreDeps(sessionStore)
					deps.Context.Limits = loopTestLimits(2)
					deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("run tool", []llm.MockToolCall{
						{ID: "tc-1", Name: toolName, Args: args},
					})})
					deps.Context.Tools = reg
					deps.Tools.Invocations = recorder
					if stage == "before_start" {
						deps.Tools.BeforeToolRun = func(hookCtx context.Context, _ *api.Session, _ []api.Message, _ string, _ map[string]any) (string, bool, error) {
							close(enteredHook)
							select {
							case <-releaseHook:
								return "", false, nil
							case <-hookCtx.Done():
								return "", false, hookCtx.Err()
							}
						}
					}

					loop := promptloop.NewPromptLoopForTest(deps)
					done := make(chan error, 1)
					go func() {
						_, runErr := loop.Run(ctx, promptloop.PromptRunInput{
							SessionID: sess.ID, Session: sess,
							History: userHistory("run tool"), ProfileID: "implement",
						})
						done <- runErr
					}()

					switch stage {
					case "before_start":
						select {
						case <-enteredHook:
						case runErr := <-done:
							t.Fatalf("loop ended before hook ran: %v", runErr)
						}
						switch mode {
						case "restart":
							count, err := recorder.InterruptRunning(t.Context())
							testutil.FailErr(t, "interrupt running", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							close(releaseHook)
						case "user_stop":
							count, err := recorder.InterruptRunningSession(t.Context(), sess.ID)
							testutil.FailErr(t, "interrupt session", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							close(releaseHook)
						case "user_stop_cancel":
							cancel()
						}
						<-done
					case "during_work":
						select {
						case <-enteredHandler:
						case runErr := <-done:
							t.Fatalf("loop ended before handler ran: %v", runErr)
						}
						switch mode {
						case "restart":
							count, err := recorder.InterruptRunning(t.Context())
							testutil.FailErr(t, "interrupt running", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							close(releaseHandler)
						case "user_stop":
							count, err := recorder.InterruptRunningSession(t.Context(), sess.ID)
							testutil.FailErr(t, "interrupt session", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							cancel()
						case "user_stop_cancel":
							cancel()
						}
						<-done
					case "after_work":
						<-done
						var count int64
						if mode == "restart" {
							count, err = recorder.InterruptRunning(t.Context())
						} else {
							count, err = recorder.InterruptRunningSession(t.Context(), sess.ID)
						}
						testutil.FailErr(t, "interrupt after work", err)
						if count != 0 {
							t.Fatalf("interrupted after work = %d, want 0", count)
						}
					}

					receipts, err := recorder.ListSession(t.Context(), sess.ID)
					testutil.FailErr(t, "list receipts", err)
					if len(receipts) != 1 {
						t.Fatalf("receipts = %d, want 1", len(receipts))
					}
					rec := receipts[0]
					ev := &episode.Evidence{Sessions: []episode.Session{{ID: sess.ID, Invocations: receipts}}}
					ops, err := ev.ReadOperations(t.Context(), recorder)
					testutil.FailErr(t, "read operations", err)
					if len(ops) != 1 {
						t.Fatalf("ops = %d, want 1", len(ops))
					}

					switch stage {
					case "before_start":
						if handlerCalls.Load() != 0 {
							t.Fatalf("handler ran %d times despite interruption before start", handlerCalls.Load())
						}
						if rec.OwnerStarted || !rec.NotInvoked() {
							t.Fatalf("before_start receipt = %+v, want owner_started=false invoked=false", rec)
						}
						if mode != "user_stop_cancel" {
							if rec.Status != api.InvocationStatusInterrupted || rec.Failure == nil || !rec.Failure.Retryable {
								t.Fatalf("before_start receipt = %+v, want interrupted retryable=true", rec)
							}
						}
						if ops[0].EffectState != episode.EffectsNone {
							t.Fatalf("before_start EffectState = %q, want %q", ops[0].EffectState, episode.EffectsNone)
						}
					case "during_work":
						if handlerCalls.Load() != 1 {
							t.Fatalf("handler ran %d times, want 1", handlerCalls.Load())
						}
						wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
						if rec.Status != api.InvocationStatusInterrupted || !rec.OwnerStarted || !rec.InvokedUnknown() {
							t.Fatalf("during_work receipt = %+v, want interrupted owner_started=true invoked=unknown", rec)
						}
						if rec.Failure == nil || rec.Failure.Retryable != wantRetryable {
							t.Fatalf("during_work failure = %+v, want retryable=%v", rec.Failure, wantRetryable)
						}
						if ops[0].EffectState != episode.EffectsUnknown {
							t.Fatalf("during_work EffectState = %q, want %q", ops[0].EffectState, episode.EffectsUnknown)
						}
					case "after_work":
						if handlerCalls.Load() != 1 {
							t.Fatalf("handler ran %d times, want 1", handlerCalls.Load())
						}
						if rec.Status != api.InvocationStatusCompleted || !rec.OwnerStarted || !rec.WasInvoked() || rec.Failure != nil {
							t.Fatalf("after_work receipt = %+v, want completed owner_started=true invoked=true", rec)
						}
						if ops[0].EffectState != episode.EffectsKnown {
							t.Fatalf("after_work EffectState = %q, want %q", ops[0].EffectState, episode.EffectsKnown)
						}
					}
				})
			}
		}
	}
}
