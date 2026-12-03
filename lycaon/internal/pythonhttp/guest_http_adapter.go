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

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

var errClosedByGuest = errors.New("guest closed response")

var ErrStreamHandleNotFound = errors.New("guest HTTP stream handle not found")

type GuestHTTPRequest struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	OversizedBody bool              `json:"oversized_body,omitempty"`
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
	Timeout        bool                              `json:"timeout,omitempty"`
	DecodingError  bool                              `json:"decoding_error,omitempty"`
	Error          string                            `json:"error,omitempty"`
}

type GuestHTTPStreamChunk struct {
	DataBase64     string `json:"data_base64,omitempty"`
	EOF            bool   `json:"eof,omitempty"`
	PartialFailure bool   `json:"partial_failure,omitempty"`
	Timeout        bool   `json:"timeout,omitempty"`
	DecodingError  bool   `json:"decoding_error,omitempty"`
	Error          string `json:"error,omitempty"`
}

type HTTPAuthority struct {
	EchoScreen                 *secretcap.EchoScreen
	ReviewLoopback             httpaction.ReviewLoopbackPort
	NewIdleTimer               outboundhttp.IdleTimerFactory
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
	authority.Tool.Local.PortReviews = &tools.InvocationPortReviews{ExecutionID: execID}
	if authority.EchoScreen == nil {
		authority.EchoScreen = &secretcap.EchoScreen{}
	}
	return &GuestHTTPAdapter{authority: authority, executionID: execID, callID: callID, observer: observer, evidence: evidence, latch: latch, streams: make(map[string]*guestStreamHandle)}
}

