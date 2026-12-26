package providerhttp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestStreamingHeaderWaitDelayedHeadersSucceedOnSingleWrite(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(90 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-after-delayed-headers"))
	}))
	defer srv.Close()

	// Base default is short (30ms), while caller resolves a longer 300ms header wait.
	client := NewStreamingClient(30 * time.Millisecond)
	defer Retire(client)
	ctx := WithResponseHeaderTimeout(t.Context(), 300*time.Millisecond)
	resp, err := providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID: "fixture",
		Model:      "opaque-model",
		Policy: providerretry.ProviderHTTPRetry{
			Statuses: []int{429},
			Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{503}},
		},
		Send: func(sendCtx context.Context) (*http.Response, error) {
			req, err := http.NewRequestWithContext(sendCtx, http.MethodPost, srv.URL, strings.NewReader(`{"hello":"world"}`))
			if err != nil {
				return nil, err
			}
			return client.Do(req)
		},
	})
	if err != nil {
		t.Fatalf("delayed headers within caller bound failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok-after-delayed-headers" {
		t.Fatalf("body = %q", string(body))
	}
	if writes.Load() != 1 {
		t.Fatalf("writes = %d, want 1", writes.Load())
	}
}

func TestStreamingHeaderExpiryTerminatesWithUncertainDeliveryAndZeroReplay(t *testing.T) {
	var writes atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	client := NewStreamingClient(time.Minute)
	defer Retire(client)
	ctx := WithResponseHeaderTimeout(t.Context(), 60*time.Millisecond)
	resp, err := providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID: "fixture",
		Model:      "opaque-model",
		Policy: providerretry.ProviderHTTPRetry{
			Statuses: []int{429},
			Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{503}},
			// Even with transport retries enabled, written-but-unanswered silence must NOT replay.
			Transport: &providerretry.ProviderTransportRetry{
				MaxRetries: 2,
				MaxWaitMs:  50,
				BackoffMs:  []int{1, 1},
			},
		},
		Send: func(sendCtx context.Context) (*http.Response, error) {
			req, err := http.NewRequestWithContext(sendCtx, http.MethodPost, srv.URL, strings.NewReader(`{"hello":"world"}`))
			if err != nil {
				return nil, err
			}
			return client.Do(req)
		},
	})
	if resp != nil {
		_ = resp.Body.Close()
	}
	silent, ok := failure.AsProviderSilent(err)
	if !ok {
		t.Fatalf("err = %v, want ProviderSilentError", err)
	}
	if !silent.Uncertain() || !silent.UncertainDelivery {
		t.Fatalf("silent error must mark uncertain delivery: %+v", silent)
	}
	if !errors.Is(err, ErrResponseHeaderTimeout) {
		t.Fatalf("err = %v, want wrapped ErrResponseHeaderTimeout", err)
	}
	if writes.Load() != 1 || silent.Writes != 1 || silent.Attempts != 1 {
		t.Fatalf("writes=%d silent.Writes=%d silent.Attempts=%d, want 1/1/1 (zero automated replay)", writes.Load(), silent.Writes, silent.Attempts)
	}
}

