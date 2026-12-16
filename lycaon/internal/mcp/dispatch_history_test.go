package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/sony/gobreaker"
)

func TestOpenBreakerKeepsRedactedCallUndispatched(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	runtime := generationFixtureRegistry(t)
	breaker := runtime.Calls.breakerFor("tracker")
	for range runtime.Calls.breakerTh {
		_, _ = breaker.Execute(func() (any, error) { return nil, errors.New("transport unavailable") })
	}
	if breaker.State() != gobreaker.StateOpen {
		t.Fatal("fixture breaker must be open")
	}
	fixture := testsecret.New(t, "project", "chat", "chat")
	fixture.Access.ToolName = "mcp_tracker_search_issues"
	fixture.Access.ToolCallID = "history"
	meta := fixture.Put(t, "test", "fixture-value", secretcap.ScopeChat, secretcap.OriginGenerated)
	resolution := fixture.Resolve(t, map[string]any{"term": meta.Reference})
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	matcher.SetFingerprinter(fixture.Fingerprinter)
	runtime.Calls.SetSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	ctx := secretcap.WithResolution(t.Context(), resolution)
	_, err = runtime.Calls.CallTool(ctx, CallScope{}, "tracker", "search_issues", resolution.Arguments)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.McpTransportUnavailable {
		t.Fatalf("expected unavailable transport, got %v", err)
	}
	resolution.Finish(ctx)
	history, err := fixture.Service.Uses(ctx, fixture.Access.ProjectID, meta.Reference, 0)
	testutil.FailErr(t, "read history", err)
	if len(history.Items) != 1 || history.Items[0].Delivery != secretcap.DeliveryNotDispatched {
		t.Fatal("a call rejected by the breaker must remain undispatched")
	}
}
