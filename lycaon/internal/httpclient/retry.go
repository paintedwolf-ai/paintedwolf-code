package httpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultDownloadMaxAttempts bounds total download attempts (1 initial + 3 retries).
	DefaultDownloadMaxAttempts = 4
	// DefaultDownloadBaseDelay is the initial backoff before exponential growth.
	DefaultDownloadBaseDelay = 250 * time.Millisecond
	// DefaultDownloadMaxDelay caps exponential backoff between retries.
	DefaultDownloadMaxDelay = 5 * time.Second
	// DefaultDownloadMaxRetryAfter caps server-requested Retry-After waits.
	DefaultDownloadMaxRetryAfter = 30 * time.Second
)

// HTTPStatusError reports a non-success HTTP response status and optional Retry-After header.
type HTTPStatusError struct {
	StatusCode int
	RetryAfter string
	Message    string
}

func (e *HTTPStatusError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

func (e *HTTPStatusError) httpRetryStatus() (int, string) {
	return e.StatusCode, e.RetryAfter
}

type retryStatusCarrier interface {
	httpRetryStatus() (statusCode int, retryAfter string)
}

// IsTransientHTTPStatus reports whether an HTTP status code is eligible for bounded retry.
func IsTransientHTTPStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// IsTransientDownloadError reports whether err is a bounded-retryable transport,
// stream, stall, temporary DNS, or HTTP status failure.
func IsTransientDownloadError(err error) bool {
	if err == nil {
		return false
	}
	// Caller cancellation, caller deadlines, size limits, and TLS/trust errors never retry.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrResponseBodyTooLarge) {
		return false
	}
	if isPermanentTLSError(err) {
		return false
	}
	var statusErr retryStatusCarrier
	if errors.As(err, &statusErr) {
		code, _ := statusErr.httpRetryStatus()
		return IsTransientHTTPStatus(code)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return false
		}
		return dnsErr.IsTemporary || dnsErr.IsTimeout
	}
	if errors.Is(err, ErrStalled) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	for _, errno := range []syscall.Errno{
		syscall.ECONNRESET,
		syscall.ECONNREFUSED,
		syscall.ECONNABORTED,
		syscall.EPIPE,
		syscall.ENETRESET,
		syscall.ETIMEDOUT,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

func isPermanentTLSError(err error) bool {
	var unknownAuth x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	var hostnameErr x509.HostnameError
	var sysRootsErr x509.SystemRootsError
	var insecureAlg x509.InsecureAlgorithmError
	var unhandledExt x509.UnhandledCriticalExtension
	var recordHdr tls.RecordHeaderError
	var alertErr tls.AlertError
	var certVerifyErr *tls.CertificateVerificationError
	return errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &sysRootsErr) ||
		errors.As(err, &insecureAlg) ||
		errors.As(err, &unhandledExt) ||
		errors.As(err, &recordHdr) ||
		errors.As(err, &alertErr) ||
		errors.As(err, &certVerifyErr)
}

// ParseRetryAfter parses an RFC 9110 Retry-After header (delta-seconds or HTTP-date).
// Positive integer delays that exceed time.Duration range saturate to math.MaxInt64
// so callers stop immediately rather than overflowing to a negative duration.
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0, false
	}
	const maxDurationSeconds = math.MaxInt64 / int64(time.Second)
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		if secs > maxDurationSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	} else if errors.Is(err, strconv.ErrRange) && trimmed[0] != '-' {
		return time.Duration(math.MaxInt64), true
	}
	if when, err := http.ParseTime(trimmed); err == nil {
		d := when.Sub(now)
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	return 0, false
}

