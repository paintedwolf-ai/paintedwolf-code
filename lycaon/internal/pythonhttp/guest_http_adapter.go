package pythonhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

var ErrStreamHandleNotFound = errors.New("guest HTTP stream handle not found")

type GuestHTTPRequest struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	BodyBase64    string            `json:"body_base64"`
	TimeoutMillis int64             `json:"timeout_ms"`
	Stream        bool              `json:"stream"`
	Redirects     string            `json:"redirects"`
}

type GuestHTTPResponse struct {
	StatusCode     int                               `json:"status_code,omitempty"`
	Headers        map[string]string                 `json:"headers,omitempty"`
	FinalURL       string                            `json:"final_url,omitempty"`
	Redirects      []pythonadmission.HTTPRedirectHop `json:"redirects,omitempty"`
	StreamHandleID string                            `json:"stream_handle_id,omitempty"`
	DecodingError  bool                              `json:"decoding_error,omitempty"`
	Error          string                            `json:"error,omitempty"`
}

type GuestHTTPStreamChunk struct {
	DataBase64     string `json:"data_base64,omitempty"`
	EOF            bool   `json:"eof,omitempty"`
	PartialFailure bool   `json:"partial_failure,omitempty"`
	DecodingError  bool   `json:"decoding_error,omitempty"`
	Error          string `json:"error,omitempty"`
}

type HTTPAuthority struct {
	EchoScreen                 *secretcap.EchoScreen
	ReviewLoopback             httpaction.ReviewLoopbackPort
	Deps                       httpaction.Deps
	Tool                       tools.ToolContext
	TLS                        *outboundhttp.ClientTLS
	BufferedLimit, StreamLimit int64
}

type GuestHTTPAdapter struct {
	authority           HTTPAuthority
	executionID, callID string
	observer            pythonruntime.OperationObserver
	evidence            pythonadmission.EvidenceSink
	latch               *pythonruntime.StopLatch
	seq                 atomic.Uint64
	mu                  sync.Mutex
	streams             map[string]*guestStreamHandle
}

func NewGuestHTTPAdapter(authority HTTPAuthority, execID, callID string, observer pythonruntime.OperationObserver, evidence pythonadmission.EvidenceSink, latch *pythonruntime.StopLatch) *GuestHTTPAdapter {
	if authority.EchoScreen == nil {
		authority.EchoScreen = &secretcap.EchoScreen{}
	}
	return &GuestHTTPAdapter{authority: authority, executionID: execID, callID: callID, observer: observer, evidence: evidence, latch: latch, streams: make(map[string]*guestStreamHandle)}
}

