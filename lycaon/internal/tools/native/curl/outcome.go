package curl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// curlFailure is an ordinary curl exit: an HTTP or transport outcome the
// program may handle, with the effect certainty the owner's facts establish.
type curlFailure struct {
	code      int
	message   string
	certainty toolcontract.EffectCertainty
	cause     error
}

func (f *curlFailure) Error() string { return fmt.Sprintf("curl: (%d) %s", f.code, f.message) }
func (f *curlFailure) Unwrap() error { return f.cause }

// TransportOutcome classifies a failed exchange as curl's exit status and the
// producer outcome a program child settles with. A request that may have
// reached the server without a response is an unknown effect: it is reported,
// never replayed, and program recovery sends no retry.
func TransportOutcome(err error) (int, toolcontract.ProducerResult) {
	f := classify(err)
	terminal := toolcontract.ProducerFailed
	if errors.Is(err, context.Canceled) {
		terminal = toolcontract.ProducerInterrupted
	}
	return f.code, toolcontract.ProducerResult{Status: f.code, Terminal: terminal, EffectCertainty: f.certainty}
}

// classify maps the owner's exchange facts to curl's exit codes: 6 DNS,
// 7 connect, 18 partial body, 28 timeout, 47 redirects, 52 no reply, 56
// receive failure (including a peer's TLS alert, such as a refused client
// certificate), 60 peer certificate verification, 63 size ceiling.
func classify(err error) *curlFailure {
	var failure *curlFailure
	if errors.As(err, &failure) {
		return failure
	}
	cause := err
	var transport *httpaction.TransportFailure
	if errors.As(err, &transport) {
		cause = transport.Cause
	}
	var exchange *outboundhttp.ExchangeError
	started, received := false, false
	if errors.As(cause, &exchange) {
		started, received = exchange.RequestsStarted > 0, exchange.ResponsesReceived > 0
	}
	var dns *net.DNSError
	var op *net.OpError
	var tlsFault *outboundhttp.TLSFault
	var redirect *outboundhttp.RedirectError
	var oversized *outboundhttp.BodyTooLargeError
	var partial *outboundhttp.TransferError
	dial := errors.As(cause, &op) && op.Op == "dial"
	// crypto/tls reports a peer's alert as the "remote error" operation.
	alert := op != nil && op.Op == "remote error"
	timeout := errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, os.ErrDeadlineExceeded) || isTimeout(cause)
	// After the first byte of a hop may have left, the outcome is unknown until
	// that hop's response arrives; completed earlier redirect hops remain completed.
	unsent := toolcontract.NoEffect
	if received {
		unsent = toolcontract.EffectCompleted
	}
	afterSend := toolcontract.EffectUnknown
	if received && (exchange == nil || exchange.RequestsStarted <= exchange.ResponsesReceived) {
		afterSend = toolcontract.EffectCompleted
	}
	switch {
	case errors.As(cause, &dns):
		return &curlFailure{code: 6, message: "Could not resolve host: " + dns.Name, certainty: unsent, cause: err}
	case dial && timeout:
		return &curlFailure{code: 28, message: "Connection timed out", certainty: unsent, cause: err}
	case dial:
		return &curlFailure{code: 7, message: "Failed to connect", certainty: unsent, cause: err}
	case errors.As(cause, &tlsFault):
		return &curlFailure{code: 60, message: "SSL certificate problem: " + tlsFault.Reason, certainty: unsent, cause: err}
	case errors.As(cause, &redirect) && redirect.LimitExceeded:
		return &curlFailure{code: 47, message: "Maximum redirects followed", certainty: afterSend, cause: err}
	case errors.As(cause, &oversized):
		return &curlFailure{code: 63, message: "Maximum file size exceeded", certainty: toolcontract.EffectCompleted, cause: err}
	case errors.As(cause, &partial):
		return &curlFailure{code: 18, message: "Transferred a partial file", certainty: toolcontract.EffectCompleted, cause: err}
	case timeout:
		return &curlFailure{code: 28, message: "Operation timed out", certainty: afterSend, cause: err}
	case alert:
		return &curlFailure{code: 56, message: "Failure when receiving data from the peer: " + op.Error(), certainty: afterSend, cause: err}
	case started && !received:
		return &curlFailure{code: 52, message: "Empty reply from server", certainty: toolcontract.EffectUnknown, cause: err}
	case !started:
		return &curlFailure{code: 7, message: "Failed to connect", certainty: unsent, cause: err}
	}
	return &curlFailure{code: 56, message: "Failure when receiving data from the peer", certainty: afterSend, cause: err}
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// settle turns the run into curl's producer outcome. A host egress denial,
// owner refusal or invalid form stops the program with the owner's code; a
// transport or --fail outcome is curl's ordinary exit status.
func (inv *invocation) settle(err error) (toolcontract.ProducerResult, error) {
	if err == nil {
		if err = inv.writeOut(0); err == nil {
			return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted,
				Evidence: inv.evidence()}, nil
		}
		return inv.failure(err)
	}
	result, err := inv.failure(err)
	_ = inv.writeOut(result.Status)
	return result, err
}

func preWireFailure(err error) bool {
	var dns *net.DNSError
	var op *net.OpError
	var tlsFault *outboundhttp.TLSFault
	if errors.As(err, &dns) || errors.As(err, &tlsFault) {
		return true
	}
	return errors.As(err, &op) && op.Op == "dial"
}

