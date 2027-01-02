package webresearch

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestEgressGateRetainsAttribution(t *testing.T) {
	t.Parallel()
	ctx := egressgate.WithAttribution(context.Background(), confine.EgressCommand{SessionID: "s"})
	state := egressgate.From(ctx)
	if state == nil || state.Command.SessionID != "s" || len(state.Command.DeclaredHosts) != 0 {
		t.Fatalf("state=%+v", state)
	}
}

func TestDoProviderHTTPHostAskSurvivesShortTimeout(t *testing.T) {
	srv := withProviderHTTP(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`ok`))
	})
	t.Cleanup(srv.Close)

	release := make(chan struct{})
	resolverEntered := make(chan struct{}, 1)
	var enteredOnce sync.Once
	confine.SetEgressResolver(func(ctx context.Context, _ confine.EgressCommand, ep egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
		if _, hasDeadline := ctx.Deadline(); hasDeadline {
			t.Error("host ask inherited the provider I/O deadline")
		}
		enteredOnce.Do(func() { resolverEntered <- struct{}{} })
		select {
		case <-release:
			return true
		case <-ctx.Done():
			t.Errorf("host ask canceled before Allow: %v", ctx.Err())
			return false
		}
	})
	t.Cleanup(func() { confine.SetEgressResolver(nil) })
	confine.SetEgressRuleEvaluator(func(context.Context, confine.EgressCommand, string) confine.EgressRuleResult {
		return confine.EgressRuleResult{Effect: confine.EgressRuleAsk, Pattern: "provider.test"}
	})
	t.Cleanup(func() { confine.SetEgressRuleEvaluator(nil) })
	confine.SetEgressPosture(confine.PostureAsk)
	t.Cleanup(func() { confine.SetEgressPosture(confine.PostureObserve) })

	stop, stopCancel := context.WithCancel(context.Background())
	t.Cleanup(stopCancel)
	ctx := hitl.WithStopContext(context.Background(), stop)
	ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{SessionID: "sess-ask-timeout"})

	u, err := url.Parse(srv.URL)
	testutil.FailErr(t, "url.Parse failed", err)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	testutil.FailErr(t, "http.NewRequestWithContext failed", err)

	errCh := make(chan error, 1)
	var body []byte
	var status int
	go func() {
		var e error
		body, status, e = doProviderHTTP(ctx, req, 1, false, srv.exchange) // 1s I/O budget — ask must not consume it
		errCh <- e
	}()

	testutil.Receive(t, "host ask resolver entry", resolverEntered)
	close(release)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("after Allow, dial must succeed: %v", err)
		}
	case <-t.Context().Done():
		t.Fatal("doProviderHTTP hung after Allow")
	}
	if status != 200 || string(body) != "ok" {
		t.Fatalf("status=%d body=%q host=%s", status, body, u.Hostname())
	}
}

func TestRunProviderTasksSkipsEarlyCancelDuringHostAsk(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{SessionID: "sess-fanout"})

	var canceled atomic.Bool
	tasks := []fanTask{
		{run: func() providerOutcome {
			entered <- struct{}{}
			select {
			case <-release:
				return providerOutcome{hits: []WebHit{{URL: "https://example.com/a"}}}
			case <-ctx.Done():
				canceled.Store(true)
				return providerOutcome{reason: "timeout", detail: "canceled"}
			}
		}},
		{run: func() providerOutcome {
			entered <- struct{}{}
			select {
			case <-release:
				return providerOutcome{hits: []WebHit{{URL: "https://example.com/b"}}}
			case <-ctx.Done():
				canceled.Store(true)
				return providerOutcome{reason: "timeout", detail: "canceled"}
			}
		}},
	}

	done := make(chan []providerOutcome, 1)
	go func() {
		done <- runProviderTasks(ctx, cancel, tasks, 10)
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	testutil.Receive(t, "first provider task entered", entered)
	testutil.Receive(t, "second provider task entered", entered)
	if fanOutZeroHitExpired(ctx, time.Hour) {
		t.Fatal("host-ask attribution must disable the zero-hit cancellation cap")
	}
	if canceled.Load() {
		t.Fatal("fan-out canceled providers while host-ask attribution was active")
	}
	close(release)
	outs := testutil.Receive(t, "runProviderTasks completed", done)
	if len(outs) != 2 || len(outs[0].hits) != 1 || len(outs[1].hits) != 1 {
		t.Fatalf("outcomes = %+v, want 2 outcomes with 1 hit each", outs)
	}
	if canceled.Load() {
		t.Fatal("fan-out canceled providers before release")
	}
}

