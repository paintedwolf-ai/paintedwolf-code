// Package providerhttp supplies classified HTTP clients and bounded provider response
// decoding for discovery and completion transports.
package providerhttp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/httpclient"
)

// InteractiveResponseHeaderTimeout is the default wait for final response
// headers after an interactive streaming request write completes.
const InteractiveResponseHeaderTimeout = 5 * time.Minute

// ErrResponseHeaderTimeout reports that a written request did not receive
// final response headers before its resolved header wait expired.
var ErrResponseHeaderTimeout = errors.New("provider response header timeout")

type responseHeaderTimeoutKey struct{}

// RoundTripWaitHooks observe the transport-level request-write and final
// response-header boundaries for one HTTP attempt.
type RoundTripWaitHooks struct {
	OnWroteRequest func()
	OnFinalHeaders func()
}

type roundTripWaitHooksKey struct{}

// WithRoundTripWaitHooks attaches transport-level wait hooks to ctx.
func WithRoundTripWaitHooks(ctx context.Context, onWroteRequest, onFinalHeaders func()) context.Context {
	if onWroteRequest == nil && onFinalHeaders == nil {
		return ctx
	}
	return context.WithValue(ctx, roundTripWaitHooksKey{}, RoundTripWaitHooks{
		OnWroteRequest: onWroteRequest,
		OnFinalHeaders: onFinalHeaders,
	})
}

func roundTripWaitHooksFromContext(ctx context.Context) (RoundTripWaitHooks, bool) {
	if ctx == nil {
		return RoundTripWaitHooks{}, false
	}
	h, ok := ctx.Value(roundTripWaitHooksKey{}).(RoundTripWaitHooks)
	return h, ok && (h.OnWroteRequest != nil || h.OnFinalHeaders != nil)
}

type roundTripPhaseGate struct {
	mu    sync.Mutex
	done  bool
	hooks RoundTripWaitHooks
}

func (g *roundTripPhaseGate) notifyWrote() {
	if g == nil || g.hooks.OnWroteRequest == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return
	}
	g.hooks.OnWroteRequest()
}

func (g *roundTripPhaseGate) notifyFinalHeaders() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return
	}
	g.done = true
	if g.hooks.OnFinalHeaders != nil {
		g.hooks.OnFinalHeaders()
	}
}

func (g *roundTripPhaseGate) closeWithoutHeaders() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.done = true
	g.mu.Unlock()
}

// WithResponseHeaderTimeout attaches a caller-resolved response-header wait
// bound to ctx for streaming LLM transports. Existing positive overrides are
// preserved unless replaced explicitly via SetResponseHeaderTimeout.
func WithResponseHeaderTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	if _, ok := ResponseHeaderTimeoutFromContext(ctx); ok {
		return ctx
	}
	return context.WithValue(ctx, responseHeaderTimeoutKey{}, d)
}

// SetResponseHeaderTimeout unconditionally sets a per-request header timeout on ctx.
func SetResponseHeaderTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, responseHeaderTimeoutKey{}, d)
}

// ResponseHeaderTimeoutFromContext returns any caller-resolved streaming header timeout.
func ResponseHeaderTimeoutFromContext(ctx context.Context) (time.Duration, bool) {
	if ctx == nil {
		return 0, false
	}
	d, ok := ctx.Value(responseHeaderTimeoutKey{}).(time.Duration)
	return d, ok && d > 0
}

func RequestClient() *http.Client {
	return ownTransport(httpclient.Streaming(egressclass.LLMProviderRequest), true)
}

func DiscoveryClient(timeout time.Duration) *http.Client {
	return ownTransport(httpclient.Bounded(egressclass.ProviderModelDiscovery, timeout), false)
}

// NewStreamingClient bounds connection setup and response headers without
// limiting post-header body duration. Per-request caller header timeouts from
// ctx are honored safely without mutating the shared transport pool.
func NewStreamingClient(headerTimeout time.Duration) *http.Client {
	return ownTransport(httpclient.StreamingWithHeaderTimeout(egressclass.LLMProviderRequest, headerTimeout), true)
}

// NewCompleteClient bounds connection setup and non-streaming completion
// headers without allowing streaming header overrides to alter non-streaming semantics.
func NewCompleteClient(headerTimeout time.Duration) *http.Client {
	return ownTransport(httpclient.StreamingWithHeaderTimeout(egressclass.LLMProviderRequest, headerTimeout), false)
}

// Transport owns the connection pool of one provider client and enforces
// per-request response-header waits without mutating the shared *http.Transport.
type Transport struct {
	*http.Transport
	defaultHeaderTimeout    time.Duration
	allowContextHeaderBound bool
	afterFunc               func(time.Duration, func()) func() bool
	retired                 atomic.Bool
}

// DefaultHeaderTimeout returns the transport's default response-header timeout.
func (t *Transport) DefaultHeaderTimeout() time.Duration {
	if t == nil {
		return 0
	}
	return t.defaultHeaderTimeout
}

