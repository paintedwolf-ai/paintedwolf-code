package curl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// writeFailed is curl's exit for output it could not write.
const writeFailed = 23

// curlFailure is an ordinary curl exit the program may handle.
type curlFailure struct {
	code    int
	message string
	cause   error
}

func (f *curlFailure) Error() string { return fmt.Sprintf("curl: (%d) %s", f.code, f.message) }
func (f *curlFailure) Unwrap() error { return f.cause }

// effect is what this run did at its servers. An answer that arrived stays an
// effect whatever fails afterwards; a failed exchange follows the shared rule;
// without either nothing was sent.
func (inv *invocation) effect(err error) toolcontract.EffectCertainty {
	if inv.exchange != nil {
		return toolcontract.EffectCompleted
	}
	return outboundhttp.EffectCertainty(err)
}

// classify names a failure as curl does. Once the answer has arrived, all that
// is left to do is to write it.
func (inv *invocation) classify(err error) *curlFailure {
	var failure *curlFailure
	if errors.As(err, &failure) {
		return failure
	}
	if inv.exchange != nil {
		return &curlFailure{code: writeFailed, message: "Failure writing output to destination"}
	}
	return describe(err)
}

// describe maps the owner's exchange facts to curl's exit codes: 2 failed
// before a request started, 6 DNS, 7 connect, 18 partial body, 28 timeout, 47
// redirects, 52 no reply, 56 receive failure (including a peer's TLS alert, such
// as a refused client certificate), 60 peer certificate verification, 63 size
// ceiling.
func describe(cause error) *curlFailure {
	var transport *httpaction.TransportFailure
	if errors.As(cause, &transport) {
		cause = transport.Cause
	}
	var exchange *outboundhttp.ExchangeError
	started := errors.As(cause, &exchange) && exchange.RequestsStarted > 0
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
	switch {
	case errors.As(cause, &dns):
		return &curlFailure{code: 6, message: "Could not resolve host: " + dns.Name}
	case dial && timeout:
		return &curlFailure{code: 28, message: "Connection timed out"}
	case dial:
		return &curlFailure{code: 7, message: "Failed to connect"}
	case errors.As(cause, &tlsFault):
		return &curlFailure{code: 60, message: "SSL certificate problem: " + tlsFault.Reason}
	case errors.As(cause, &redirect) && redirect.LimitExceeded:
		return &curlFailure{code: 47, message: "Maximum redirects followed"}
	case errors.As(cause, &oversized):
		return &curlFailure{code: 63, message: "Maximum file size exceeded"}
	case errors.As(cause, &partial):
		return &curlFailure{code: 18, message: "Transferred a partial file"}
	case timeout:
		return &curlFailure{code: 28, message: "Operation timed out"}
	case alert:
		return &curlFailure{code: 56, message: "Failure when receiving data from the peer: " + op.Error()}
	case started && exchange.ResponsesReceived == 0:
		return &curlFailure{code: 52, message: "Empty reply from server"}
	case !started:
		return &curlFailure{code: 2, message: "Failed initialization"}
	}
	return &curlFailure{code: 56, message: "Failure when receiving data from the peer"}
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
			return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: inv.effect(nil),
				Evidence: inv.evidence()}, nil
		}
		return inv.failure(err)
	}
	result, err := inv.failure(err)
	_ = inv.writeOut(result.Status)
	return result, err
}

// failure settles an unsuccessful run as a host refusal or curl's exit.
func (inv *invocation) failure(err error) (toolcontract.ProducerResult, error) {
	var hopRefusal *httpaction.HopRefusal
	if _, denied := egressgate.Denied(inv.ctx); denied || errors.As(err, &hopRefusal) || (errors.Is(err, context.Canceled) && inv.effect(err) != toolcontract.EffectUnknown) {
		return inv.refused(err, 7)
	}
	var transport *httpaction.TransportFailure
	var failure *curlFailure
	var exchange *outboundhttp.ExchangeError
	var settlement *httpaction.ResponseSettlementError
	if !errors.As(err, &transport) && !errors.As(err, &failure) && (!errors.As(err, &exchange) || errors.As(err, &settlement)) {
		var pathErr *projectpaths.PathError
		if toolrejection.AsToolReject(err) != nil || errors.As(err, &pathErr) {
			return inv.refused(err, 2)
		}
	}
	failure = inv.classify(err)
	if !inv.opts.silent || inv.opts.showError {
		_, _ = fmt.Fprintf(inv.stderr, "curl: (%d) %s\n", failure.code, inv.jarOutput.Text(failure.message))
	}
	terminal := toolcontract.ProducerFailed
	if errors.Is(err, context.Canceled) {
		terminal = toolcontract.ProducerInterrupted
	}
	certainty := inv.effect(err)
	// --silent keeps a failed transfer quiet; a file that was not written is
	// still reported.
	if inv.opts.silent && !inv.opts.showError && failure.code != writeFailed {
		err = &commandprogram.QuietFailure{Err: err}
	}
	return toolcontract.ProducerResult{Status: failure.code, Terminal: terminal, EffectCertainty: certainty, Evidence: inv.evidence()}, err
}

func (inv *invocation) refused(err error, code int) (toolcontract.ProducerResult, error) {
	stop, subject := policycode.CommandOperandInvalid, inv.opts.url
	if reject := toolrejection.AsToolReject(err); reject != nil {
		stop = reject.Code
		if path, ok := reject.Data["path"].(string); ok && path != "" {
			subject = path
		}
	}
	var pathErr *projectpaths.PathError
	if errors.As(err, &pathErr) {
		stop, subject = pathErr.Code, pathErr.Operand
		if toolrejection.AsToolReject(err) == nil {
			facts := pathErr.Facts()
			facts["command"] = "curl"
			err = errors.Join(err, &toolrejection.ToolReject{Code: pathErr.Code, Data: facts})
		}
	}
	certainty := inv.effect(err)
	var ev toolcontract.OperationEvidence
	if certainty != toolcontract.EffectNone {
		ev = inv.evidence()
	}
	if errors.Is(err, context.Canceled) {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: certainty, Evidence: ev}, err
	}
	_, _ = fmt.Fprintf(inv.stderr, "curl: %s [%s]\n", subject, stop)
	return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerRefused, StopCode: stop, EffectCertainty: certainty, Evidence: ev}, err
}

// evidence names the owner and the sent, received and emitted body
// identities.
func (inv *invocation) evidence() toolcontract.OperationEvidence {
	evidence := toolcontract.OperationEvidence{Owner: "outbound_http", Kind: "http_exchange"}
	var refs []string
	if inv.transfer.SentSHA256 != "" {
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
