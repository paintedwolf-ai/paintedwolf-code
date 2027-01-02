package inputs_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecretResolutionRetainsOnlyReferenceAndRollsBackFailedCapture(t *testing.T) {
	for _, mode := range []string{"success", "capture error", "empty reference"} {
		t.Run(mode, func(t *testing.T) {
			mgr, store, _, _ := testManagerWithRegistry(t)
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"ask-user-host@1.0.0": askUserTestManifest()})
			ctx := workflowCaller(t, store)
			run, err := startRun(ctx, mgr, "sess-1", "ask-user-host", "1.0.0")
			if err != nil {
				t.Fatalf("operation failed: %v", err)
			}
			ask, err := mgr.Asks.RequestUserInput(ctx, "sess-1", workflowinputs.UserInputRequest{Prompt: "Provide registry key", ResponseType: api.FeedbackResponseSecret, Secret: &workflowdef.SecretInputSpec{Name: "Registry key", Purpose: "Publish artifact", Scope: "chat"}, ToolCallID: "capture-call"})
			if err != nil {
				t.Fatalf("operation failed: %v", err)
			}
			const raw = "protected-response-never-persisted"
			const ref = "{{paintedwolf-secret:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa}}"
			discarded := 0
			mgr.Asks.SetSecretCapture(func(_ context.Context, req workflowinputs.SecretCaptureRequest) (workflowinputs.SecretCaptureResult, error) {
				if req.Value != raw || req.SessionID != "sess-1" || req.PersonID == "" || req.OperationID != "ask_user:"+ask.PhaseID {
					t.Fatalf("capture identity=%+v", req)
				}
				result := workflowinputs.SecretCaptureResult{Reference: ref, Discard: func(context.Context) error { discarded++; return nil }}
				if mode == "capture error" {
					return result, errors.New("storage refused")
				}
				if mode == "empty reference" {
					result.Reference = ""
				}
				return result, nil
			})
			_, err = mgr.Asks.ResolveUserSecret(ctx, "sess-1", run.ID, ask.PhaseID, raw)
			if (err == nil) != (mode == "success") {
				t.Fatalf("resolution error=%v", err)
			}
			vars, readErr := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
			if readErr != nil {
				t.Fatalf("read retained workflow variables: %v", readErr)
			}
			msgs, readErr := store.Transcript.GetMessages(ctx, "sess-1")
			if readErr != nil {
				t.Fatalf("read retained transcript: %v", readErr)
			}
			for _, value := range []any{vars, msgs} {
				encoded, e := json.Marshal(value)
				if e != nil {
					t.Fatalf("encode retained state: %v", e)
				}
				if strings.Contains(string(encoded), raw) {
					t.Fatal("raw response persisted")
				}
			}
			pending, isPending := runstate.CoordinatorAskPendingFromVars(vars)
			if mode == "success" {
				if isPending || discarded != 0 {
					t.Fatalf("successful capture pending=%v discards=%d", isPending, discarded)
				}
				encoded, _ := json.Marshal(vars)
				if !strings.Contains(string(encoded), ref) {
					t.Fatal("retained secret reference missing")
				}
			} else if !isPending || pending.ID != ask.PhaseID || discarded != 1 {
				t.Fatalf("failed capture changed pending ask=%+v pending=%v discards=%d", pending, isPending, discarded)
			}
		})
	}
}

func TestResolveUserSecretRejectsRevisionChangeDuringCapture(t *testing.T) {
	mgr, store, _, _ := testManagerWithRegistry(t)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"ask-user-host@1.0.0": askUserTestManifest()})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "ask-user-host", "1.0.0")
	if err != nil {
		t.Fatalf("startRun: %v", err)
	}
	ask, err := mgr.Asks.RequestUserInput(ctx, "sess-1", workflowinputs.UserInputRequest{
		Prompt:       "Provide registry key",
		ResponseType: api.FeedbackResponseSecret,
		Secret:       &workflowdef.SecretInputSpec{Name: "Registry key", Purpose: "Publish artifact", Scope: "chat"},
		ToolCallID:   "capture-rev-race",
	})
	if err != nil {
		t.Fatalf("RequestUserInput: %v", err)
	}
	current, err := mgr.Store.Runs.Get(ctx, run.ID)
	if err != nil {
		t.Fatalf("Get run: %v", err)
	}
	expectedRev := current.Revision
	discarded := 0
	mgr.Asks.SetSecretCapture(func(captureCtx context.Context, _ workflowinputs.SecretCaptureRequest) (workflowinputs.SecretCaptureResult, error) {
		// Simulate a concurrent write bumping the run revision before Stamp locks.
		if _, stampErr := mgr.Vars.Stamp(captureCtx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
			vars["concurrent_bump"] = true
			return vars, true, nil
		}); stampErr != nil {
			t.Fatalf("concurrent stamp: %v", stampErr)
		}
		return workflowinputs.SecretCaptureResult{
			Reference: "{{paintedwolf-secret:bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb}}",
			Discard:   func(context.Context) error { discarded++; return nil },
		}, nil
	})
	_, err = mgr.Asks.ResolveUserSecret(runstate.WithExpectedRevision(ctx, expectedRev), "sess-1", run.ID, ask.PhaseID, "secret-value")
	if !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("ResolveUserSecret err = %v, want ErrRevisionConflict", err)
	}
	if discarded != 1 {
		t.Fatalf("discarded = %d, want 1", discarded)
	}
}
