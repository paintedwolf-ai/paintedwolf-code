package curl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
)

// Transfer is one completed exchange's identity: the request body as sent
// over all its requests, with its digest if one carried all of it,
// the bytes the server sent and the response body handed downstream, after
// any requested decompression.
type Transfer struct {
	Status         int
	FinalURL       string
	SentBytes      int64
	SentSHA256     string
	ReceivedBytes  int64
	ReceivedSHA256 string
	EmittedBytes   int64
	EmittedSHA256  string
}

// invocation is one curl run: its options, streams, captured destinations
// and the outcome reported as curl's exit status.
type invocation struct {
	jarOutput *httpaction.JarOutput
	ctx       context.Context
	owners    *Owners
	tc        tools.ToolContext
	// record is the admitted request record before resolution.
	record     map[string]any
	program    mutation.Program
	request    commandprogram.OperationRequest
	opts       options
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
	dests      *mutation.Destinations
	started    time.Time
	exchange   *httpaction.Exchange
	headers    string
	transfer   Transfer
	provenance evidence.ExchangeProvenance
}

func newInvocation(ctx context.Context, p Prepared, tc tools.ToolContext, streams commandprogram.Streams) *invocation {
	inv := &invocation{ctx: ctx, owners: p.owners, tc: tc, program: p.program, request: p.request, opts: p.options, record: p.Review.Record, stdin: streams.Input, stdout: streams.Output, stderr: streams.Error}
	if inv.stdin == nil {
		inv.stdin = strings.NewReader("")
	}
	if inv.stdout == nil {
		inv.stdout = io.Discard
	}
	if inv.stderr == nil {
		inv.stderr = io.Discard
	}
	inv.dests = p.owners.Mutations.Destinations(p.program, tc, p.request.Invocation.Identity.ExecutionID)
	return inv
}

// capture pins an optional destination operand before the request is sent;
// "-" for -D means stdout.
func (inv *invocation) capture(file *fileOperand) (*mutation.Destination, string, error) {
	operand := file.path()
	if operand == "" || operand == "-" {
		return nil, "", nil
	}
	var displayPath string
	if inv.program.Paths != nil {
		if bound, err := inv.program.Paths.Bind(inv.ctx, operand, true); err == nil && !bound.Null {
			displayPath = bound.Resolved.DisplayPath
		}
	}
	dest, err := inv.dests.Capture(inv.ctx, operand)
	if err != nil {
		return nil, "", err
	}
	return &dest, displayPath, nil
}

func (inv *invocation) recordWrittenFile(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	for _, existing := range inv.provenance.WrittenFiles {
		if existing == path {
			return
		}
	}
	inv.provenance.WrittenFiles = append(inv.provenance.WrittenFiles, path)
}