func (a *GuestHTTPAdapter) HandleJSON(ctx context.Context, raw []byte) ([]byte, error) {
	var req GuestHTTPRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, errors.New("invalid prepared HTTP request")
	}
	target, err := url.Parse(req.URL)
	if err != nil && urlHoldsReference(req.URL) {
		// Retain the attempted admission before prepareGuestRequest returns
		// the position-bearing refusal. Never dispatch the repaired URL.
		if recorded := outboundhttp.RecordURL(req.URL); recorded != "" {
			target, err = url.Parse(recorded)
		}
	}
	if err != nil {
		return nil, errors.New("invalid prepared request URL")
	}
	id := fmt.Sprintf("http-%s-%d", a.executionID, a.seq.Add(1))
	dec, err := a.observer.Admit(ctx, pythonruntime.ReachedOperation{ExecutionID: a.executionID, OperationID: id, Family: pythonruntime.EffectHTTP, Operation: "http.request", Target: pythonruntime.CanonicalTarget{Namespace: "http", RootID: target.Host, RelPath: target.EscapedPath()}, Args: map[string]any{"method": req.Method}})
	if err != nil {
		return nil, err
	}
	if dec.Kind != pythonruntime.DecisionAllow {
		return nil, fmt.Errorf("HTTP admission refused %s", a.referenceURL(evidenceURL(req.URL)))
	}
	limit := a.authority.BufferedLimit
	if req.Stream {
		limit = a.authority.StreamLimit
	}
	if limit <= 0 || a.authority.Deps.Boundary == nil {
		return nil, errors.New("native HTTP owner unavailable")
	}
	head := make(chan GuestHTTPResponse, 1)
	exchangeCtx, cancel := context.WithCancel(ctx)
	h := &guestStreamHandle{pulls: make(chan guestPull), cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	a.streams[id] = h
	a.mu.Unlock()
	go a.exchange(exchangeCtx, id, req, limit, h, head)
	select {
	case res := <-head:
		if res.StreamHandleID == "" {
			_ = a.CloseStream(id)
		}
		return json.Marshal(res)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *GuestHTTPAdapter) exchange(ctx context.Context, id string, req GuestHTTPRequest, limit int64, h *guestStreamHandle, head chan<- GuestHTTPResponse) {
	defer close(h.done)
	started := false
	requestTarget := a.referenceURL(evidenceURL(req.URL))
	opts := httpaction.ExchangeOptions{MaxBodyBytes: limit, TLS: a.authority.TLS, WireHeaders: true, PreserveHeaderValues: true, ReviewLoopback: a.authority.ReviewLoopback}
	opts.StreamBody = func(native outboundhttp.ResponseHead, body io.Reader) error {
		started = true
		requestTarget = a.referenceURL(evidenceURL(native.FinalURL))
		res := a.responseHead(id, native)
		head <- res
		return h.serve(ctx, body, requestTarget)
	}
	ex, err := a.performPrepared(ctx, req, opts)
	rec := pythonadmission.HTTPRecord{Decision: pythonruntime.DecisionAllow, ExecutionID: a.executionID, OperationID: id, CallID: a.callID, Method: req.Method, URL: a.referenceURL(evidenceURL(req.URL)), FinalURL: a.referenceURL(evidenceURL(ex.FinalURL)), Redirects: a.evidenceRedirects(ex.Redirects), Status: ex.Response.Status, BytesSent: ex.Response.BodyBytesSent, BytesReceived: ex.Response.Bytes, BodyComplete: ex.Response.BodyComplete}
	res := GuestHTTPResponse{}
	if err != nil {
		rec.Error = guestTransferErrorAt(err, requestTarget)
		res.Error = rec.Error
		var decoding *outboundhttp.DecodingError
		res.DecodingError = errors.As(err, &decoding)
		var transport *httpaction.TransportFailure
		if errors.As(err, &transport) {
			rec.BytesReceived = transport.ResponseBytes
			rec.BodyComplete = transport.BodyComplete
		}
		var progress *outboundhttp.ExchangeError
		if errors.As(err, &progress) {
			rec.BytesSent = progress.SentBodyBytes
			rec.Status = progress.LastStatus
			rec.Redirects = a.evidenceRedirects(progress.Redirects)
		}
		var redirect *outboundhttp.RedirectError
		if errors.As(err, &redirect) && len(redirect.Hops) > 0 {
			rec.Redirects = a.evidenceRedirects(redirect.Hops)
			if progress != nil && len(rec.Redirects) >= progress.RequestsStarted {
				rec.Redirects[len(rec.Redirects)-1].Admitted = false
			}
		}
		reject := toolrejection.AsToolReject(err)
		if reject != nil && transport == nil {
			rec.Decision = pythonruntime.DecisionStop
			rec.StopCode = pythonruntime.StopCode(reject.Code)
			if n := len(rec.Redirects); n > 0 && progress != nil && n >= progress.RequestsStarted {
				rec.Redirects[n-1].Admitted = false
				rec.Redirects[n-1].StopCode = rec.StopCode
			}
			var refs []string
			var hops []any
			if redirect := reject.ProtectedRedirect; redirect != nil {
				hops, refs = redirect.Hops, redirect.References
			}
			destination := rec.URL
			if len(rec.Redirects) > 0 {
				destination = rec.Redirects[len(rec.Redirects)-1].ToURL
			}
			reason := strings.TrimSpace(reject.Code + " " + destination)
			a.latch.Trigger(pythonruntime.TerminalStop{Port: reject.LoopbackPort, ControlledHeader: reject.ControlledHeader, Redirects: hops, OperationID: id, Code: pythonruntime.StopCode(reject.Code), Reason: reason, SecretRequestPosition: reject.SecretRequestPosition, RedirectSecretReferences: refs})
		}
		rec.PartialFailure = started || rec.BytesSent > 0 || rec.Status > 0
	}
	a.evidence.RecordHTTP(rec)
	a.observer.RecordOutcome(ctx, id, pythonruntime.OperationOutcome{Succeeded: err == nil, BytesTransferred: rec.BytesSent + rec.BytesReceived, Error: rec.Error})
	if !started {
		head <- res
	}
}

func (a *GuestHTTPAdapter) redirectHistory(hops []outboundhttp.Hop) []pythonadmission.HTTPRedirectHop {
	var history []pythonadmission.HTTPRedirectHop
	for _, hop := range hops {
		history = append(history, pythonadmission.HTTPRedirectHop{RedirectSecretReferences: hop.RedirectSecretReferences, FromURL: a.referenceURL(hop.URL), ToURL: a.referenceURL(hop.Location), StatusCode: hop.Status, Admitted: true})
	}
	return history
}

func (a *GuestHTTPAdapter) ReadStreamChunk(ctx context.Context, id string, size int) ([]byte, error) {
	a.mu.Lock()
	h := a.streams[id]
	a.mu.Unlock()
	if h == nil {
		return nil, ErrStreamHandleNotFound
	}
	if size <= 0 || size > 32768 {
		size = 32768
	}
	pull := guestPull{size: size, reply: make(chan GuestHTTPStreamChunk, 1)}
	select {
	case h.pulls <- pull:
	case <-h.done:
		return nil, ErrStreamHandleNotFound
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case chunk := <-pull.reply:
		if chunk.EOF || chunk.Error != "" {
			<-h.done
			_ = a.CloseStream(id)
		}
		return json.Marshal(chunk)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *GuestHTTPAdapter) CloseStream(id string) error {
	a.mu.Lock()
	h := a.streams[id]
	delete(a.streams, id)
	a.mu.Unlock()
	if h != nil {
		h.cancel()
		<-h.done
	}
	return nil
}

func (a *GuestHTTPAdapter) CloseAll() {
	a.mu.Lock()
	ids := make([]string, 0, len(a.streams))
	for id := range a.streams {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for _, id := range ids {
		_ = a.CloseStream(id)
	}
}

func evidenceURL(text string) string {
	return outboundhttp.RecordURL(text)
}

func (a *GuestHTTPAdapter) evidenceRedirects(hops []outboundhttp.Hop) []pythonadmission.HTTPRedirectHop {
	history := a.redirectHistory(hops)
	for i := range history {
		history[i].FromURL = evidenceURL(history[i].FromURL)
		history[i].ToURL = evidenceURL(history[i].ToURL)
	}
	return history
}
