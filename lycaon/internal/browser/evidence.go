package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Page evidence bounds. Every stream keeps its newest records; a report shows failures first.
const (
	MaxConsoleLogEntries   = 200
	MaxConsoleLogLineBytes = 16 * 1024
	MaxConsoleLogBytes     = 256 * 1024
	maxRetainedNetwork     = 400
	maxRetainedErrors      = 100
	MaxReportedNetwork     = 60
	MaxReportedErrors      = 20
	maxOpenRequests        = 5
	maxEvidenceURLBytes    = 512
	maxErrorMessageBytes   = 1024
	maxErrorStackFrames    = 6
	evidenceProjectTimeout = 15 * time.Second
	captureUnavailableLine = "[Capture screening unavailable]"
	networkServedByRoute   = "route"
	networkServedByProject = "project_file"
	networkServedByFont    = "font_substitute"
	networkFailureCanceled = "canceled"
)

// NetworkRecord is one request the page made and how it ended.
type NetworkRecord struct {
	Method     string  `json:"method"`
	URL        string  `json:"url"`
	Type       string  `json:"type,omitempty"`
	Status     int     `json:"status,omitempty"`
	Failure    string  `json:"failure,omitempty"`
	DurationMS float64 `json:"duration_ms,omitempty"`
	Bytes      float64 `json:"bytes,omitempty"`
	ServedBy   string  `json:"served_by,omitempty"`
	Route      *int    `json:"route,omitempty"`
	Pending    bool    `json:"pending,omitempty"`
	AtMS       float64 `json:"at_ms"`
	// EarlierDocument marks a request of a document the page no longer shows.
	EarlierDocument bool `json:"earlier_document,omitempty"`
	requestID       proto.NetworkRequestID
	loaderID        proto.NetworkLoaderID
	frameID         proto.PageFrameID
	wallMS          float64
	monotonicSec    float64
}

func (r NetworkRecord) failed() bool {
	return r.Failure != "" || r.Status >= 400
}

// PageError is an uncaught exception or unhandled rejection.
type PageError struct {
	Message string   `json:"message"`
	Source  string   `json:"source,omitempty"`
	Stack   []string `json:"stack,omitempty"`
	AtMS    float64  `json:"at_ms"`
	// EarlierDocument marks an error of a document the page no longer shows.
	EarlierDocument bool `json:"earlier_document,omitempty"`
	wallMS          float64
}

// PageEvidence is what a page did: console output, requests, and uncaught errors.
// Each at_ms counts from the start of the document its entry belongs to.
type PageEvidence struct {
	Log []string `json:"log"`
	// LogEarlierLines counts the leading log lines written by documents the page no longer shows.
	LogEarlierLines int             `json:"log_earlier_document_lines,omitempty"`
	LogTruncated    bool            `json:"log_truncated,omitempty"`
	Network         []NetworkRecord `json:"network,omitempty"`
	NetworkOmitted  int             `json:"network_omitted,omitempty"`
	Errors          []PageError     `json:"errors,omitempty"`
	ErrorsOmitted   int             `json:"errors_omitted,omitempty"`
	// PendingNavigation is the document the page is loading while it still shows another.
	PendingNavigation *PendingNavigation `json:"pending_navigation,omitempty"`
}

// PendingNavigation is a request for the page's next document that has not led there yet.
type PendingNavigation struct {
	Method string `json:"method"`
	URL    string `json:"url"`
}

// OpenRequest is a request of the shown document that has not ended: one that is not answered
// yet, or whose answer is still arriving.
type OpenRequest struct {
	Method string `json:"method"`
	URL    string `json:"url"`
}

// evidenceMark is a position in the page's evidence streams.
type evidenceMark struct {
	console, network, errors int
}

// pageDocument is one document the page's main frame showed.
type pageDocument struct {
	startedWallMS float64
	// Entries of this document that retention dropped.
	droppedConsole, droppedNetwork, droppedErrors int
}

