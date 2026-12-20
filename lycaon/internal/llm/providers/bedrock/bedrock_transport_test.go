package bedrock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
)

type headerTimeoutError struct{}

func (headerTimeoutError) Error() string   { return "net/http: timeout awaiting response headers" }
func (headerTimeoutError) Timeout() bool   { return true }
func (headerTimeoutError) Temporary() bool { return true }

func answered(status int, fault error) error {
	return fmt.Errorf("operation error Bedrock Runtime: Converse: %w", &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
		Err:      fault,
	})
}

func sendFailed(err error) error {
	return fmt.Errorf("operation error Bedrock Runtime: Converse: %w", &smithyhttp.RequestSendError{Err: err})
}

func TestClassifyConverseReadsDeliveryAndTypedFaults(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	cases := map[string]struct {
		ctx  context.Context
		obs  httpclient.RequestObservation
		err  error
		kind providerretry.FaultKind
		code int
	}{
		"never connected": {
			ctx: t.Context(), err: sendFailed(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}),
			kind: providerretry.FaultUnreachable,
		},
		"connected, write never finished": {
			ctx: t.Context(), obs: httpclient.RequestObservation{GotConn: true},
			err:  sendFailed(&net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}),
			kind: providerretry.FaultUnreachable,
		},
		"delivered, no response headers": {
			ctx: t.Context(), obs: httpclient.RequestObservation{GotConn: true, WroteRequest: true},
			err:  sendFailed(headerTimeoutError{}),
			kind: providerretry.FaultSilent,
		},
		"throttled": {
			ctx: t.Context(), err: answered(400, &brtypes.ThrottlingException{Message: strPtr("slow")}),
			kind: providerretry.FaultRateLimited, code: http.StatusTooManyRequests,
		},
		"service unavailable": {
			ctx: t.Context(), err: answered(503, &brtypes.ServiceUnavailableException{Message: strPtr("busy")}),
			kind: providerretry.FaultCapacity, code: http.StatusServiceUnavailable,
		},
		"internal server fault": {
			ctx: t.Context(), err: answered(500, &brtypes.InternalServerException{Message: strPtr("oops")}),
			kind: providerretry.FaultCapacity, code: http.StatusServiceUnavailable,
		},
		"validation": {
			ctx: t.Context(), err: answered(400, &brtypes.ValidationException{Message: strPtr("bad body")}),
			kind: providerretry.FaultStatus, code: http.StatusBadRequest,
		},
		"caller cancellation outranks an answer": {
			ctx: canceled, err: answered(503, &brtypes.ServiceUnavailableException{Message: strPtr("busy")}),
			kind: providerretry.FaultCanceled,
		},
		"caller cancellation outranks delivery": {
			ctx: canceled, obs: httpclient.RequestObservation{GotConn: true, WroteRequest: true},
			err:  context.Canceled,
			kind: providerretry.FaultCanceled,
		},
	}
	for name, tc := range cases {
		fault, sent := classifyConverse(tc.ctx, tc.obs, time.Second, tc.err)
		if !sent || fault.Kind != tc.kind || fault.Status != tc.code {
			t.Fatalf("%s: fault = %s/%d sent=%v want %s/%d sent", name, fault.Kind, fault.Status, sent, tc.kind, tc.code)
		}
	}
	signing := errors.New("operation error Bedrock Runtime: Converse, sign request: bearer token with HTTP request requires HTTPS")
	if fault, sent := classifyConverse(t.Context(), httpclient.RequestObservation{}, 0, signing); sent {
		t.Fatalf("a failure before sending was classified as %s", fault.Kind)
	}
}

// converseServer is a Bedrock Runtime endpoint for the SDK to call. respond
// returns false to hold the request open until the client leaves or the test
// ends.
func converseServer(t *testing.T, respond func(http.ResponseWriter) bool) (srv *httptest.Server, calls *atomic.Int32, stop func()) {
	t.Helper()
	calls = &atomic.Int32{}
	release := make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// The server notices a client disconnect only once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		if respond(w) {
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	var once sync.Once
	stop = func() {
		once.Do(func() {
			close(release)
			srv.Close()
		})
	}
	t.Cleanup(stop)
	return srv, calls, stop
}