func exchangeCertainty(err error) toolcontract.EffectCertainty {
	var exchange *outboundhttp.ExchangeError
	if !errors.As(err, &exchange) || exchange.RequestsStarted <= 0 {
		return toolcontract.NoEffect
	}
	if exchange.RequestsStarted > exchange.ResponsesReceived {
		if preWireFailure(err) {
			if exchange.ResponsesReceived > 0 {
				return toolcontract.EffectCompleted
			}
			return toolcontract.NoEffect
		}
		return toolcontract.EffectUnknown
	}
	if exchange.ResponsesReceived > 0 {
		return toolcontract.EffectCompleted
	}
	return toolcontract.NoEffect
}

// failure settles an unsuccessful run as a host refusal or curl's exit.
func (inv *invocation) failure(err error) (toolcontract.ProducerResult, error) {
	if _, denied := egressgate.Denied(inv.ctx); denied || (errors.Is(err, context.Canceled) && exchangeCertainty(err) != toolcontract.EffectUnknown) {
		return inv.refused(err, 7)
	}
	var redirect *outboundhttp.RedirectError
	if errors.As(err, &redirect) && redirect.ProtectedLocation {
		return inv.refused(err, 7)
	}
	var transport *httpaction.TransportFailure
	var failure *curlFailure
	if !errors.As(err, &transport) && !errors.As(err, &failure) {
		var pathErr *projectpaths.PathError
		if toolrejection.AsToolReject(err) != nil || errors.As(err, &pathErr) {
			return inv.refused(err, 2)
		}
	}
	var dns *net.DNSError
	if transport != nil && transport.Reject != nil && (transport.Reject.Code == "HTTP_REQUEST_HOST_DENIED" || transport.Reject.Code == isolation.CodeTryLoopbackConnect || transport.Reject.Code == httpaction.CookieJarFailedCode || transport.Reject.Code == httpaction.TokenJarFailedCode || transport.Reject.Code == httpaction.CookieNotHeldCode || transport.Reject.Code == toolrejection.OutboundSecretDeniedCode || transport.Reject.Code == toolrejection.OutboundSecretScreenFailedCode || toolrejection.IsSecretCapabilityCode(transport.Reject.Code)) && !errors.As(err, &dns) {
		return inv.refused(err, 7)
	}
	code, result := TransportOutcome(err)
	if failure == nil || failure.message == "" {
		failure = classify(err)
	}
	if !inv.opts.silent || inv.opts.showError {
		_, _ = fmt.Fprintf(inv.stderr, "curl: (%d) %s\n", code, inv.jarOutput.Text(failure.message))
	}
	result.Evidence = inv.evidence()
	return result, err
}

func (inv *invocation) refused(err error, code int) (toolcontract.ProducerResult, error) {
	stop := "COMMAND_OPERAND_INVALID"
	if reject := toolrejection.AsToolReject(err); reject != nil {
		stop = reject.Code
	}
	var pathErr *projectpaths.PathError
	if errors.As(err, &pathErr) {
		stop = pathErr.Code
		if toolrejection.AsToolReject(err) == nil {
			reason := pathErr.Error()
			if pathErr.Cause != nil {
				reason = pathErr.Cause.Error()
			}
			err = errors.Join(err, &toolrejection.ToolReject{Code: pathErr.Code, Data: map[string]any{
				"command": "curl", "path": pathErr.Operand, "reason": reason,
				"limit_id": pathErr.LimitID, "maximum": pathErr.Maximum, "observed": pathErr.Observed, "resource_unit": pathErr.ResourceUnit,
			}})
		}
	}
	certainty := exchangeCertainty(err)
	if certainty == toolcontract.NoEffect && inv.exchange != nil {
		certainty = toolcontract.EffectCompleted
	}
	var ev toolcontract.OperationEvidence
	if certainty != toolcontract.NoEffect {
		ev = inv.evidence()
	}
	if errors.Is(err, context.Canceled) {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: certainty, Evidence: ev}, err
	}
	_, _ = fmt.Fprintf(inv.stderr, "curl: %s [%s]\n", inv.opts.url, stop)
	return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerRefused, StopCode: stop, EffectCertainty: certainty, Evidence: ev}, err
}

// evidence names the owner and the sent, received and emitted body
// identities.
func (inv *invocation) evidence() toolcontract.OperationEvidence {
	evidence := toolcontract.OperationEvidence{Owner: "outbound_http", Kind: "http_exchange"}
	var refs []string
	if inv.transfer.SentBytes > 0 {
		refs = append(refs, "sent:sha256:"+inv.transfer.SentSHA256)
	}
	if inv.transfer.ReceivedSHA256 != "" {
		refs = append(refs, "received:sha256:"+inv.transfer.ReceivedSHA256, "emitted:sha256:"+inv.transfer.EmittedSHA256)
	}
	if ex := inv.exchange; ex != nil {
		for _, receipt := range ex.RedactionReceipts {
			refs = append(refs, "redaction_receipt:"+receipt)
		}
		if ex.CookieJarRef != "" {
			refs = append(refs, "cookie_jar:"+ex.CookieJarRef)
		}
		if ex.TokenJarRef != "" {
			refs = append(refs, "token_jar:"+ex.TokenJarRef)
		}
	}
	evidence.EvidenceRef = strings.Join(refs, " ")
	return evidence
}