func (a *GuestHTTPAdapter) HandleJSON(ctx context.Context, raw []byte) (result []byte, err error) {
	id := fmt.Sprintf("http-%s-%d", a.executionID, a.seq.Add(1))
	defer func() {
		if err != nil {
			a.latch.Trigger(httpStop(id, err))
		}
	}()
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
	dec, err := a.observer.Admit(ctx, pythonruntime.ReachedOperation{ExecutionID: a.executionID, OperationID: id, Family: pythonruntime.EffectHTTP, Operation: "http.request", Target: pythonruntime.CanonicalTarget{Namespace: "http", RootID: target.Host, RelPath: target.EscapedPath()}, Args: map[string]any{"method": req.Method}})
	if err != nil {
		return nil, err
	}
	if dec.Kind != pythonruntime.DecisionAllow {
		if dec.Stop != nil {
			a.latch.Trigger(*dec.Stop)
		}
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
	exchangeCtx, cancel := context.WithCancelCause(ctx)
	h := &guestStreamHandle{pulls: make(chan guestPull), cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	a.streams[id] = h
	a.mu.Unlock()
	go a.exchange(exchangeCtx, id, req, limit, h, head)
	select {
	case res := <-head:
		if res.StreamHandleID == "" {
			a.closeStream(id, context.Canceled)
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
	opts := httpaction.ExchangeOptions{MaxBodyBytes: limit, NewIdleTimer: a.authority.NewIdleTimer, RedirectLimit: outboundhttp.MaxRedirectLimit, TLS: a.authority.TLS, WireHeaders: true, PreserveHeaderValues: true, ReviewLoopback: a.authority.ReviewLoopback}
	opts.StreamBody = func(native outboundhttp.ResponseHead, body io.Reader) error {
		started = true
		requestTarget = a.referenceURL(evidenceURL(native.FinalURL))
		res := a.responseHead(id, native)
		head <- res
		return h.serve(ctx, body, requestTarget)
	}
	tc := a.authority.Tool
	tool := tc.Invocation.EntryTool
	if tool == "" {
		tool = tc.Invocation.ToolName
	}
	if tool == "" {
		tool = "python"
	}
	description := "Python HTTP request"
	switch method := strings.ToUpper(req.Method); method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		description = "Python HTTP " + method
	}
	ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{
		SessionID: tc.Identity.SessionID, RootSessionID: tc.ChatSessionID(), ProjectID: tc.Identity.ProjectID,
		ProjectDir: tc.ActiveRootPath(), ToolCallID: tc.Identity.ToolCallID, ActionID: a.executionID,
		Image: "python", ToolName: tool, CommandLine: description,
	})
	ex, err := a.performPrepared(ctx, req, opts)
	rec := pythonadmission.HTTPRecord{Decision: pythonruntime.DecisionAllow, ExecutionID: a.executionID, OperationID: id, CallID: a.callID, Method: req.Method, URL: a.referenceURL(evidenceURL(req.URL)), FinalURL: a.referenceURL(evidenceURL(ex.FinalURL)), Redirects: a.evidenceRedirects(ex.Redirects), Status: ex.Response.Status, BytesSent: ex.Response.BodyBytesSent, BytesReceived: ex.Response.Bytes, BodyComplete: ex.Response.BodyComplete}
	res := GuestHTTPResponse{}
	if err != nil {
		rec.Error = guestTransferErrorAt(err, requestTarget)
		res.Error = rec.Error
		var decoding *outboundhttp.DecodingError
		res.Timeout = errors.Is(err, context.DeadlineExceeded)
		res.DecodingError = !res.Timeout && errors.As(err, &decoding)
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
		if transport == nil {
			stop := httpStop(id, err)
			rec.Decision = pythonruntime.DecisionStop
			rec.StopCode = stop.Code
			if n := len(rec.Redirects); n > 0 && progress != nil && n >= progress.RequestsStarted {
				rec.Redirects[n-1].Admitted = false
				rec.Redirects[n-1].StopCode = rec.StopCode
			}
			if reject := toolrejection.AsToolReject(err); reject != nil && (reject.ProtectedRedirect != nil || toolrejection.IsSecretCapabilityCode(reject.Code)) {
				destination := rec.URL
				if n := len(rec.Redirects); n > 0 {
					destination = rec.Redirects[n-1].ToURL
				}
				stop.Reason = strings.TrimSpace(stop.Reason + " " + destination)
			}
			a.latch.Trigger(stop)
		}
		if transport != nil && started && errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errClosedByGuest) {
			rec.ClosedByGuest = true
			rec.Error = ""
			err = nil
		} else {
			rec.PartialFailure = started || rec.BytesSent > 0 || rec.Status > 0
		}
	}
	h.wireBytes = rec.BytesReceived
	a.evidence.RecordHTTP(rec)
	a.observer.RecordOutcome(ctx, id, pythonruntime.OperationOutcome{Succeeded: err == nil, BytesTransferred: rec.BytesSent + rec.BytesReceived, Error: rec.Error})
	if !started {
		head <- res
	}
}

// httpStop admits only host-authored fields to the guest's terminal record.
func httpStop(id string, err error) pythonruntime.TerminalStop {
	stop := pythonruntime.TerminalStop{OperationID: id, Code: pythonruntime.StopEffectNotAllowed, Reason: "Host refused the HTTP request"}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		stop.Code = pythonruntime.StopCode(reject.Code)
		stop.SecretRequestPosition = reject.SecretRequestPosition
		if redirect := reject.ProtectedRedirect; redirect != nil {
			stop.Redirects = redirect.Hops
			stop.RedirectSecretReferences = redirect.References
		}
		stop.Reason = reject.Code
		facts, valid := reject.HTTPFacts()
		if valid {
			stop.Port, stop.ControlledHeader = facts.Port, facts.ControlledHeader
		} else {
			stop.Reason = "Host refused the request with invalid HTTP refusal details"
		}
		if valid && reject.Code == "TOOL_ARGS_INVALID" {
			stop.Reason = "The prepared request failed native HTTP argument validation"
			if facts.BodyReason != "" {
				stop.Reason = facts.BodyReason
			}
		}
	} else if errors.Is(err, context.Canceled) {
		stop.Code = pythonruntime.StopCancelled
		stop.Reason = "HTTP request cancelled"
	}
	return stop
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
			a.closeStream(id, context.Canceled)
		}
		return json.Marshal(chunk)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *GuestHTTPAdapter) CloseStream(id string) int64 {
	return a.closeStream(id, errClosedByGuest)
}

func (a *GuestHTTPAdapter) closeStream(id string, cause error) int64 {
	a.mu.Lock()
	h := a.streams[id]
	delete(a.streams, id)
	a.mu.Unlock()
	if h != nil {
		h.cancel(cause)
		<-h.done
		return h.wireBytes
	}
	return 0
}

func (a *GuestHTTPAdapter) CloseAll() {
	a.mu.Lock()
	ids := make([]string, 0, len(a.streams))
	for id := range a.streams {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for _, id := range ids {
		a.closeStream(id, context.Canceled)
	}
	confine.ForgetEgressAction(a.authority.Tool.Identity.SessionID, a.executionID)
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