func serviceFault(status int, errType string) func(http.ResponseWriter) bool {
	return func(w http.ResponseWriter) bool {
		w.Header().Set("X-Amzn-Errortype", errType)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"message":"fixture"}`)
		return true
	}
}

func stall(http.ResponseWriter) bool { return false }

// transportProvider builds the production SDK client against endpoint, so the
// host transport, header bound, and disabled SDK retryer all run. SigV4
// credentials sign over plain HTTP; a bearer key refuses to.
func transportProvider(t *testing.T, endpoint string, policy providerretry.ProviderHTTPRetry, headerTimeout time.Duration) *Provider {
	p := New("bedrock-1", "us-east-1", "", []modelinfo.Entry{{ID: "model-a"}}).WithHTTPRetry(policy)
	t.Cleanup(p.CloseIdleConnections)
	p.profile.CompleteResponseHeaderTimeout = headerTimeout
	p.loadConfig = func(context.Context, string) (aws.Config, error) {
		return aws.Config{
			Region:       "us-east-1",
			Credentials:  aws.CredentialsProviderFunc(fixtureCredentials),
			BaseEndpoint: aws.String(endpoint),
		}, nil
	}
	return p
}

func fixtureCredentials(context.Context) (aws.Credentials, error) {
	return aws.Credentials{AccessKeyID: "fixture", SecretAccessKey: "fixture"}, nil
}

func TestBedrockEffectiveCatalogReusesTheLiveTransport(t *testing.T) {
	srv, calls, _ := converseServer(t, func(w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"text":"ready"}]}},"stopReason":"end_turn"}`)
		return true
	})
	policy := noRetries()
	policy.Statuses = []int{http.StatusServiceUnavailable}
	const headerTimeout = 2 * time.Second
	original := transportProvider(t, srv.URL, policy, headerTimeout)
	if completion, err := original.Complete(t.Context(), converseRequest); err != nil || completion == nil || completion.Content != "ready" {
		t.Fatalf("original transport completion = %+v, %v", completion, err)
	}
	original.loadConfig = func(context.Context, string) (aws.Config, error) {
		return aws.Config{}, errors.New("catalog replacement attempted to initialize another SDK client")
	}

	projected := original.WithEffectiveModels([]modelinfo.Entry{{ID: "model-b", MaxTokens: 512}})
	if _, ok := projected.ModelEntry("model-a"); ok {
		t.Fatal("projected catalog still offers the original model")
	}
	if model, ok := projected.ModelEntry("model-b"); !ok || model.MaxTokens != 512 || projected.ID() != original.ID() {
		t.Fatalf("projected model = %+v (%v), provider = %s", model, ok, projected.ID())
	}
	if projected.Profile().CompleteResponseHeaderTimeout != headerTimeout {
		t.Fatal("catalog replacement discarded the configured response header timeout")
	}
	if completion, err := projected.Complete(t.Context(), modelcall.CompletionRequest{}); err != nil || completion == nil || completion.Content != "ready" || calls.Load() != 2 {
		t.Fatalf("projected completion = %+v, %v, %d requests", completion, err, calls.Load())
	}
	projected.httpRetry.Statuses[0] = http.StatusTooManyRequests
	if !original.httpRetry.AllowsStatus(http.StatusServiceUnavailable) {
		t.Fatal("changing the projected retry configuration changed the original provider")
	}
}

