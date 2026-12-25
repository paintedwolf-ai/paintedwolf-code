package outboundhttp

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The clock drives only the read timeout. Network traffic uses real TLS and HTTP.
type manualIdleTimer struct {
	mu            sync.Mutex
	now, deadline time.Duration
	active        bool
	expire        func()
	nextArm       chan struct{}
}

func (c *manualIdleTimer) start(after time.Duration, expire func()) IdleTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire, c.deadline, c.active = expire, c.now+after, true
	return c
}

func (c *manualIdleTimer) Reset(after time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := c.active
	c.deadline, c.active = c.now+after, true
	if c.nextArm != nil {
		close(c.nextArm)
		c.nextArm = nil
	}
	return wasActive
}

func (c *manualIdleTimer) Stop() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := c.active
	c.active = false
	return wasActive
}

func (c *manualIdleTimer) advance(elapsed time.Duration) {
	c.mu.Lock()
	c.now += elapsed
	fire := c.active && c.now >= c.deadline
	if fire {
		c.active = false
	}
	expire := c.expire
	c.mu.Unlock()
	if fire {
		expire()
	}
}

func TestStreamIdleMeasuresOnlyWaitsForResponseBytes(t *testing.T) {
	t.Parallel()
	for _, version := range []int{1, 2} {
		for _, stall := range []bool{false, true} {
			t.Run(fmt.Sprintf("HTTP%d/stall=%v", version, stall), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.ProtoMajor != version {
						t.Errorf("negotiated HTTP/%d, expected %d", r.ProtoMajor, version)
					}
					w.Write([]byte{'a'})
					w.(http.Flusher).Flush()
					if stall {
						<-r.Context().Done()
						return
					}
					chunk := bytes.Repeat([]byte{'x'}, 64<<10)
					for range 512 {
						if _, err := w.Write(chunk); err != nil {
							return
						}
					}
				}))
				server.EnableHTTP2 = version == 2
				server.StartTLS()
				defer server.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				clock := new(manualIdleTimer)
				req := streamRequest(server)
				roots := x509.NewCertPool()
				roots.AddCert(server.Certificate())
				req.TLS = &ClientTLS{Roots: roots}
				req.MaxBodyBytes = 1 + (32 << 20)
				const limit = 5 * time.Second
				req.Timeout = Within(limit)
				req.NewIdleTimer = clock.start
				paused, resume := make(chan struct{}), make(chan struct{})
				req.StreamBody = func(head ResponseHead, body io.Reader) error {
					if !strings.HasPrefix(head.StatusLine, fmt.Sprintf("HTTP/%d.", version)) {
						return errors.New("wrong response protocol")
					}
					first := make([]byte, 1)
					if _, err := io.ReadFull(body, first); err != nil {
						return err
					}
					if first[0] != 'a' {
						return errors.New("wrong first byte")
					}
					close(paused)
					select {
					case <-resume:
					case <-ctx.Done():
						return ctx.Err()
					}
					_, err := io.Copy(io.Discard, body)
					return err
				}
				type result struct {
					res Response
					err error
				}
				finished := make(chan result, 1)
				go func() { res, err := Do(ctx, req); finished <- result{res, err} }()
				select {
				case <-paused:
				case early := <-finished:
					t.Fatalf("exchange ended before pause: %v", early.err)
				case <-ctx.Done():
					t.Fatalf("context ended before consumer pause: %v", ctx.Err())
				}
				if stall {
					armed := make(chan struct{})
					clock.mu.Lock()
					clock.nextArm = armed
					clock.mu.Unlock()
					close(resume)
					testutil.AwaitClosed(t, "consumer waits for server bytes", armed)
					clock.advance(2 * limit)
				} else {
					clock.advance(2 * limit)
					close(resume)
				}
				got := testutil.Receive(t, "exchange completes", finished)
				if stall {
					if !errors.Is(got.err, context.DeadlineExceeded) {
						t.Fatalf("blocked read error: %v", got.err)
					}
				} else if got.err != nil || !got.res.BodyComplete || got.res.Bytes != req.MaxBodyBytes {
					t.Fatalf("after pause: bytes=%d complete=%t err=%v", got.res.Bytes, got.res.BodyComplete, got.err)
				}
			})
		}
	}
}

// With no injected clock the real read timer cancels a stalled response.
func TestStreamDefaultReadTimerExpires(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	req := streamRequest(server)
	req.Timeout = Within(time.Second)
	entered := false
	req.StreamBody = func(_ ResponseHead, body io.Reader) error {
		entered = true
		_, err := body.Read(make([]byte, 1))
		return err
	}
	_, err := Do(t.Context(), req)
	if !entered || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reader entered=%t, transfer error=%v", entered, err)
	}
}
