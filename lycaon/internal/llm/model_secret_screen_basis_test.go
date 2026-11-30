package llm

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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
	if !screen.FreshBasis(t.Context(), destination, "policy", req, basis) {
		t.Fatal("unchanged request should remain fresh")
	}
	req.ThinkingOverrideStyle = modelinfo.ThinkStyleBudgetTokens
	if screen.FreshBasis(t.Context(), destination, "policy", req, basis) {
		t.Fatal("a different thinking override style must require screening again")
	}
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
				if screen.FreshBasis(t.Context(), destination, "policy", tc.req, valid) {
					t.Fatal("an encoding failure must invalidate a previously screened basis")
				}
				_, invalid, err := screen.ScreenWithBasis(t.Context(), destination, "policy", tc.req)
				testutil.FailErr(t, "screen unencodable request", err)
				if invalid.valid || screen.FreshBasis(t.Context(), destination, "policy", tc.req, invalid) {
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

	ctx := withCallAdmission(t.Context(), &callAdmission{plane: plane, capacityKey: inner.id, singleFlight: true, foreground: true})
	req := modelcall.CompletionRequest{
		ResponseFormat: modelcall.JSONSchemaFormat("fixture", json.RawMessage(`{`)),
	}
	done := make(chan error, 1)
	go func() {
		_, err := provider.Complete(ctx, req)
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