func TestBedrockPreSendFailureIsNotATransportFault(t *testing.T) {
	srv, calls, _ := converseServer(t, stall)
	p := transportProvider(t, srv.URL, noRetries(), time.Minute)
	p.apiKey = "fixture-token" // bearer signing refuses plain HTTP before sending

	_, err := p.Complete(t.Context(), converseRequest)
	if err == nil {
		t.Fatal("unsigned request succeeded")
	}
	if _, ok := failure.AsProviderUnreachable(err); ok {
		t.Fatalf("a signing failure was reported as an unreachable endpoint: %v", err)
	}
	if _, ok := failure.AsProviderSilent(err); ok {
		t.Fatalf("a signing failure was reported as a silent endpoint: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("server calls = %d want 0", calls.Load())
	}
}

func noRetries() providerretry.ProviderHTTPRetry {
	return providerretry.ProviderHTTPRetry{Transport: &providerretry.ProviderTransportRetry{}}
}

var converseRequest = modelcall.CompletionRequest{Model: "model-a"}

func TestBedrockUnreachableEndpointIsATypedFault(t *testing.T) {
	srv, _, stop := converseServer(t, stall)
	endpoint := srv.URL
	stop()

	_, err := transportProvider(t, endpoint, noRetries(), time.Minute).Complete(t.Context(), converseRequest)
	unreachable, ok := failure.AsProviderUnreachable(err)
	if !ok {
		t.Fatalf("err = %v want ProviderUnreachableError", err)
	}
	if unreachable.ProviderID != "bedrock-1" || unreachable.Model != "model-a" || unreachable.Attempts != 1 {
		t.Fatalf("unreachable = %+v", unreachable)
	}
}

func TestBedrockSilentEndpointIsATypedFault(t *testing.T) {
	srv, calls, _ := converseServer(t, stall)

	_, err := transportProvider(t, srv.URL, noRetries(), 100*time.Millisecond).Complete(t.Context(), converseRequest)
	silent, ok := failure.AsProviderSilent(err)
	if !ok {
		t.Fatalf("err = %v want ProviderSilentError", err)
	}
	if silent.Attempts != 1 || calls.Load() != 1 {
		t.Fatalf("silent = %+v after %d server calls; want one attempt, one request", silent, calls.Load())
	}
}

func TestBedrockSilentEndpointTerminatesWithoutAutomaticReplay(t *testing.T) {
	srv, calls, _ := converseServer(t, stall)
	policy := providerretry.ProviderHTTPRetry{Transport: &providerretry.ProviderTransportRetry{MaxRetries: 1, BackoffMs: []int{1}}}

	_, err := transportProvider(t, srv.URL, policy, 100*time.Millisecond).Complete(t.Context(), converseRequest)
	silent, ok := failure.AsProviderSilent(err)
	if !ok || silent.Attempts != 1 || silent.Writes != 1 || !silent.Uncertain() || calls.Load() != 1 {
		t.Fatalf("err = %v, %d server calls; want terminal uncertain silent fault after 1 attempt", err, calls.Load())
	}
}

func TestBedrockCallerDeadlineOutranksTransportFaults(t *testing.T) {
	srv, _, _ := converseServer(t, stall)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	_, err := transportProvider(t, srv.URL, noRetries(), time.Minute).Complete(ctx, converseRequest)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v want the caller's deadline", err)
	}
	if _, ok := failure.AsProviderSilent(err); ok {
		t.Fatal("a caller deadline was reported as a silent endpoint")
	}
	if _, ok := failure.AsProviderUnreachable(err); ok {
		t.Fatal("a caller deadline was reported as an unreachable endpoint")
	}
}

func TestBedrockExhaustedUnavailableIsOverloadedWithoutSDKRetries(t *testing.T) {
	srv, calls, _ := converseServer(t, serviceFault(http.StatusServiceUnavailable, "ServiceUnavailableException"))

	_, err := transportProvider(t, srv.URL, noRetries(), time.Minute).Complete(t.Context(), converseRequest)
	overloaded, ok := failure.AsProviderOverloaded(err)
	if !ok {
		t.Fatalf("err = %v want ProviderOverloadedError", err)
	}
	if overloaded.Status != http.StatusServiceUnavailable || calls.Load() != 1 {
		t.Fatalf("overloaded = %+v after %d server calls; the SDK must not retry on its own", overloaded, calls.Load())
	}
}

func TestBedrockValidationIsARejectionNotATransportFault(t *testing.T) {
	srv, calls, _ := converseServer(t, serviceFault(http.StatusBadRequest, "ValidationException"))
	policy := providerretry.ProviderHTTPRetry{Transport: &providerretry.ProviderTransportRetry{MaxRetries: 3, BackoffMs: []int{1}}}

	_, err := transportProvider(t, srv.URL, policy, time.Minute).Complete(t.Context(), converseRequest)
	rejected, ok := providerretry.AsProviderRequestRejected(err)
	if !ok || rejected.Status != http.StatusBadRequest {
		t.Fatalf("err = %v want a 400 request rejection", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("server calls = %d; an answered rejection must not take the transport schedule", calls.Load())
	}
}

func TestBedrockInterruptedConverseResponseIsTypedFault(t *testing.T) {
	outboundBefore := descriptors.Process().Snapshot().ByClass[descriptors.Outbound]
	srv, calls, stop := converseServer(t, func(w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"partial`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetLinger(0)
				}
				_ = conn.Close()
			}
		}
		return true
	})
	policy := providerretry.ProviderHTTPRetry{Transport: &providerretry.ProviderTransportRetry{MaxRetries: 3, BackoffMs: []int{1}}}
	p := transportProvider(t, srv.URL, policy, time.Minute)

	_, err := p.Complete(t.Context(), converseRequest)
	interrupted, ok := failure.AsProviderResponseInterrupted(err)
	if !ok || interrupted.ProviderID != "bedrock-1" || interrupted.Model != "model-a" {
		t.Fatalf("err = %v, want ProviderResponseInterruptedError", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("server calls = %d; driver must leave replay to responseRetryProvider", calls.Load())
	}

	ch, streamErr := p.Stream(t.Context(), converseRequest)
	if streamErr != nil {
		t.Fatalf("open stream: %v", streamErr)
	}
	_, _, streamCollectErr := modelcall.CollectStream(ch)
	if _, ok := failure.AsProviderResponseInterrupted(streamCollectErr); !ok {
		t.Fatalf("stream err = %v, want ProviderResponseInterruptedError", streamCollectErr)
	}

	if !bedrockInterruptedResponse(&smithy.DeserializationError{Err: io.ErrUnexpectedEOF}) {
		t.Fatal("deserialization error without status should be classified as interrupted")
	}
	if bedrockInterruptedResponse(&brtypes.ThrottlingException{}) {
		t.Fatal("throttling exception must not be classified as interrupted")
	}

	// A response read can report its error before the HTTP read loop closes the socket.
	p.CloseIdleConnections()
	stop()
	testutil.WaitFor(t, "the interrupted Bedrock connections release their descriptor leases", func() bool {
		return descriptors.Process().Snapshot().ByClass[descriptors.Outbound] == outboundBefore
	})
}