// recorded is one entry and the document it belongs to.
type recorded[T any] struct {
	document *pageDocument
	value    T
}

// consoleRecord is one screened console line, and whether it was cut to fit.
type consoleRecord struct {
	timedLine
	clipped bool
}

// pageEvidence records a page's console, network, and exception events for its lifetime,
// each with the document it belongs to. Entries are numbered from 1 as they arrive, so what
// a report leaves out is a fact about the entries it covers, not about the page's history.
type pageEvidence struct {
	mu           sync.Mutex
	screen       func(string) (string, error)
	shown        *pageDocument
	mainFrame    proto.PageFrameID
	documents    map[proto.NetworkLoaderID]*pageDocument
	console      []recorded[consoleRecord]
	consoleSeq   int
	consoleBytes int
	network      []recorded[NetworkRecord]
	networkSeq   int
	byRequest    map[proto.NetworkRequestID]int
	served       map[proto.NetworkRequestID]servedBy
	errors       []recorded[PageError]
	errorsSeq    int
}

func newPageEvidence(openedWallMS float64, screen func(string) (string, error)) *pageEvidence {
	return &pageEvidence{
		screen:    screen,
		shown:     &pageDocument{startedWallMS: openedWallMS},
		documents: map[proto.NetworkLoaderID]*pageDocument{},
		byRequest: map[proto.NetworkRequestID]int{},
		served:    map[proto.NetworkRequestID]servedBy{},
	}
}

type servedBy struct {
	by    string
	route *int
}

func nowWallMS() float64 {
	return float64(time.Now().UnixNano()) / 1e6
}

// attachPageEvidence subscribes to a page's events. Setup is bounded by the request;
// the subscriptions last as long as the page.
//
//nolint:contextcheck // Subscriptions follow the page lifetime after request-bounded setup succeeds.
func attachPageEvidence(
	ctx context.Context,
	page *rod.Page,
	projector *captureprojection.Projector,
	scope captureprojection.Scope,
) *pageEvidence {
	ev := newPageEvidence(nowWallMS(), nil)
	listenCtx, cancelListen := context.WithCancel(page.GetContext())
	stopRequest := context.AfterFunc(ctx, cancelListen)
	timer := time.AfterFunc(RasterizeTimeout, cancelListen)
	defer stopRequest()
	defer timer.Stop()
	page = page.Context(listenCtx)
	if projector != nil {
		ev.screen = func(line string) (string, error) {
			projectionCtx, cancel := context.WithTimeout(listenCtx, evidenceProjectTimeout)
			defer cancel()
			projected, err := projector.Text(projectionCtx, scope, "capture.browser.log", line)
			return projected.Value, err
		}
	}
	go page.EachEvent(
		func(e *proto.RuntimeConsoleAPICalled) { ev.appendConsole(consoleLine(e)) },
		func(e *proto.LogEntryAdded) { ev.appendBrowserEntry(e) },
		func(e *proto.RuntimeExceptionThrown) { ev.appendError(e) },
		func(e *proto.PageFrameNavigated) { ev.frameNavigated(e) },
		func(e *proto.NetworkRequestWillBeSent) { ev.requestSent(e) },
		func(e *proto.NetworkResponseReceived) { ev.responseReceived(e) },
		func(e *proto.NetworkLoadingFinished) { ev.loadingFinished(e) },
		func(e *proto.NetworkLoadingFailed) { ev.loadingFailed(e) },
	)()
	_ = proto.NetworkEnable{}.Call(page)
	_ = proto.RuntimeEnable{}.Call(page)
	_ = proto.LogEnable{}.Call(page)
	_ = proto.PageEnable{}.Call(page)
	return ev
}