func TestEgressGateSkipsWithoutAttribution(t *testing.T) {
	asks := 0
	release := confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		asks++
		return false
	})
	defer func() {
		if err := release(t.Context()); err != nil {
			t.Errorf("release egress resolver: %v", err)
		}
	}()
	confine.SetEgressPosture(confine.PostureAsk)
	defer confine.SetEgressPosture(confine.PostureObserve)

	if err := egressgate.AwaitHost(context.Background(), "api.example.test"); err != nil {
		t.Fatalf("no attribution must skip ask: %v", err)
	}
	if asks != 0 {
		t.Fatalf("expected 0 asks, got %d", asks)
	}
}

func TestEgressGateRaisesUnderAttribution(t *testing.T) {
	var asked atomic.Int32
	release := confine.SetEgressResolver(func(_ context.Context, cmd confine.EgressCommand, ep egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
		asked.Add(1)
		if cmd.SessionID != "sess-1" || ep.Host != "api.example.test" {
			t.Fatalf("unexpected ask cmd=%+v host=%s", cmd, ep.Host)
		}
		return true
	})
	defer func() {
		if err := release(t.Context()); err != nil {
			t.Errorf("release egress resolver: %v", err)
		}
	}()
	confine.SetEgressPosture(confine.PostureAsk)
	defer confine.SetEgressPosture(confine.PostureObserve)

	ctx := egressgate.WithAttribution(context.Background(), confine.EgressCommand{
		SessionID:  "sess-1",
		ToolCallID: "tc-1",
	})
	if err := egressgate.AwaitHost(ctx, "api.example.test"); err != nil {
		t.Fatalf("approve must allow dial: %v", err)
	}
	if asked.Load() != 1 {
		t.Fatalf("expected 1 ask, got %d", asked.Load())
	}
	// Cached — second dial to same host must not re-prompt.
	if err := egressgate.AwaitHost(ctx, "api.example.test"); err != nil {
		t.Fatalf("cached allow: %v", err)
	}
	if asked.Load() != 1 {
		t.Fatalf("cached host must not re-ask, got %d", asked.Load())
	}
}

func TestEgressGateDenialRecordsAndRejects(t *testing.T) {
	release := confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		return false
	})
	defer func() {
		if err := release(t.Context()); err != nil {
			t.Errorf("release egress resolver: %v", err)
		}
	}()
	confine.SetEgressPosture(confine.PostureAsk)
	defer confine.SetEgressPosture(confine.PostureObserve)

	ctx := egressgate.WithAttribution(context.Background(), confine.EgressCommand{SessionID: "sess-deny"})
	err := egressgate.AwaitHost(ctx, "blocked.example.test")
	var denied *egressgate.HostDeniedError
	if !errors.As(err, &denied) || denied.Host != "blocked.example.test" {
		t.Fatalf("want HostDeniedError, got %v", err)
	}
	host, ok := egressgate.Denied(ctx)
	if !ok || host != "blocked.example.test" {
		t.Fatalf("denied host = %q %v", host, ok)
	}
	rej := hostDeniedReject(host)
	if rej.Code != policycode.WebSearchHostDenied {
		t.Fatalf("code = %s", rej.Code)
	}
}

func TestMapFetchToolErrHostDenied(t *testing.T) {
	err := mapFetchToolErr(&egressgate.HostDeniedError{Host: "docs.example.test"})
	rej := &toolrejection.ToolReject{}
	ok := errors.As(err, &rej)
	if !ok || rej.Code != policycode.WebSearchHostDenied {
		t.Fatalf("want WEB_SEARCH_HOST_DENIED, got %T %v", err, err)
	}
}
