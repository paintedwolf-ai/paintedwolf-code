package httpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/testutil"
)

type timeoutNetError struct{ timeout bool }

func (e timeoutNetError) Error() string   { return "net error" }
func (e timeoutNetError) Timeout() bool   { return e.timeout }
func (e timeoutNetError) Temporary() bool { return false }

func TestIsTransientHTTPStatus(t *testing.T) {
	t.Parallel()
	transient := []int{408, 429, 500, 502, 503, 504}
	for _, code := range transient {
		if !IsTransientHTTPStatus(code) {
			t.Errorf("IsTransientHTTPStatus(%d) = false, want true", code)
		}
	}
	terminal := []int{200, 204, 301, 302, 400, 401, 403, 404, 410, 416, 422, 501, 505}
	for _, code := range terminal {
		if IsTransientHTTPStatus(code) {
			t.Errorf("IsTransientHTTPStatus(%d) = true, want false", code)
		}
	}
}

func TestIsTransientDownloadError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "stalled", err: fmt.Errorf("wrap: %w", ErrStalled), want: true},
		{name: "unexpected eof", err: fmt.Errorf("body: %w", io.ErrUnexpectedEOF), want: true},
		{name: "eof", err: io.EOF, want: true},
		{name: "os deadline", err: os.ErrDeadlineExceeded, want: true},
		{name: "net timeout", err: timeoutNetError{timeout: true}, want: true},
		{name: "net non-timeout", err: timeoutNetError{timeout: false}, want: false},
		{name: "econnreset", err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, want: true},
		{name: "econnrefused", err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, want: true},
		{name: "epipe", err: syscall.EPIPE, want: true},
		{name: "temporary dns", err: &net.DNSError{Name: "example.test", IsTemporary: true}, want: true},
		{name: "timeout dns", err: &net.DNSError{Name: "example.test", IsTimeout: true}, want: true},
		{name: "not found dns", err: &net.DNSError{Name: "example.test", IsNotFound: true, IsTemporary: true}, want: false},
		{name: "permanent dns", err: &net.DNSError{Name: "example.test"}, want: false},
		{name: "http 503", err: &HTTPStatusError{StatusCode: http.StatusServiceUnavailable}, want: true},
		{name: "http 429", err: &HTTPStatusError{StatusCode: http.StatusTooManyRequests}, want: true},
		{name: "http 404", err: &HTTPStatusError{StatusCode: http.StatusNotFound}, want: false},
		{name: "feed 502", err: &FeedStatusError{StatusCode: http.StatusBadGateway}, want: true},
		{name: "feed 403", err: &FeedStatusError{StatusCode: http.StatusForbidden}, want: false},
		{name: "context canceled", err: context.Canceled, want: false},
		{name: "context deadline", err: context.DeadlineExceeded, want: false},
		{name: "wrapped context deadline", err: &url.Error{Op: "Get", URL: "https://example.test", Err: context.DeadlineExceeded}, want: false},
		{name: "body too large", err: &ResponseBodyTooLargeError{Limit: 16, ContentLength: 32}, want: false},
		{name: "x509 unknown authority", err: x509.UnknownAuthorityError{}, want: false},
		{name: "x509 cert invalid", err: x509.CertificateInvalidError{}, want: false},
		{name: "x509 hostname", err: x509.HostnameError{}, want: false},
		{name: "x509 system roots", err: x509.SystemRootsError{}, want: false},
		{name: "tls record header", err: tls.RecordHeaderError{}, want: false},
		{name: "tls alert", err: tls.AlertError(42), want: false},
		{name: "tls cert verify", err: &tls.CertificateVerificationError{}, want: false},
		{name: "checksum mismatch", err: errors.New("sha256 mismatch"), want: false},
		{name: "redirect policy", err: &url.Error{Op: "Get", URL: "http://example.test", Err: errors.New("https required")}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsTransientDownloadError(tc.err); got != tc.want {
				t.Fatalf("IsTransientDownloadError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if d, ok := ParseRetryAfter("5", now); !ok || d != 5*time.Second {
		t.Fatalf("delta-seconds = (%v, %v), want (5s, true)", d, ok)
	}
	if d, ok := ParseRetryAfter("0", now); !ok || d != 0 {
		t.Fatalf("zero = (%v, %v), want (0s, true)", d, ok)
	}
	future := now.Add(12 * time.Second).Format(http.TimeFormat)
	if d, ok := ParseRetryAfter(future, now); !ok || d != 12*time.Second {
		t.Fatalf("future date = (%v, %v), want (12s, true)", d, ok)
	}
	past := now.Add(-5 * time.Second).Format(http.TimeFormat)
	if d, ok := ParseRetryAfter(past, now); !ok || d != 0 {
		t.Fatalf("past date = (%v, %v), want (0s, true)", d, ok)
	}
	if d, ok := ParseRetryAfter("9999999999999", now); !ok || d != time.Duration(math.MaxInt64) {
		t.Fatalf("overflow delta-seconds = (%v, %v), want (MaxInt64, true)", d, ok)
	}
	if d, ok := ParseRetryAfter("99999999999999999999999", now); !ok || d != time.Duration(math.MaxInt64) {
		t.Fatalf("huge delta-seconds = (%v, %v), want (MaxInt64, true)", d, ok)
	}
	for _, bad := range []string{"", "   ", "-1", "-99999999999999999999999", "not-a-date"} {
		if _, ok := ParseRetryAfter(bad, now); ok {
			t.Fatalf("ParseRetryAfter(%q) succeeded, want false", bad)
		}
	}
}

func TestDoRetryBackoffAndAttemptCeiling(t *testing.T) {
	t.Parallel()
	var sleeps []time.Duration
	policy := RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   100 * time.Millisecond,
		MaxDelay:    300 * time.Millisecond,
		Jitter:      func(d time.Duration) time.Duration { return d },
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}
	attempts := 0
	sentinel := &HTTPStatusError{StatusCode: http.StatusServiceUnavailable}
	err := DoRetry(t.Context(), policy, func(attempt int) error {
		attempts = attempt
		return sentinel
	})
	if !errors.Is(err, sentinel) || attempts != 4 {
		t.Fatalf("err=%v attempts=%d, want sentinel after 4 attempts", err, attempts)
	}
	wantSleeps := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond}
	if len(sleeps) != len(wantSleeps) {
		t.Fatalf("sleeps=%v, want %v", sleeps, wantSleeps)
	}
	for i := range wantSleeps {
		if sleeps[i] != wantSleeps[i] {
			t.Fatalf("sleeps[%d]=%v, want %v", i, sleeps[i], wantSleeps[i])
		}
	}
}