// frameNavigated follows the main frame to the document it now shows. A navigation that ends
// without one, such as a download, leaves the page on its document and never arrives here.
func (ev *pageEvidence) frameNavigated(e *proto.PageFrameNavigated) {
	if e.Frame == nil || e.Frame.ParentID != "" {
		return
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	ev.mainFrame = e.Frame.ID
	// Going back can show a document the browser kept, with what it did before.
	if document, ok := ev.documents[e.Frame.LoaderID]; ok {
		ev.shown = document
		return
	}
	document := &pageDocument{startedWallMS: nowWallMS()}
	ev.documents[e.Frame.LoaderID] = document
	ev.shown = document
	// The document's own request was sent while the page still showed the one before it.
	found := false
	for i := range ev.network {
		if ev.network[i].value.loaderID != e.Frame.LoaderID {
			continue
		}
		if !found {
			document.startedWallMS = ev.network[i].value.wallMS
			found = true
		}
		ev.network[i].document = document
	}
}

func consoleLine(e *proto.RuntimeConsoleAPICalled) string {
	args := make([]string, 0, len(e.Args))
	for _, a := range e.Args {
		switch {
		case !a.Value.Nil():
			args = append(args, a.Value.Str())
		case a.Description != "":
			args = append(args, a.Description)
		case a.UnserializableValue != "":
			args = append(args, string(a.UnserializableValue))
		}
	}
	return fmt.Sprintf("console.%s: %s", e.Type, strings.Join(args, " "))
}

// appendBrowserEntry records what the browser itself logs, such as a script the
// page's security policy blocked. Failed requests are already network records.
func (ev *pageEvidence) appendBrowserEntry(e *proto.LogEntryAdded) {
	entry := e.Entry
	if entry == nil || entry.Source == proto.LogLogEntrySourceNetwork {
		return
	}
	line := fmt.Sprintf("%s.%s: %s", entry.Source, entry.Level, entry.Text)
	if entry.URL != "" {
		line += " (" + clipURL(entry.URL)
		if entry.LineNumber != nil {
			line += fmt.Sprintf(":%d", *entry.LineNumber+1)
		}
		line += ")"
	}
	ev.appendConsole(line)
}

// appendConsole screens a line before the byte limits apply; the newest lines are kept.
func (ev *pageEvidence) appendConsole(line string) {
	if ev.screen == nil {
		line = captureUnavailableLine
	} else if safe, err := ev.screen(line); err != nil {
		line = captureUnavailableLine
	} else {
		line = safe
	}
	line, clipped := truncateUTF8Bytes(line, MaxConsoleLogLineBytes)
	ev.mu.Lock()
	defer ev.mu.Unlock()
	ev.consoleSeq++
	ev.console = append(ev.console, recorded[consoleRecord]{ev.shown, consoleRecord{timedLine{nowWallMS(), line}, clipped}})
	ev.consoleBytes += len(line)
	// The newest output matters most on a long-lived page, so the oldest lines go first.
	for len(ev.console) > MaxConsoleLogEntries || ev.consoleBytes > MaxConsoleLogBytes {
		ev.console[0].document.droppedConsole++
		ev.consoleBytes -= len(ev.console[0].value.line)
		ev.console = ev.console[1:]
	}
}

// noteHostLine records a host observation, such as a failed idle wait, beside console output.
func (ev *pageEvidence) noteHostLine(line string) {
	ev.appendConsole(line)
}

func (ev *pageEvidence) appendError(e *proto.RuntimeExceptionThrown) {
	record := PageError{Message: "uncaught", wallMS: nowWallMS()}
	if d := e.ExceptionDetails; d != nil {
		record.Message = d.Text
		if d.Exception != nil && d.Exception.Description != "" {
			record.Message = d.Exception.Description
		}
		if d.URL != "" {
			record.Source = fmt.Sprintf("%s:%d:%d", clipURL(d.URL), d.LineNumber+1, d.ColumnNumber+1)
		}
		if d.StackTrace != nil {
			for _, f := range d.StackTrace.CallFrames {
				if len(record.Stack) == maxErrorStackFrames {
					break
				}
				name := f.FunctionName
				if name == "" {
					name = "(anonymous)"
				}
				record.Stack = append(record.Stack, fmt.Sprintf("%s (%s:%d:%d)", name, clipURL(f.URL), f.LineNumber+1, f.ColumnNumber+1))
			}
		}
	}
	// A description carries the stack as text; the frames above hold it structurally.
	record.Message, _ = truncateUTF8Bytes(firstLine(record.Message), maxErrorMessageBytes)
	ev.mu.Lock()
	defer ev.mu.Unlock()
	ev.errorsSeq++
	ev.errors = append(ev.errors, recorded[PageError]{ev.shown, record})
	if len(ev.errors) > maxRetainedErrors {
		ev.errors[0].document.droppedErrors++
		ev.errors = ev.errors[1:]
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func clipURL(u string) string {
	out, _ := truncateUTF8Bytes(u, maxEvidenceURLBytes)
	return out
}

// noteServed attributes a request the page's fetch handler answered itself.
func (ev *pageEvidence) noteServed(id proto.NetworkRequestID, by string, route *int) {
	if id == "" {
		return
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	ev.served[id] = servedBy{by: by, route: route}
	if i, ok := ev.byRequest[id]; ok {
		ev.network[i].value.ServedBy, ev.network[i].value.Route = by, route
	}
}

func (ev *pageEvidence) requestSent(e *proto.NetworkRequestWillBeSent) {
	if e.Request == nil || strings.HasPrefix(e.Request.URL, "data:") || strings.HasPrefix(e.Request.URL, "blob:") {
		return
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	wallMS := float64(e.WallTime) * 1000
	// A redirect ends the previous hop with its redirect status.
	if i, ok := ev.byRequest[e.RequestID]; ok && e.RedirectResponse != nil {
		hop := &ev.network[i].value
		hop.Status = e.RedirectResponse.Status
		hop.Pending = false
		hop.DurationMS = roundTenth((float64(e.Timestamp) - hop.monotonicSec) * 1000)
	}
	record := NetworkRecord{
		Method: e.Request.Method, URL: clipURL(e.Request.URL), Type: strings.ToLower(string(e.Type)),
		Pending: true, requestID: e.RequestID, loaderID: e.LoaderID, frameID: e.FrameID, wallMS: wallMS, monotonicSec: float64(e.Timestamp),
	}
	if s, ok := ev.served[e.RequestID]; ok {
		record.ServedBy, record.Route = s.by, s.route
	}
	ev.networkSeq++
	document := ev.shown
	if own, ok := ev.documents[e.LoaderID]; ok {
		document = own
	}
	ev.network = append(ev.network, recorded[NetworkRecord]{document, record})
	if len(ev.network) > maxRetainedNetwork {
		drop := len(ev.network) - maxRetainedNetwork
		for _, r := range ev.network[:drop] {
			r.document.droppedNetwork++
		}
		ev.network = ev.network[drop:]
		for id, i := range ev.byRequest {
			if i < drop {
				delete(ev.byRequest, id)
				delete(ev.served, id)
			} else {
				ev.byRequest[id] = i - drop
			}
		}
	}
	ev.byRequest[e.RequestID] = len(ev.network) - 1
}

func (ev *pageEvidence) update(id proto.NetworkRequestID, apply func(*NetworkRecord)) {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if i, ok := ev.byRequest[id]; ok {
		apply(&ev.network[i].value)
	}
}

func (ev *pageEvidence) responseReceived(e *proto.NetworkResponseReceived) {
	ev.update(e.RequestID, func(r *NetworkRecord) {
		if e.Response != nil {
			r.Status = e.Response.Status
		}
	})
}

func (ev *pageEvidence) loadingFinished(e *proto.NetworkLoadingFinished) {
	ev.update(e.RequestID, func(r *NetworkRecord) {
		r.Pending = false
		r.DurationMS = roundTenth((float64(e.Timestamp) - r.monotonicSec) * 1000)
		r.Bytes = e.EncodedDataLength
	})
}

func (ev *pageEvidence) loadingFailed(e *proto.NetworkLoadingFailed) {
	ev.update(e.RequestID, func(r *NetworkRecord) {
		r.Pending = false
		r.DurationMS = roundTenth((float64(e.Timestamp) - r.monotonicSec) * 1000)
		switch {
		case e.Canceled:
			r.Failure = networkFailureCanceled
		case e.BlockedReason != "":
			r.Failure = "blocked:" + string(e.BlockedReason)
		default:
			r.Failure = e.ErrorText
		}
	})
}

func roundTenth(v float64) float64 {
	return math.Round(v*10) / 10
}

func (ev *pageEvidence) mark() evidenceMark {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return evidenceMark{console: ev.consoleSeq, network: ev.networkSeq, errors: ev.errorsSeq}
}

// since reports evidence recorded after a mark; the zero mark reports everything retained.
// Entries of documents the page no longer shows say so.
func (ev *pageEvidence) since(m evidenceMark) PageEvidence {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	console := tail(ev.console, ev.consoleSeq-m.console)
	network := tail(ev.network, ev.networkSeq-m.network)
	errs := tail(ev.errors, ev.errorsSeq-m.errors)
	return ev.report(console, network, errs, pageDocument{
		droppedConsole: ev.consoleSeq - m.console - len(console),
		droppedNetwork: ev.networkSeq - m.network - len(network),
		droppedErrors:  ev.errorsSeq - m.errors - len(errs),
	})
}

// ofShownDocument reports the evidence of the document the page shows now.
func (ev *pageEvidence) ofShownDocument() PageEvidence {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return ev.report(
		ofDocument(ev.console, ev.shown), ofDocument(ev.network, ev.shown), ofDocument(ev.errors, ev.shown), *ev.shown,
	)
}

// openRequests names the newest requests of the shown document that have not ended.
func (ev *pageEvidence) openRequests() []OpenRequest {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	var open []OpenRequest
	for i := len(ev.network) - 1; i >= 0 && len(open) < maxOpenRequests; i-- {
		if r := ev.network[i]; r.document == ev.shown && r.value.Pending {
			open = append(open, OpenRequest{Method: r.value.Method, URL: r.value.URL})
		}
	}
	return open
}

func (ev *pageEvidence) pendingNavigation() *PendingNavigation {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return ev.pendingDocument()
}

// pendingDocument finds the newest unfinished request for the main frame's next document.
// A document's own request carries its loader's id, and one the page already showed has arrived.
func (ev *pageEvidence) pendingDocument() *PendingNavigation {
	for i := len(ev.network) - 1; i >= 0; i-- {
		r := ev.network[i].value
		if !r.Pending || r.frameID == "" || r.frameID != ev.mainFrame || string(r.requestID) != string(r.loaderID) {
			continue
		}
		if _, arrived := ev.documents[r.loaderID]; !arrived {
			return &PendingNavigation{Method: r.Method, URL: r.URL}
		}
	}
	return nil
}

func ofDocument[T any](items []recorded[T], document *pageDocument) []recorded[T] {
	var out []recorded[T]
	for _, item := range items {
		if item.document == document {
			out = append(out, item)
		}
	}
	return out
}

// report projects selected entries. dropped counts the entries the selection covers that
// retention no longer holds.
func (ev *pageEvidence) report(
	console []recorded[consoleRecord], network []recorded[NetworkRecord], errs []recorded[PageError], dropped pageDocument,
) PageEvidence {
	out := PageEvidence{LogTruncated: dropped.droppedConsole > 0, PendingNavigation: ev.pendingDocument()}
	var shownLines []string
	for _, line := range console {
		out.LogTruncated = out.LogTruncated || line.value.clipped
		if line.document == ev.shown {
			shownLines = append(shownLines, line.value.line)
		} else {
			out.Log = append(out.Log, line.value.line)
		}
	}
	out.LogEarlierLines = len(out.Log)
	out.Log = append(out.Log, shownLines...)

	requests := make([]NetworkRecord, len(network))
	for i, r := range network {
		requests[i] = r.value
		requests[i].AtMS = roundTenth(r.value.wallMS - r.document.startedWallMS)
		requests[i].EarlierDocument = r.document != ev.shown
	}
	out.Network, out.NetworkOmitted = reportNetwork(requests)
	out.NetworkOmitted += dropped.droppedNetwork

	out.ErrorsOmitted = dropped.droppedErrors
	if extra := len(errs) - MaxReportedErrors; extra > 0 {
		out.ErrorsOmitted += extra
		errs = errs[extra:]
	}
	for _, e := range errs {
		e.value.AtMS = roundTenth(e.value.wallMS - e.document.startedWallMS)
		e.value.EarlierDocument = e.document != ev.shown
		out.Errors = append(out.Errors, e.value)
	}
	return out
}

// timedLine is one console line and when it was written.
type timedLine struct {
	wallMS float64
	line   string
}

// recordedSince returns everything retained after a mark with its wall-clock times, for a timeline.
func (ev *pageEvidence) recordedSince(m evidenceMark) ([]timedLine, []NetworkRecord, []PageError) {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	var console []timedLine
	for _, line := range tail(ev.console, ev.consoleSeq-m.console) {
		console = append(console, line.value.timedLine)
	}
	var network []NetworkRecord
	for _, r := range tail(ev.network, ev.networkSeq-m.network) {
		network = append(network, r.value)
	}
	var errs []PageError
	for _, e := range tail(ev.errors, ev.errorsSeq-m.errors) {
		errs = append(errs, e.value)
	}
	return console, network, errs
}

// tail returns the last n items still retained; items dropped from retention are gone.
func tail[T any](items []T, n int) []T {
	if n <= 0 {
		return nil
	}
	if n > len(items) {
		n = len(items)
	}
	return append([]T(nil), items[len(items)-n:]...)
}

// reportNetwork keeps every failure it can, then the most recent successes, in request order.
func reportNetwork(records []NetworkRecord) ([]NetworkRecord, int) {
	if len(records) <= MaxReportedNetwork {
		return records, 0
	}
	keep := make([]int, 0, MaxReportedNetwork)
	for i := len(records) - 1; i >= 0 && len(keep) < MaxReportedNetwork; i-- {
		if records[i].failed() {
			keep = append(keep, i)
		}
	}
	for i := len(records) - 1; i >= 0 && len(keep) < MaxReportedNetwork; i-- {
		if !records[i].failed() {
			keep = append(keep, i)
		}
	}
	sort.Ints(keep)
	out := make([]NetworkRecord, 0, len(keep))
	for _, i := range keep {
		out = append(out, records[i])
	}
	return out, len(records) - len(keep)
}

// projectEvidence screens URLs, messages, and stack frames before they leave the host.
func projectEvidence(ctx context.Context, projector *captureprojection.Projector, scope captureprojection.Scope, ev PageEvidence) (PageEvidence, error) {
	if projector == nil {
		return PageEvidence{}, captureprojection.ErrUnavailable
	}
	for _, field := range []struct {
		channel string
		value   any
	}{{"capture.browser.network", &ev.Network}, {"capture.browser.errors", &ev.Errors}, {"capture.browser.navigation", &ev.PendingNavigation}} {
		raw, err := literaljson.Marshal(field.value)
		if err != nil {
			return PageEvidence{}, err
		}
		if string(raw) == "null" {
			continue
		}
		safe, _, err := projector.JSON(ctx, scope, field.channel, raw)
		if err != nil {
			return PageEvidence{}, fmt.Errorf("screen page evidence: %w", err)
		}
		if err := json.Unmarshal(safe, field.value); err != nil {
			return PageEvidence{}, fmt.Errorf("decode screened page evidence: %w", err)
		}
	}
	return ev, nil
}

func truncateUTF8Bytes(value string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", value != ""
	}
	if len(value) <= maxBytes {
		return value, false
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(value[:end]) {
		end--
	}
	return value[:end], true
}