func TestStreamingHeaderWaitCancellationShorterParentPreWriteAndSilentBody(t *testing.T) {
	t.Run("caller cancellation stops header wait promptly", func(t *testing.T) {
		written := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(written)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		client := NewStreamingClient(time.Minute)
		defer Retire(client)
		ctx, cancel := context.WithCancel(WithResponseHeaderTimeout(t.Context(), 5*time.Minute))
		go func() {
			<-written
			cancel()
		}()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("hi"))
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("shorter parent deadline beats longer header timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		client := NewStreamingClient(time.Minute)
		defer Retire(client)
		ctx, cancel := context.WithTimeout(WithResponseHeaderTimeout(t.Context(), 5*time.Minute), 40*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("hi"))
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("pre-write refused endpoint is unreachable not silent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()

		client := NewStreamingClient(50 * time.Millisecond)
		defer Retire(client)
		resp, err := providerretry.RunProviderAttempts(WithResponseHeaderTimeout(t.Context(), 5*time.Minute), providerretry.ProviderAttempt{
			ProviderID: "fixture",
			Model:      "m",
			Policy: providerretry.ProviderHTTPRetry{
				Statuses:  []int{429},
				Transport: &providerretry.ProviderTransportRetry{MaxRetries: 0},
			},
			Send: func(sendCtx context.Context) (*http.Response, error) {
				req, _ := http.NewRequestWithContext(sendCtx, http.MethodPost, url, strings.NewReader("hi"))
				return client.Do(req)
			},
		})
		if resp != nil {
			_ = resp.Body.Close()
		}
		if _, ok := failure.AsProviderUnreachable(err); !ok {
			t.Fatalf("err = %v, want ProviderUnreachableError", err)
		}
		if _, ok := failure.AsProviderSilent(err); ok {
			t.Fatalf("pre-write failure must not be classified as ProviderSilentError: %v", err)
		}
	})

	t.Run("timely headers followed by slow body are not killed by header timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Wait longer than the 50ms header timeout before sending body bytes.
			select {
			case <-time.After(110 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte("stream-body-after-headers"))
		}))
		defer srv.Close()

		client := NewStreamingClient(50 * time.Millisecond)
		defer Retire(client)
		req, _ := http.NewRequestWithContext(WithResponseHeaderTimeout(t.Context(), 50*time.Millisecond), http.MethodPost, srv.URL, strings.NewReader("hi"))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("timely headers failed: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("body read killed by header timer: %v", err)
		}
		if string(body) != "stream-body-after-headers" {
			t.Fatalf("body = %q", string(body))
		}
	})
}

func TestSharedStreamingTransportSupportsSimultaneousShortAndLongCallers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(110 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("served"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	// One shared client/transport pool used concurrently by a short caller (35ms) and a long caller (300ms).
	shared := NewStreamingClient(time.Minute)
	defer Retire(shared)

	var wg sync.WaitGroup
	var shortErr, longErr error
	var longBody string

	wg.Add(2)
	go func() {
		defer wg.Done()
		ctx := WithResponseHeaderTimeout(t.Context(), 35*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("short"))
		resp, err := shared.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		shortErr = err
	}()
	go func() {
		defer wg.Done()
		ctx := WithResponseHeaderTimeout(t.Context(), 300*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("long"))
		resp, err := shared.Do(req)
		if err != nil {
			longErr = err
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		longBody = string(b)
	}()
	wg.Wait()

	if !errors.Is(shortErr, ErrResponseHeaderTimeout) {
		t.Fatalf("short caller err = %v, want ErrResponseHeaderTimeout", shortErr)
	}
	if longErr != nil || longBody != "served" {
		t.Fatalf("long caller err=%v body=%q, want nil/served", longErr, longBody)
	}
}

func TestHeaderWaitAtomicArbitrationStaleCallbackAndLateHeaders(t *testing.T) {
	t.Run("stale queued timer callback after headers arrive cannot cancel response body", func(t *testing.T) {
		bodyReady := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-bodyReady
			_, _ = w.Write([]byte("still-alive"))
		}))
		defer srv.Close()

		var capturedCallback func()
		client := NewStreamingClient(time.Minute)
		defer Retire(client)
		client.Transport.(*Transport).afterFunc = func(_ time.Duration, fn func()) func() bool {
			capturedCallback = fn
			return func() bool { return false } // simulate callback already queued
		}

		req, _ := http.NewRequestWithContext(WithResponseHeaderTimeout(t.Context(), 50*time.Millisecond), http.MethodPost, srv.URL, strings.NewReader("hi"))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		defer resp.Body.Close()

		// Fire the stale timer callback AFTER headers have already arrived!
		if capturedCallback == nil {
			t.Fatal("timer hook was not invoked")
		}
		capturedCallback()

		close(bodyReady)
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != "still-alive" {
			t.Fatalf("stale callback disrupted body: err=%v body=%q", err, string(body))
		}
	})

	t.Run("timeout winning race with late headers closes response and returns header timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("late-body"))
		}))
		defer srv.Close()

		var mu sync.Mutex
		var capturedCallback func()
		client := NewStreamingClient(time.Minute)
		defer Retire(client)
		client.Transport.(*Transport).afterFunc = func(_ time.Duration, fn func()) func() bool {
			mu.Lock()
			capturedCallback = fn
			mu.Unlock()
			return func() bool { return false }
		}

		// Fire the header-timeout callback right as the first response byte arrives,
		// winning the CAS before RoundTrip finishes returning resp.
		ctx := WithResponseHeaderTimeout(t.Context(), 50*time.Millisecond)
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotFirstResponseByte: func() {
				mu.Lock()
				fn := capturedCallback
				mu.Unlock()
				if fn != nil {
					fn()
				}
			},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("hi"))
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
			t.Fatalf("expected nil response when timeout wins race, got status %d", resp.StatusCode)
		}
		if !errors.Is(err, ErrResponseHeaderTimeout) {
			t.Fatalf("err = %v, want ErrResponseHeaderTimeout", err)
		}
	})

	t.Run("complete client ignores streaming context header timeout override", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(60 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("complete-ok"))
		}))
		defer srv.Close()

		completeClient := NewCompleteClient(time.Minute)
		defer Retire(completeClient)
		// A short streaming header override must NOT cut off a non-streaming complete client.
		req, _ := http.NewRequestWithContext(WithResponseHeaderTimeout(t.Context(), 15*time.Millisecond), http.MethodPost, srv.URL, strings.NewReader("hi"))
		resp, err := completeClient.Do(req)
		if err != nil {
			t.Fatalf("complete client was overridden by streaming header timeout: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "complete-ok" {
			t.Fatalf("body = %q", string(body))
		}
	})
}

