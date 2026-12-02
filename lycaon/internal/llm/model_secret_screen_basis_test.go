package llm

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScreenBasisBindsThinkingOverrideStyle(t *testing.T) {
	screen := &ModelSecretScreen{}
	destination := ScreenDestination{ID: "fixture"}
	req := modelcall.CompletionRequest{
		Model:                 "fixture",
		ThinkingOverride:      &modelcall.ThinkingOverride{Mode: "fixed", Effort: "high"},
		ThinkingOverrideStyle: modelinfo.ThinkStyleEffortLevels,
	}
	_, basis, err := screen.ScreenWithBasis(t.Context(), destination, "policy", req)
	testutil.FailErr(t, "screen request", err)
	if screen.FreshBasis(t.Context(), destination, "policy", req, basis, false) != BasisUnchanged {
		t.Fatal("unchanged request should remain fresh")
	}
	req.ThinkingOverrideStyle = modelinfo.ThinkStyleBudgetTokens
	if screen.FreshBasis(t.Context(), destination, "policy", req, basis, false) != BasisChanged {
		t.Fatal("a different thinking override style must require screening again")
	}
}

func TestFreshBasisFirstPassNeverCallsWaitingOnlyEvidenceReader(t *testing.T) {
	destination := ScreenDestination{ID: "fixture"}
	req := modelcall.CompletionRequest{
		Model: "fixture",
		Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "sess-1", RootSessionID: "sess-1"},
	}

	t.Run("waiting-only reader returns BasisWouldWait on first pass without calling it", func(t *testing.T) {
		var waitCalls atomic.Int32
		var changed atomic.Bool
		screen := NewModelSecretScreen(modelScreenMatcher(t), nil)
		screen.SetManagedSecretEvidence(func(_ context.Context, _, _ string) ([]secretmatch.Remembered, error) {
			waitCalls.Add(1)
			if changed.Load() {
				return []secretmatch.Remembered{{
					Secret: "rotated-secret-value-1122", Name: "ROTATED", RuleID: secretmatch.ManagedRuleID,
					Reference: "{{paintedwolf-secret:rotated-ref}}", NonDisclosable: true,
				}}, nil
			}
			return nil, nil
		})

		_, basis, err := screen.ScreenWithBasis(t.Context(), destination, "policy", req)
		testutil.FailErr(t, "initial screen", err)
		if waitCalls.Load() != 1 {
			t.Fatalf("initial screen wait calls = %d, want 1", waitCalls.Load())
		}

		// First pass (allowWait=false) must never call the waiting reader.
		if got := screen.FreshBasis(t.Context(), destination, "policy", req, basis, false); got != BasisWouldWait {
			t.Fatalf("first pass with waiting-only reader = %v, want %v", got, BasisWouldWait)
		}
		if waitCalls.Load() != 1 {
			t.Fatalf("first pass invoked waiting reader: total wait calls = %d, want 1", waitCalls.Load())
		}

		// Later pass (allowWait=true) invokes the waiting reader and reports unchanged/changed.
		if got := screen.FreshBasis(t.Context(), destination, "policy", req, basis, true); got != BasisUnchanged {
			t.Fatalf("allowWait=true unchanged = %v, want %v", got, BasisUnchanged)
		}
		if waitCalls.Load() != 2 {
			t.Fatalf("allowWait=true wait calls = %d, want 2", waitCalls.Load())
		}

		changed.Store(true)
		if got := screen.FreshBasis(t.Context(), destination, "policy", req, basis, true); got != BasisChanged {
			t.Fatalf("allowWait=true changed = %v, want %v", got, BasisChanged)
		}
		if waitCalls.Load() != 3 {
			t.Fatalf("allowWait=true changed wait calls = %d, want 3", waitCalls.Load())
		}
	})

	t.Run("screen with neither reader retains existing behavior on first pass", func(t *testing.T) {
		screen := &ModelSecretScreen{}
		_, basis, err := screen.ScreenWithBasis(t.Context(), destination, "policy", req)
		testutil.FailErr(t, "initial screen", err)
		if got := screen.FreshBasis(t.Context(), destination, "policy", req, basis, false); got != BasisUnchanged {
			t.Fatalf("inert screen first pass = %v, want %v", got, BasisUnchanged)
		}
	})
}