func TestBedrockNearExpiryNonAdaptive429UsesSharedWaitAndPreservesRetryAfter(t *testing.T) {
	var hit atomic.Int32
	srv, calls, _ := converseServer(t, func(w http.ResponseWriter) bool {
		if hit.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"overloaded"}`))
			return true
		}
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"throttled"}`))
		return true
	})

	policy := providerretry.ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   60000,
		BackoffMs:   []int{10, 20},
		Statuses:    []int{http.StatusTooManyRequests},
		WaitHeaders: []string{"Retry-After"},
		Capacity: &providerretry.ProviderCapacityMapping{
			Statuses:    []int{http.StatusServiceUnavailable},
			WaitHeaders: []string{"Retry-After"},
		},
	}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{
		WindowMs:         120,
		InitialBackoffMs: 10,
		MaxBackoffMs:     20,
	}).BindClockAndSleep(nil, nil, func(time.Duration) time.Duration { return 0 })

	p := transportProvider(t, srv.URL, policy, time.Minute)
	started := time.Now()
	_, err := p.Complete(t.Context(), converseRequest)
	elapsed := time.Since(started)

	rateErr, ok := failure.AsProviderRateLimited(err)
	if !ok {
		t.Fatalf("err = %v, want ProviderRateLimitedError", err)
	}
	if rateErr.RetryAfter != 90*time.Second {
		t.Fatalf("RetryAfter = %v, want 90s from Bedrock HTTP response header", rateErr.RetryAfter)
	}
	if calls.Load() != 2 {
		t.Fatalf("server calls = %d, want 2 (503 + 429; must not send past capacity window)", calls.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("elapsed = %v; must terminate promptly without sleeping 90s", elapsed)
	}
}

func TestBedrockCapacity503ThenExhausted429Uses429RetryAfter(t *testing.T) {
	var hit atomic.Int32
	srv, calls, _ := converseServer(t, func(w http.ResponseWriter) bool {
		if hit.Add(1) == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"overloaded"}`))
			return true
		}
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"throttled"}`))
		return true
	})

	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	policy := providerretry.ProviderHTTPRetry{
		MaxRetries:  0,
		MaxWaitMs:   60000,
		Statuses:    []int{http.StatusTooManyRequests},
		WaitHeaders: []string{"Retry-After"},
		Capacity: &providerretry.ProviderCapacityMapping{
			Statuses:    []int{http.StatusServiceUnavailable},
			WaitHeaders: []string{"Retry-After"},
		},
	}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{
		WindowMs:         300000,
		InitialBackoffMs: 2000,
		MaxBackoffMs:     60000,
	}).BindClockAndSleep(
		func() time.Time { return now },
		func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		},
		func(time.Duration) time.Duration { return 0 },
	)

	p := transportProvider(t, srv.URL, policy, time.Minute)
	ctx := providerretry.WithDeliveryBudget(
		t.Context(),
		providerretry.WithBudgetClock(func() time.Time { return now }),
		providerretry.WithCapacityWindow(300*time.Second),
	)
	_, err := p.Complete(ctx, converseRequest)

	rateErr, ok := failure.AsProviderRateLimited(err)
	if !ok {
		t.Fatalf("err = %v, want ProviderRateLimitedError", err)
	}
	if rateErr.RetryAfter != 5*time.Second {
		t.Fatalf("RetryAfter = %v, want 5s from terminal 429 (not stale 30s from prior 503)", rateErr.RetryAfter)
	}
	if calls.Load() != 2 {
		t.Fatalf("server calls = %d, want 2", calls.Load())
	}
}