func startInterim103Server(t *testing.T) (string, <-chan struct{}, func(), func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	sent103 := make(chan struct{})
	releaseFinalHeaders := make(chan struct{})
	releaseBody := make(chan struct{})
	var releaseFinalOnce, releaseBodyOnce sync.Once
	unlockFinal := func() { releaseFinalOnce.Do(func() { close(releaseFinalHeaders) }) }
	unlockBody := func() { releaseBodyOnce.Do(func() { close(releaseBody) }) }
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	t.Cleanup(func() {
		unlockFinal()
		unlockBody()
		_ = ln.Close()
		srvWG.Wait()
	})
	go func() {
		defer srvWG.Done()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()

		// Send interim 103 Early Hints and pause before final headers.
		_, _ = io.WriteString(conn, "HTTP/1.1 103 Early Hints\r\nLink: </preload>; rel=preload\r\n\r\n")
		close(sent103)
		<-releaseFinalHeaders

		// Send final 200 headers while keeping the body blocked.
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\n")
		<-releaseBody
		_, _ = io.WriteString(conn, "done")
	}()
	return ln.Addr().String(), sent103, unlockFinal, unlockBody
}

func TestRoundTripWaitHooksInterim103EarlyHints(t *testing.T) {
	addr, sent103, unlockFinal, unlockBody := startInterim103Server(t)

	client := NewStreamingClient(time.Minute)
	defer Retire(client)

	var wroteCount, clearedCount atomic.Int32
	wroteCh := make(chan struct{}, 1)
	clearedCh := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx = WithResponseHeaderTimeout(ctx, 5*time.Minute)
	ctx = httpclient.WithRoundTripWaitHooks(
		ctx,
		func() {
			wroteCount.Add(1)
			select {
			case wroteCh <- struct{}{}:
			default:
			}
		},
		func() {
			clearedCount.Add(1)
			select {
			case clearedCh <- struct{}{}:
			default:
			}
		},
	)

	type doResult struct {
		body string
		err  error
	}
	headersCh := make(chan error, 1)
	allowRead := make(chan struct{})
	var allowReadOnce sync.Once
	unlockRead := func() { allowReadOnce.Do(func() { close(allowRead) }) }
	resCh := make(chan doResult, 1)
	var clientWG sync.WaitGroup
	clientWG.Add(1)
	defer func() {
		cancel()
		unlockFinal()
		unlockBody()
		unlockRead()
		clientWG.Wait()
	}()
	go func() {
		defer clientWG.Done()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/chat", strings.NewReader("hi"))
		if err != nil {
			headersCh <- err
			resCh <- doResult{err: err}
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			headersCh <- err
			resCh <- doResult{err: err}
			return
		}
		defer resp.Body.Close()
		headersCh <- nil
		select {
		case <-allowRead:
		case <-ctx.Done():
			resCh <- doResult{err: ctx.Err()}
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		resCh <- doResult{body: string(body), err: readErr}
	}()

	waitSignal := func(ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s: %v", label, ctx.Err())
		}
	}

	waitSignal(wroteCh, "wroteCh")
	waitSignal(sent103, "sent103")
	if clearedCount.Load() != 0 {
		t.Fatalf("interim 103 Early Hints prematurely cleared awaiting_response (cleared=%d)", clearedCount.Load())
	}

	unlockFinal()
	waitSignal(clearedCh, "clearedCh")
	select {
	case err := <-headersCh:
		if err != nil {
			t.Fatalf("client.Do failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for client.Do headers: %v", ctx.Err())
	}
	if wroteCount.Load() != 1 || clearedCount.Load() != 1 {
		t.Fatalf("wrote=%d cleared=%d, want 1/1 before body bytes arrive", wroteCount.Load(), clearedCount.Load())
	}

	unlockBody()
	unlockRead()
	select {
	case res := <-resCh:
		if res.err != nil || res.body != "done" {
			t.Fatalf("body=%q err=%v, want done/nil", res.body, res.err)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for response body: %v", ctx.Err())
	}
	clientWG.Wait()
}

func TestRoundTripWaitHooksFinal503BeforeBodyRead(t *testing.T) {
	releaseBody := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(releaseBody) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-releaseBody
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	}))
	defer func() {
		unlock()
		srv.Close()
	}()

	client := NewCompleteClient(time.Minute)
	defer Retire(client)

	var wroteCount, clearedCount atomic.Int32
	ctx := httpclient.WithRoundTripWaitHooks(
		t.Context(),
		func() { wroteCount.Add(1) },
		func() { clearedCount.Add(1) },
	)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("hi"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		unlock()
		_ = resp.Body.Close()
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if wroteCount.Load() != 1 || clearedCount.Load() != 1 {
		unlock()
		_ = resp.Body.Close()
		t.Fatalf("wrote=%d cleared=%d, want 1/1 immediately on final 503 headers before reading error body", wroteCount.Load(), clearedCount.Load())
	}
	unlock()
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	Retire(client)
}