func TestScreenBasisRejectsUnencodablePayload(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  modelcall.CompletionRequest
	}{
		{"response schema", modelcall.CompletionRequest{
			ResponseFormat: modelcall.JSONSchemaFormat("fixture", json.RawMessage(`{`)),
		}},
		{"tool schema", modelcall.CompletionRequest{
			Tools: []tools.ToolMeta{{Name: "fixture", ArgsSchema: map[string]any{"invalid": make(chan struct{})}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destination := ScreenDestination{ID: "fixture"}
			for _, screen := range []*ModelSecretScreen{nil, {}} {
				_, valid, err := screen.ScreenWithBasis(t.Context(), destination, "policy", modelcall.CompletionRequest{})
				testutil.FailErr(t, "screen encodable request", err)
				if screen.FreshBasis(t.Context(), destination, "policy", tc.req, valid, false) != BasisChanged {
					t.Fatal("an encoding failure must invalidate a previously screened basis")
				}
				_, invalid, err := screen.ScreenWithBasis(t.Context(), destination, "policy", tc.req)
				testutil.FailErr(t, "screen unencodable request", err)
				if invalid.valid || screen.FreshBasis(t.Context(), destination, "policy", tc.req, invalid, false) != BasisChanged {
					t.Fatal("an unencodable request must never produce a reusable basis")
				}
			}
		})
	}
}

type countingDigestScreen struct {
	*ModelSecretScreen
	passes atomic.Int32
}

func (s *countingDigestScreen) ScreenWithBasis(ctx context.Context, dest ScreenDestination, policy string, req modelcall.CompletionRequest) (modelcall.CompletionRequest, screenBasis, error) {
	s.passes.Add(1)
	return s.ModelSecretScreen.ScreenWithBasis(ctx, dest, policy, req)
}

func TestUnencodableScreenBasisRescreensAfterContention(t *testing.T) {
	inner := &concurrencyTrackingProvider{id: "fixture"}
	screen := &countingDigestScreen{ModelSecretScreen: &ModelSecretScreen{}}
	provider := &secretScreenedProvider{inner: inner, screen: screen}
	plane := NewUtilityPlane()
	release, err := plane.lanes.acquireForeground(t.Context(), inner.id, true)
	testutil.FailErr(t, "hold inference slot", err)
	defer release()

	adm := &callAdmission{plane: plane, capacityKey: inner.id, singleFlight: true, foreground: true}
	req := modelcall.CompletionRequest{
		ResponseFormat: modelcall.JSONSchemaFormat("fixture", json.RawMessage(`{`)),
	}
	done := make(chan error, 1)
	go func() {
		_, err := provider.completeAdmitted(t.Context(), req, adm)
		done <- err
	}()
	awaitForegroundWaiter(t, plane.lanes, inner.id)
	if passes, calls := screen.passes.Load(), inner.calls.Load(); passes != 1 || calls != 0 {
		t.Fatalf("before admission: screening passes = %d, provider calls = %d, want 1 and 0", passes, calls)
	}
	release()
	testutil.FailErr(t, "finish contended request", <-done)
	if passes, calls := screen.passes.Load(), inner.calls.Load(); passes != 2 || calls != 1 {
		t.Fatalf("after admission: screening passes = %d, provider calls = %d, want 2 and 1", passes, calls)
	}
}

func TestScreenedOpeningTrackingReusesOnlyTheSameMessageVersion(t *testing.T) {
	ctx := t.Context()
	matcher := modelScreenMatcher(t)
	opening := api.Message{
		ID: "opening", Seq: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, Content: "Connect with " + modelScreenGitHubToken,
	}
	stored, changed := RedactMessageForStorage(ctx, matcher, opening)
	if !changed {
		t.Fatal("opening must be screened in the stored transcript")
	}
	const reference = "{{paintedwolf-secret:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa}}"
	var asks, commits int
	screen := NewModelSecretScreen(matcher, func(_ context.Context, alert secretmatch.Alert) (secretmatch.Resolution, error) {
		asks++
		if alert.ReviewValue != modelScreenGitHubToken {
			t.Fatal("the admitted opening was not presented for review")
		}
		return secretmatch.Resolution{Decision: secretmatch.TrackAndReplace}, nil
	})
	screen.SetManagedSecretAdopter(func(_ context.Context, req ManagedSecretAdoptRequest) (string, error) {
		if req.Value != modelScreenGitHubToken || req.ProjectID != "project-1" || req.SessionID != "session-1" {
			t.Fatal("adoption did not retain the admitted value and ownership")
		}
		return reference, nil
	})
	ctx = WithOpeningUserScreen(ctx, "session-1", "project-1", opening, func(_ context.Context, prior, replacement api.Message) error {
		commits++
		if prior.Seq != stored.Seq || prior.Content != stored.Content || replacement.HostSecretRedaction.References() != 1 ||
			!strings.Contains(replacement.Content, reference) || strings.Contains(replacement.Content, modelScreenGitHubToken) {
			t.Fatal("the publication did not carry the matching version and only the managed reference")
		}
		return nil
	})
	req := modelcall.CompletionRequest{
		Messages: []api.Message{stored},
		Debug:    modelcall.RequestDebug{SessionID: "session-1", RootSessionID: "session-1", ProjectID: "project-1"},
	}
	destination := ScreenDestination{ID: "provider"}
	first, err := screen.Screen(ctx, destination, req)
	testutil.FailErr(t, "track opening", err)
	retry, err := screen.Screen(ctx, destination, req)
	testutil.FailErr(t, "retry while the matching stored version remains visible", err)
	if asks != 1 || commits != 1 || !strings.Contains(first.Messages[0].Content, reference) ||
		retry.Messages[0].Content != first.Messages[0].Content || req.Messages[0].Content != stored.Content {
		t.Fatal("retry did not reuse the previously published reference without changing its source")
	}

	newer := stored
	newer.Seq++
	req.Messages = []api.Message{newer}
	out, err := screen.Screen(ctx, destination, req)
	testutil.FailErr(t, "screen a newer opening version", err)
	if asks != 1 || commits != 1 || out.Messages[0].Content != newer.Content {
		t.Fatal("the original approval crossed into a different stored message version")
	}
}