func TestBedrockCompleteDeliveryUncertaintyAccounting(t *testing.T) {
	t.Run("definite rejection clears unanswered write", func(t *testing.T) {
		srv, _, _ := converseServer(t, func(w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"bad request"}`))
			return true
		})
		p := transportProvider(t, srv.URL, providerretry.ProviderHTTPRetry{}, time.Minute)
		ctx := providerretry.WithDeliveryBudget(t.Context())
		_, err := p.Complete(ctx, converseRequest)
		if err == nil {
			t.Fatal("expected error")
		}
		if providerretry.RequestDeliveryBudget(ctx, nil).HasUnansweredWrite() {
			t.Fatal("definite 400 rejection must not mark delivery uncertain")
		}
	})

	t.Run("post-write cancellation marks unanswered write", func(t *testing.T) {
		written := make(chan struct{})
		release := make(chan struct{})
		srv, _, _ := converseServer(t, func(w http.ResponseWriter) bool {
			close(written)
			<-release
			return true
		})
		defer close(release)

		p := transportProvider(t, srv.URL, providerretry.ProviderHTTPRetry{}, time.Minute)
		ctx, cancel := context.WithCancel(providerretry.WithDeliveryBudget(t.Context()))
		done := make(chan error, 1)
		go func() {
			_, err := p.Complete(ctx, converseRequest)
			done <- err
		}()
		<-written
		cancel()
		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !providerretry.RequestDeliveryBudget(ctx, nil).HasUnansweredWrite() {
			t.Fatal("post-write cancellation before response headers must mark unanswered write")
		}
	})

	t.Run("successful response clears unanswered write", func(t *testing.T) {
		srv, _, _ := converseServer(t, func(w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn"}`))
			return true
		})
		p := transportProvider(t, srv.URL, providerretry.ProviderHTTPRetry{}, time.Minute)
		ctx := providerretry.WithDeliveryBudget(t.Context())
		comp, err := p.Complete(ctx, converseRequest)
		if err != nil || comp == nil {
			t.Fatalf("Complete failed: comp=%v err=%v", comp, err)
		}
		if providerretry.RequestDeliveryBudget(ctx, nil).HasUnansweredWrite() {
			t.Fatal("successful response must not mark unanswered write")
		}
	})
}

func TestBedrockPreSendExpiredBudgetReturnsTypedOverloadedError(t *testing.T) {
	srv, calls, _ := converseServer(t, func(w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusOK)
		return true
	})

	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	policy := providerretry.ProviderHTTPRetry{
		Capacity: &providerretry.ProviderCapacityMapping{
			Statuses: []int{http.StatusServiceUnavailable},
		},
	}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{
		WindowMs:         1000,
		InitialBackoffMs: 100,
		MaxBackoffMs:     500,
	}).BindClockAndSleep(func() time.Time { return now }, nil, nil)

	// Anchor budget in the past so the capacity window is already expired before the first send.
	ctx := providerretry.WithDeliveryBudget(
		t.Context(),
		providerretry.WithBudgetClock(func() time.Time { return now }),
		providerretry.WithCapacityWindow(time.Second),
	)
	providerretry.RequestDeliveryBudget(ctx, nil).Anchor(now.Add(-2 * time.Second))

	p := transportProvider(t, srv.URL, policy, time.Minute)
	_, err := p.Complete(ctx, converseRequest)

	overloaded, ok := failure.AsProviderOverloaded(err)
	if !ok {
		t.Fatalf("err = %v, want ProviderOverloadedError", err)
	}
	if overloaded.Status != http.StatusServiceUnavailable || overloaded.Attempts != 0 || overloaded.Detail != providerretry.ErrCapacityWindowExpired.Error() {
		t.Fatalf("overloaded = %+v, want status=503 attempts=0 detail=%q", overloaded, providerretry.ErrCapacityWindowExpired.Error())
	}
	if calls.Load() != 0 {
		t.Fatalf("server calls = %d, want 0 (must not send after pre-send capacity expiry)", calls.Load())
	}
}