func TestRoundTripWaitHooksLateWroteRequest(t *testing.T) {
	var wroteCount, clearedCount atomic.Int32
	gate := &roundTripPhaseGate{
		hooks: httpclient.RoundTripWaitHooks{
			OnWroteRequest: func() { wroteCount.Add(1) },
			OnFinalHeaders: func() { clearedCount.Add(1) },
		},
	}
	gate.notifyFinalHeaders()
	gate.notifyWrote()
	if clearedCount.Load() != 1 || wroteCount.Load() != 0 {
		t.Fatalf("cleared=%d wrote=%d, want 1/0 (late write must not restore awaiting_response)", clearedCount.Load(), wroteCount.Load())
	}
}

type gatedCloseConn struct {
	net.Conn
	closing chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *gatedCloseConn) Close() error {
	c.once.Do(func() {
		close(c.closing)
		<-c.release
	})
	return c.Conn.Close()
}

func TestDelayedConnCloseAfterUnreadBodyCloseDrainsLease(t *testing.T) {
	handles := resourceguard.CaptureHandles()
	releaseServer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-releaseServer
	}))
	defer func() {
		close(releaseServer)
		srv.Close()
	}()

	closing := make(chan struct{})
	releaseClose := make(chan struct{})
	var releaseCloseOnce sync.Once
	unlockClose := func() { releaseCloseOnce.Do(func() { close(releaseClose) }) }
	defer unlockClose()

	client := NewStreamingClient(time.Minute)
	defer Retire(client)
	tr := client.Transport.(*Transport)
	origDial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := origDial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &gatedCloseConn{Conn: conn, closing: closing, release: releaseClose}, nil
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader("hi"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	// Closing an unread response body returns immediately while persistConn.readLoop
	// closes the underlying connection asynchronously.
	_ = resp.Body.Close()
	Retire(client)

	<-closing
	if err := handles.Wait(0); err == nil || !strings.Contains(err.Error(), "outbound") {
		t.Fatalf("Wait(0) while conn is closing = %v, want outbound lease imbalance", err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- handles.Wait(resourceguard.DefaultHandleSettle)
	}()
	unlockClose()
	if err := <-waitDone; err != nil {
		t.Fatalf("Wait after gated conn close failed: %v", err)
	}
}
