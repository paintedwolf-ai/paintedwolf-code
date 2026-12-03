package outboundhttp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
)

// ResponseHead is available before the terminal response body is read.
type ResponseHead struct {
	Status     int
	StatusLine string
	Headers    []Header
	FinalURL   string
	Redirects  []Hop
}

func (in Request) hopContext(ctx context.Context, remaining time.Duration) (context.Context, context.CancelFunc, *time.Timer) {
	if in.StreamBody == nil {
		ioCtx, cancel := hitl.IOContext(ctx, remaining)
		return ioCtx, cancel, nil
	}
	ioCtx, cancel := context.WithCancelCause(ctx)
	stop := hitl.WaitContext(ctx)
	detach := context.AfterFunc(stop, func() { cancel(stop.Err()) })
	timer := time.AfterFunc(remaining, func() { cancel(context.DeadlineExceeded) })
	return ioCtx, func() { timer.Stop(); detach(); cancel(context.Canceled) }, timer
}

// IdleTimer bounds the wait for the next response bytes.
type IdleTimer interface {
	Stop() bool
	Reset(time.Duration) bool
}

// IdleTimerFactory starts a per-read timer. A nil factory selects time.AfterFunc.
type IdleTimerFactory func(time.Duration, func()) IdleTimer

// The caller's wait is per response stream even on a multiplexed HTTP/2 connection.
type idleReadBody struct {
	io.ReadCloser
	timeout  time.Duration
	cancel   context.CancelFunc
	timer    IdleTimer
	newTimer func(time.Duration, func()) IdleTimer
	expired  chan struct{}
}

func (in Request) boundResponseReads(resp *http.Response, timeout time.Duration, cancel context.CancelFunc) {
	if in.StreamBody == nil {
		return
	}
	newTimer := in.NewIdleTimer
	if newTimer == nil {
		newTimer = func(d time.Duration, expire func()) IdleTimer { return time.AfterFunc(d, expire) }
	}
	resp.Body = &idleReadBody{ReadCloser: resp.Body, timeout: timeout, cancel: cancel, newTimer: newTimer}
}

func (b *idleReadBody) Read(p []byte) (int, error) {
	if b.timer == nil {
		b.expired = make(chan struct{})
		b.timer = b.newTimer(b.timeout, func() { b.cancel(); close(b.expired) })
	} else {
		select {
		case <-b.expired:
			return 0, context.DeadlineExceeded
		default:
		}
		b.timer.Reset(b.timeout)
	}
	n, err := b.ReadCloser.Read(p)
	if !b.timer.Stop() {
		// Wait for the expiry callback before returning so it cannot cancel a later read.
		<-b.expired
		return n, context.DeadlineExceeded
	}
	return n, err
}

func (in Request) streamResponse(resp *http.Response, method, finalURL string, hops []Hop, limit int64) (Response, error) {
	head := ResponseHead{Status: resp.StatusCode, StatusLine: statusLine(resp), Headers: collectResponseHeaders(resp.Header, in.WireHeaders, in.PreserveHeaderValues), FinalURL: finalURL, Redirects: hops}
	result := Response{Status: head.Status, StatusLine: head.StatusLine, Headers: head.Headers, Redirects: hops, FinalURL: finalURL, ContentType: resp.Header.Get("Content-Type")}
	if method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified || in.DiscardBody {
		result.BodyComplete = true
		return result, in.StreamBody(head, http.NoBody)
	}
	if resp.ContentLength > limit {
		return result, &BodyTooLargeError{Limit: limit}
	}
	hasher := sha256.New()
	wire := LimitBody(resp.Body, limit)
	decoded, err := DecodeContent(head.Headers, io.TeeReader(wire, hasher), limit)
	if err != nil {
		return result, err
	}
	defer func() { _ = decoded.Close() }()
	body := LimitBody(decoded, limit)
	callbackErr := in.StreamBody(head, body)
	result.BodyObserved = true
	result.BodyComplete = errors.Is(body.end, io.EOF)
	result.Bytes = wire.n
	result.SHA256 = hex.EncodeToString(hasher.Sum(nil))
	if err := wire.Err(); err != nil {
		var oversized *BodyTooLargeError
		if errors.As(err, &oversized) {
			return result, err
		}
		return result, &TransferError{Err: err}
	}
	if err := body.Err(); err != nil {
		return result, err
	}
	return result, callbackErr
}

// LimitedBody delivers at most limit bytes. One private probe distinguishes an
// exactly full reader from a longer one.
type LimitedBody struct {
	r        io.Reader
	limit, n int64
	end      error
}

func LimitBody(r io.Reader, limit int64) *LimitedBody { return &LimitedBody{r: r, limit: limit} }

func (b *LimitedBody) Err() error {
	if errors.Is(b.end, io.EOF) {
		return nil
	}
	return b.end
}

func (b *LimitedBody) Read(p []byte) (int, error) {
	if b.end != nil || len(p) == 0 {
		return 0, b.end
	}
	remaining := b.limit - b.n
	if remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			err = &BodyTooLargeError{Limit: b.limit}
		}
		b.end = err
		return 0, err
	}
	n, err := b.r.Read(p[:min(int64(len(p)), remaining)])
	b.n += int64(n)
	b.end = err
	return n, err
}