func TestDoRetryRetryAfterHonoredOrStopsImmediately(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("honors Retry-After within budget", func(t *testing.T) {
		t.Parallel()
		var sleeps []time.Duration
		policy := RetryPolicy{
			MaxAttempts:   4,
			MaxRetryAfter: 10 * time.Second,
			Now:           func() time.Time { return now },
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			},
		}
		calls := 0
		err := DoRetry(t.Context(), policy, func(int) error {
			calls++
			if calls == 1 {
				return &HTTPStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: "2"}
			}
			return nil
		})
		testutil.FailErr(t, "retry after recovery", err)
		if calls != 2 || len(sleeps) != 1 || sleeps[0] != 2*time.Second {
			t.Fatalf("calls=%d sleeps=%v, want 2 calls and [2s]", calls, sleeps)
		}
	})

	t.Run("stops immediately when Retry-After exceeds remaining deadline", func(t *testing.T) {
		t.Parallel()
		clockNow := time.Now().Add(time.Hour)
		ctx, cancel := context.WithDeadline(t.Context(), clockNow.Add(5*time.Second))
		defer cancel()
		var slept bool
		policy := RetryPolicy{
			MaxAttempts:   4,
			MaxRetryAfter: 30 * time.Second,
			Now:           func() time.Time { return clockNow },
			Sleep: func(context.Context, time.Duration) error {
				slept = true
				return nil
			},
		}
		calls := 0
		err := DoRetry(ctx, policy, func(int) error {
			calls++
			return &HTTPStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: "10"}
		})
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusTooManyRequests || calls != 1 || slept {
			t.Fatalf("err=%v calls=%d slept=%v, want immediate 429 on attempt 1 without sleep", err, calls, slept)
		}
	})

	t.Run("stops immediately when Retry-After exceeds cap", func(t *testing.T) {
		t.Parallel()
		var slept bool
		policy := RetryPolicy{
			MaxAttempts:   4,
			MaxRetryAfter: 5 * time.Second,
			Now:           func() time.Time { return now },
			Sleep: func(context.Context, time.Duration) error {
				slept = true
				return nil
			},
		}
		calls := 0
		err := DoRetry(t.Context(), policy, func(int) error {
			calls++
			return &HTTPStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: "60"}
		})
		if err == nil || calls != 1 || slept {
			t.Fatalf("err=%v calls=%d slept=%v, want immediate stop without sleep", err, calls, slept)
		}
	})

	t.Run("stops immediately when Retry-After overflows int64 duration", func(t *testing.T) {
		t.Parallel()
		var slept bool
		policy := RetryPolicy{
			MaxAttempts:   4,
			MaxRetryAfter: 30 * time.Second,
			Now:           func() time.Time { return now },
			Sleep: func(context.Context, time.Duration) error {
				slept = true
				return nil
			},
		}
		calls := 0
		err := DoRetry(t.Context(), policy, func(int) error {
			calls++
			return &HTTPStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: "9999999999999"}
		})
		if err == nil || calls != 1 || slept {
			t.Fatalf("err=%v calls=%d slept=%v, want immediate stop on oversized Retry-After", err, calls, slept)
		}
	})
}