func ownTransport(client *http.Client, allowContextHeaderBound bool) *http.Client {
	base := client.Transport.(*http.Transport)
	defaultHeader := base.ResponseHeaderTimeout
	if allowContextHeaderBound {
		// Per-request header timers enforce the resolved bound safely across
		// concurrent short and long callers without mutating base.
		base.ResponseHeaderTimeout = 0
	}
	client.Transport = &Transport{
		Transport:               base,
		defaultHeaderTimeout:    defaultHeader,
		allowContextHeaderBound: allowContextHeaderBound,
	}
	return client
}

// Retire lets outstanding responses finish and drains the pool they return to.
func Retire(client *http.Client) {
	if client == nil {
		return
	}
	if pool, ok := client.Transport.(*Transport); ok {
		pool.retired.Store(true)
	}
	client.CloseIdleConnections()
}

func (t *Transport) resolveHeaderTimeout(ctx context.Context) time.Duration {
	if t.allowContextHeaderBound {
		if override, ok := ResponseHeaderTimeoutFromContext(ctx); ok {
			return override
		}
	}
	return t.defaultHeaderTimeout
}

func (t *Transport) startTimer(d time.Duration, fn func()) func() bool {
	if t.afterFunc != nil {
		return t.afterFunc(d, fn)
	}
	timer := time.AfterFunc(d, fn)
	return timer.Stop
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	var gate *roundTripPhaseGate
	if hooks, ok := roundTripWaitHooksFromContext(req.Context()); ok {
		gate = &roundTripPhaseGate{hooks: hooks}
	}

	if !t.allowContextHeaderBound || t.resolveHeaderTimeout(req.Context()) <= 0 {
		rtReq := req
		if gate != nil {
			traced := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
				WroteRequest: func(info httptrace.WroteRequestInfo) {
					if info.Err == nil {
						gate.notifyWrote()
					}
				},
			})
			rtReq = req.WithContext(traced)
		}
		resp, err := t.Transport.RoundTrip(rtReq)
		if err != nil {
			gate.closeWithoutHeaders()
			t.drainRetired()
			return nil, err
		}
		gate.notifyFinalHeaders()
		resp.Body = &providerBody{ReadCloser: resp.Body, pool: t}
		return resp, nil
	}

	headerTimeout := t.resolveHeaderTimeout(req.Context())
	parentCtx := req.Context()
	headerCtx, cancelHeader := context.WithCancelCause(parentCtx)

	const (
		headerWaitPending        int32 = 0
		headerWaitHeadersArrived int32 = 1
		headerWaitTimedOut       int32 = 2
	)
	var waitState atomic.Int32
	var timerMu sync.Mutex
	var stopTimer func() bool

	stopHeaderTimer := func() {
		timerMu.Lock()
		stop := stopTimer
		stopTimer = nil
		timerMu.Unlock()
		if stop != nil {
			stop()
		}
	}

	tracedCtx := httptrace.WithClientTrace(headerCtx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err != nil || waitState.Load() != headerWaitPending {
				return
			}
			timerMu.Lock()
			if waitState.Load() != headerWaitPending {
				timerMu.Unlock()
				return
			}
			if stopTimer != nil {
				stopTimer()
			}
			stopTimer = t.startTimer(headerTimeout, func() {
				if waitState.CompareAndSwap(headerWaitPending, headerWaitTimedOut) {
					gate.closeWithoutHeaders()
					cancelHeader(ErrResponseHeaderTimeout)
				}
			})
			timerMu.Unlock()
			gate.notifyWrote()
		},
	})

	resp, err := t.Transport.RoundTrip(req.WithContext(tracedCtx))
	if err != nil {
		// Transition out of pending if not already timed out, then stop timer.
		waitState.CompareAndSwap(headerWaitPending, headerWaitHeadersArrived)
		gate.closeWithoutHeaders()
		stopHeaderTimer()
		headerExpired := parentCtx.Err() == nil && (waitState.Load() == headerWaitTimedOut || errors.Is(context.Cause(headerCtx), ErrResponseHeaderTimeout))
		cancelHeader(nil)
		t.drainRetired()
		if headerExpired {
			return nil, ErrResponseHeaderTimeout
		}
		return nil, err
	}
	if !waitState.CompareAndSwap(headerWaitPending, headerWaitHeadersArrived) {
		// Timeout already won the race while RoundTrip was returning late headers.
		gate.closeWithoutHeaders()
		stopHeaderTimer()
		_ = resp.Body.Close()
		cancelHeader(nil)
		t.drainRetired()
		return nil, ErrResponseHeaderTimeout
	}
	stopHeaderTimer()
	gate.notifyFinalHeaders()
	resp.Body = &providerBody{
		ReadCloser: resp.Body,
		pool:       t,
		onClose:    func() { cancelHeader(nil) },
	}
	return resp, nil
}

func (t *Transport) drainRetired() {
	if t.retired.Load() {
		t.CloseIdleConnections()
	}
}

type providerBody struct {
	io.ReadCloser
	pool    *Transport
	onClose func()
	once    sync.Once
}

func (body *providerBody) Close() error {
	err := body.ReadCloser.Close()
	body.once.Do(func() {
		if body.onClose != nil {
			body.onClose()
		}
	})
	// A multiplexed socket active at retirement becomes idle after the last body.
	body.pool.drainRetired()
	return err
}