func (inv *invocation) run() error {
	output, outputPath, err := inv.capture(inv.opts.output)
	if err != nil {
		return err
	}
	headerFile, headerPath, err := inv.capture(inv.opts.dumpHeader)
	if err != nil {
		return err
	}
	jarFile, jarPath, err := inv.capture(inv.opts.cookieJar)
	if err != nil {
		return err
	}
	jar, cookieHeader, err := inv.cookies()
	if err != nil {
		return err
	}
	args, err := inv.requestArgs(cookieHeader)
	if err != nil {
		return err
	}
	material, err := inv.clientTLS()
	if err != nil {
		return err
	}
	limits := httpaction.ExchangeOptions{Jar: jar, MaxBodyBytes: inv.owners.limits["stream_bytes"], ConnectTimeout: inv.opts.connectTimeout, WireHeaders: true, TLS: material, Dial: inv.opts.dial}
	if inv.opts.managedCookies != "" {
		limits.Jar = nil
	}
	if inv.opts.managedCookies != "" || inv.opts.managedTokens != "" {
		inv.jarOutput = &httpaction.JarOutput{}
		limits.Output = inv.jarOutput
		limits.DecodeManagedBody = decodeContent
		for _, h := range inv.opts.headers {
			if !strings.EqualFold(h[0], "Host") {
				limits.Slots.Headers = append(limits.Slots.Headers, outboundhttp.Header{Name: h[0], Value: h[1]})
			}
		}
		if body, ok := inv.record["body_text"].(string); ok {
			limits.Slots.Body = &body
		}
	}
	if inv.opts.location {
		// curl follows up to 50 redirects; the owner's ceiling is lower.
		limits.RedirectLimit = outboundhttp.MaxRedirectLimit
	}
	inv.started = time.Now()
	// The connection card and its detections name this curl command, not the
	// HTTP owner it runs through.
	ctx := egressgate.WithAttribution(inv.ctx, confine.EgressCommand{
		SessionID: inv.tc.Identity.SessionID, RootSessionID: inv.tc.ChatSessionID(), ProjectID: inv.tc.Identity.ProjectID,
		ProjectDir: inv.tc.ActiveRootPath(), ToolCallID: inv.tc.Identity.ToolCallID, ActionID: inv.tc.EffectActionID(),
		Image: "curl", ToolName: "command", CommandLine: strings.Join(inv.request.Argv.Values(), " "),
	})
	defer confine.ForgetEgressAction(inv.tc.Identity.SessionID, inv.tc.EffectActionID())
	// A host refusal is read from this attribution when the outcome settles.
	inv.ctx = ctx
	ex, err := httpaction.Perform(inv.ctx, inv.owners.HTTP, args, inv.tc, limits)
	if err != nil {
		if ex.Response.Status != 0 {
			inv.exchange = &ex
			inv.transfer = Transfer{
				Status: ex.Response.Status, FinalURL: ex.FinalURL, SentBytes: ex.SentBodyBytes, SentSHA256: ex.SentBodySHA256,
				ReceivedBytes: ex.Response.Bytes, ReceivedSHA256: ex.Response.SHA256,
			}
		}
		return err
	}
	resp := ex.Response
	inv.exchange = &ex
	inv.transfer = Transfer{
		Status: resp.Status, FinalURL: ex.FinalURL, SentBytes: ex.SentBodyBytes, SentSHA256: ex.SentBodySHA256,
		ReceivedBytes: resp.Bytes, ReceivedSHA256: resp.SHA256,
	}
	inv.provenance = evidence.ExchangeProvenance{
		External:     ex.External,
		ObservedURLs: append([]string(nil), ex.ObservedURLs...),
	}
	// curl writes every followed hop's header block, then the final one.
	// Cleartext responses keep received order and spelling; TLS responses
	// present the owner's normalized order.
	var blocks strings.Builder
	for _, hop := range ex.Redirects {
		blocks.WriteString(presentedBlock(hop.StatusLine, hop.Headers, hop.Wire))
	}
	blocks.WriteString(presentedBlock(resp.StatusLine, resp.Headers, resp.Wire))
	headers := inv.jarOutput.Text(blocks.String())
	inv.headers = headers
	if inv.opts.verbose {
		v := inv.jarOutput.Text(verbose(ex))
		if _, err := io.WriteString(inv.stderr, v); err != nil {
			return err
		}
		if ex.External && len(v) > 0 {
			inv.provenance.WroteStderr = true
		}
	}
	if inv.opts.dumpHeader.path() == "-" {
		if _, err := io.WriteString(inv.stdout, headers); err != nil {
			return err
		}
		if ex.External && len(headers) > 0 {
			inv.provenance.WroteStdout = true
		}
	} else if headerFile != nil {
		if err := inv.dests.Publish(inv.ctx, *headerFile, []byte(headers)); err != nil {
			return err
		}
		if ex.External {
			inv.recordWrittenFile(headerPath)
		}
	}
	failed := inv.opts.fail != failNever && resp.Status >= 400
	if failed && inv.opts.fail == failQuiet {
		return httpFailure(resp.Status)
	}
	received := resp.Body
	if inv.opts.compressed && inv.jarOutput == nil {
		if received, err = decodeContent(resp.Headers, received, inv.owners.limits["stream_bytes"]); err != nil {
			return err
		}
	}
	if inv.jarOutput != nil {
		received = []byte(inv.jarOutput.Text(string(received)))
	}
	var body bytes.Buffer
	if inv.opts.include || inv.opts.head {
		body.WriteString(headers)
	}
	body.Write(received)
	sum := sha256.Sum256(received)
	inv.transfer.EmittedBytes, inv.transfer.EmittedSHA256 = int64(len(received)), hex.EncodeToString(sum[:])
	if output != nil {
		if err := inv.dests.Publish(inv.ctx, *output, body.Bytes()); err != nil {
			return err
		}
		if ex.External {
			inv.recordWrittenFile(outputPath)
		}
	} else {
		if _, err := inv.stdout.Write(body.Bytes()); err != nil {
			return err
		}
		if ex.External && body.Len() > 0 {
			inv.provenance.WroteStdout = true
		}
		if ex.RemotePage && len(received) > 0 {
			inv.provenance.Page = &evidence.DeliveredPage{Host: finalHost(ex), Bytes: int64(len(received)), ContentType: inv.jarOutput.Text(resp.ContentType)}
		}
	}
	if jarFile != nil {
		if err := inv.dests.Publish(inv.ctx, *jarFile, jar.netscape()); err != nil {
			return err
		}
		if ex.External {
			inv.recordWrittenFile(jarPath)
		}
	}
	if failed {
		return httpFailure(resp.Status)
	}
	return nil
}

// httpFailure is --fail's exit for an HTTP error status; the exchange
// completed.
func httpFailure(status int) error {
	return &curlFailure{code: 22, message: fmt.Sprintf("The requested URL returned error: %d", status)}
}

func presentedBlock(statusLine string, headers []outboundhttp.Header, wire *outboundhttp.WireHeaders) string {
	if wire != nil {
		return wire.Raw
	}
	return headerBlock(statusLine, headers)
}

// headerBlock is the received status line and headers as CRLF lines, ending
// with the empty line, as curl writes for -i, -I and -D.
func headerBlock(statusLine string, headers []outboundhttp.Header) string {
	var b strings.Builder
	b.WriteString(statusLine + "\r\n")
	for _, h := range headers {
		b.WriteString(h.Name + ": " + h.Value + "\r\n")
	}
	b.WriteString("\r\n")
	return b.String()
}

var _ http.CookieJar = (*cookieJar)(nil)

// finalHost is the host that served the final response.
func finalHost(ex httpaction.Exchange) string {
	if final, err := url.Parse(ex.FinalURL); err == nil {
		return final.Hostname()
	}
	return ""
}