// RetryPolicy configures bounded transient download retries.
type RetryPolicy struct {
	// MaxAttempts is the total attempt ceiling (1 initial + retries). Defaults to DefaultDownloadMaxAttempts.
	MaxAttempts int
	// BaseDelay is the initial exponential backoff delay. Defaults to DefaultDownloadBaseDelay.
	BaseDelay time.Duration
	// MaxDelay caps exponential backoff. Defaults to DefaultDownloadMaxDelay.
	MaxDelay time.Duration
	// MaxRetryAfter caps honored Retry-After durations. Defaults to DefaultDownloadMaxRetryAfter.
	MaxRetryAfter time.Duration
	// Classify overrides IsTransientDownloadError when non-nil.
	Classify func(error) bool
	// Now returns the current clock time. Defaults to time.Now.
	Now func() time.Time
	// Jitter randomizes a positive backoff duration. Defaults to equal jitter in [d/2, d].
	Jitter func(time.Duration) time.Duration
	// Sleep waits for d or until ctx is canceled. Defaults to a context-aware timer.
	Sleep func(context.Context, time.Duration) error
}

// DefaultDownloadRetry returns the standard bounded transient download retry policy.
func DefaultDownloadRetry() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:   DefaultDownloadMaxAttempts,
		BaseDelay:     DefaultDownloadBaseDelay,
		MaxDelay:      DefaultDownloadMaxDelay,
		MaxRetryAfter: DefaultDownloadMaxRetryAfter,
	}
}

// DoRetry runs fn up to policy.MaxAttempts times on transient failures, backing off
// with bounded jitter or honoring Retry-After when it fits within the remaining budget.
func DoRetry(ctx context.Context, policy RetryPolicy, fn func(attempt int) error) error {
	p := normalizeRetryPolicy(policy)
	var lastErr error
	for attempt := 1; attempt <= p.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn(attempt)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == p.MaxAttempts || ctx.Err() != nil || !p.Classify(err) {
			return err
		}
		delay, ok := p.nextDelay(ctx, attempt, err)
		if !ok {
			return err
		}
		if delay > 0 {
			if sleepErr := p.Sleep(ctx, delay); sleepErr != nil {
				return sleepErr
			}
		}
	}
	return lastErr
}

func normalizeRetryPolicy(p RetryPolicy) RetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = DefaultDownloadMaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = DefaultDownloadBaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = DefaultDownloadMaxDelay
	}
	if p.MaxRetryAfter <= 0 {
		p.MaxRetryAfter = DefaultDownloadMaxRetryAfter
	}
	if p.Classify == nil {
		p.Classify = IsTransientDownloadError
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.Jitter == nil {
		p.Jitter = equalJitter
	}
	if p.Sleep == nil {
		p.Sleep = sleepWithContext
	}
	return p
}

func (p RetryPolicy) nextDelay(ctx context.Context, attempt int, err error) (time.Duration, bool) {
	now := p.Now()
	if retryAfter, ok := retryAfterFromError(err, now); ok {
		if retryAfter > p.MaxRetryAfter {
			return 0, false
		}
		if !fitsRemainingBudget(ctx, now, retryAfter) {
			return 0, false
		}
		return retryAfter, true
	}
	delay := exponentialDelay(p.BaseDelay, p.MaxDelay, attempt)
	delay = p.Jitter(delay)
	if delay < 0 {
		delay = 0
	}
	if delay > p.MaxDelay {
		delay = p.MaxDelay
	}
	if !fitsRemainingBudget(ctx, now, delay) {
		return 0, false
	}
	return delay, true
}

func retryAfterFromError(err error, now time.Time) (time.Duration, bool) {
	var statusErr retryStatusCarrier
	if !errors.As(err, &statusErr) {
		return 0, false
	}
	_, header := statusErr.httpRetryStatus()
	return ParseRetryAfter(header, now)
}

func fitsRemainingBudget(ctx context.Context, now time.Time, delay time.Duration) bool {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		return true
	}
	remaining := deadline.Sub(now)
	return remaining > 0 && delay < remaining
}

func exponentialDelay(base, maxDelay time.Duration, attempt int) time.Duration {
	delay := base
	for i := 1; i < attempt; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

func equalJitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(d-half)+1)) //nolint:gosec // G404 — retry jitter is non-cryptographic
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