func TestDoRetryHonorsContextCancellationDuringBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	policy := RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   time.Hour,
		MaxDelay:    time.Hour,
		Jitter:      func(d time.Duration) time.Duration { return d },
		Sleep: func(ctx context.Context, d time.Duration) error {
			close(entered)
			return sleepWithContext(ctx, d)
		},
	}
	go func() {
		<-entered
		cancel()
	}()
	calls := 0
	err := DoRetry(ctx, policy, func(int) error {
		calls++
		return &HTTPStatusError{StatusCode: http.StatusServiceUnavailable}
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err=%v calls=%d, want context.Canceled after 1 call", err, calls)
	}
}

func TestGetFeedRetriesTransientFailuresAndFailsFastOnTerminal(t *testing.T) {
	t.Parallel()

	t.Run("recovers from 503, 429, and short read", func(t *testing.T) {
		t.Parallel()
		const payload = `{"models":[]}`
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch calls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			case 3:
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				_, _ = w.Write([]byte(payload[:4]))
			default:
				_, _ = w.Write([]byte(payload))
			}
		}))
		defer srv.Close()

		network := feedNetwork{
			resolve: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			},
			transport: func(*url.URL, []netip.Addr) feedTransport {
				return srv.Client().Transport.(*http.Transport)
			},
			retry: &RetryPolicy{
				MaxAttempts: 4,
				BaseDelay:   time.Millisecond,
				MaxDelay:    time.Millisecond,
				Jitter:      func(time.Duration) time.Duration { return 0 },
				Sleep:       func(context.Context, time.Duration) error { return nil },
			},
		}
		opts := FeedOptions{Class: egressclass.ModelMetadataRefresh, Timeout: 5 * time.Second, MaxBytes: 1024, UserAgent: "test"}
		body, err := getFeed(t.Context(), srv.URL+"/api.json", opts, network)
		testutil.FailErr(t, "getFeed recovery", err)
		if string(body) != payload || calls.Load() != 4 {
			t.Fatalf("body=%q calls=%d, want %q after 4 calls", body, calls.Load(), payload)
		}
	})

	t.Run("fails fast on 404 and oversized", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"404", "oversized"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					if mode == "404" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = w.Write([]byte(strings.Repeat("x", 64)))
				}))
				defer srv.Close()

				network := feedNetwork{
					resolve: func(context.Context, string) ([]netip.Addr, error) {
						return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
					},
					transport: func(*url.URL, []netip.Addr) feedTransport {
						return srv.Client().Transport.(*http.Transport)
					},
					retry: &RetryPolicy{
						MaxAttempts: 4,
						BaseDelay:   time.Millisecond,
						MaxDelay:    time.Millisecond,
						Jitter:      func(time.Duration) time.Duration { return 0 },
						Sleep:       func(context.Context, time.Duration) error { return nil },
					},
				}
				opts := FeedOptions{Class: egressclass.PricingFeedRefresh, Timeout: 5 * time.Second, MaxBytes: 16, UserAgent: "test"}
				_, err := getFeed(t.Context(), srv.URL+"/api.json", opts, network)
				if err == nil || calls.Load() != 1 {
					t.Fatalf("mode=%s err=%v calls=%d, want terminal error on attempt 1", mode, err, calls.Load())
				}
			})
		}
	})
}
