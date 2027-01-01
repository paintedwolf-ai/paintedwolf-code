package specsync

import (
	"os"
	"path/filepath"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// handlerErrorFixture is a module whose handlers use each pattern the scan
// resolves: a constant through a responder, a code-returning mapper and a
// code parameter, interface dispatch, a code carried in another package's
// error type (set directly or through a constructor's parameter), a table of
// codes, a closure, a handler registered through a wrapper, and details built
// by a wrapper and returned by a helper that adds a key conditionally.
var handlerErrorFixture = map[string]string{
	"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
	"lycaon/pkg/api/api.go": `package api

type ApiErrorCode string

const (
	CodeNotFound ApiErrorCode = "widget_not_found"
	CodeConflict ApiErrorCode = "widget_conflict"
	CodeInvalid  ApiErrorCode = "invalid_request"
	CodeInternal ApiErrorCode = "internal_error"
	CodeLimited  ApiErrorCode = "rate_limited"
	CodeUnused   ApiErrorCode = "widget_gone"
	CodeMissing  ApiErrorCode = "widget_missing"
	CodeHeld     ApiErrorCode = "widget_held"
	CodeRetired  ApiErrorCode = "widget_retired"
)

type ErrorResponse struct {
	Code    ApiErrorCode
	Message string
	Details map[string]any
}
`,
	"lycaon/internal/api/httpio/respond.go": `package httpio

import (
	"net/http"

	"github.com/lycaon/lycaon/internal/api/refusal"
	"github.com/lycaon/lycaon/pkg/api"
)

type Responder struct{}

func (s Responder) Refuse(w http.ResponseWriter, refused refusal.Refusal) {
	s.FailDetails(w, refused.Code(), refused.Facts())
}

func (Responder) body(code api.ApiErrorCode) api.ErrorResponse { return api.ErrorResponse{Code: code} }

func (s Responder) Fail(w http.ResponseWriter, code api.ApiErrorCode) { _ = s.body(code) }

func (s Responder) Internal(w http.ResponseWriter) { s.Fail(w, api.CodeInternal) }

func (s Responder) FailDetails(w http.ResponseWriter, code api.ApiErrorCode, details map[string]any) {
	body := s.body(code)
	body.Details = details
	_ = body
}

func (s Responder) FailReason(w http.ResponseWriter, code api.ApiErrorCode, reason string) {
	s.FailDetails(w, code, map[string]any{"reason": reason})
}
`,
	"lycaon/internal/api/refusal/refusal.go": `package refusal

import "github.com/lycaon/lycaon/pkg/api"

type Refusal interface {
	Code() api.ApiErrorCode
	Facts() map[string]any
}

type Held struct {
	Holder string
	Until  string
	Note   string
}

func (Held) Code() api.ApiErrorCode { return api.CodeHeld }

func (r Held) Facts() map[string]any {
	facts := map[string]any{"holder": r.Holder, "until": r.Until}
	if r.Note != "" {
		facts["note"] = r.Note
	}
	return facts
}

// Retired is a refusal no handler answers with.
type Retired struct{}

func (Retired) Code() api.ApiErrorCode { return api.CodeRetired }

func (Retired) Facts() map[string]any { return nil }
`,
	"lycaon/internal/domain/domain.go": `package domain

import "github.com/lycaon/lycaon/pkg/api"

// Error carries the code the HTTP layer answers.
type Error struct{ Code api.ApiErrorCode }

func (e *Error) Error() string { return string(e.Code) }

// Missing is built through a constructor that stores its parameter.
type Missing struct{ Code api.ApiErrorCode }

func (e *Missing) Error() string { return string(e.Code) }

func missing(code api.ApiErrorCode) error { return &Missing{Code: code} }

func Lookup(id string) error {
	switch id {
	case "":
		return &Error{Code: api.CodeConflict}
	case "gone":
		return missing(api.CodeMissing)
	}
	return nil
}

// Label names a code in a struct no error body reads.
type Label struct{ Code api.ApiErrorCode }

var Unused = Label{Code: api.CodeUnused}
`,
	"lycaon/internal/api/widgetadmin/handler.go": `package widgetadmin

import (
	"errors"
	"io"
	"net/http"

	"github.com/lycaon/lycaon/internal/domain"
	"github.com/lycaon/lycaon/pkg/api"
)

type failer interface {
	Fail(http.ResponseWriter, api.ApiErrorCode)
}

type Handler struct{ Responses failer }

var table = []struct {
	match error
	code  api.ApiErrorCode
}{{io.EOF, api.CodeInvalid}}

func (h *Handler) HandlePut(w http.ResponseWriter, r *http.Request) {
	err := domain.Lookup(r.URL.Path)
	var de *domain.Error
	if errors.As(err, &de) {
		h.Responses.Fail(w, de.Code)
		return
	}
	var dm *domain.Missing
	if errors.As(err, &dm) {
		h.Responses.Fail(w, dm.Code)
		return
	}
	for _, row := range table {
		if errors.Is(err, row.match) {
			h.Responses.Fail(w, row.code)
			return
		}
	}
	func() { h.Responses.Fail(w, api.CodeLimited) }()
}
`,
	"lycaon/internal/api/server.go": `package api

import (
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/refusal"
	"github.com/lycaon/lycaon/internal/api/widgetadmin"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type operation struct{ ID string }

var (
	operationGetWidget   = operation{ID: "getWidget"}
	operationPutWidget   = operation{ID: "putWidget"}
	operationListWidgets = operation{ID: "listWidgets"}
	operationHoldWidget  = operation{ID: "holdWidget"}
)

type Server struct {
	responses httpio.Responder
	widgets   *widgetadmin.Handler
}

func (s *Server) registerV1Operation(_ *http.ServeMux, _ operation, _ http.HandlerFunc) {}

func (s *Server) routes(r *http.ServeMux) {
	s.registerV1Operation(r, operationGetWidget, s.handleGetWidget)
	s.registerV1Operation(r, operationPutWidget, s.widgets.HandlePut)
	s.registerV1Operation(r, operationListWidgets, s.recovered(s.handleListWidgets))
	s.registerV1Operation(r, operationHoldWidget, s.handleHoldWidget)
}

func (s *Server) handleGetWidget(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "":
		s.responses.Fail(w, wire.CodeNotFound)
		return
	case "reason":
		s.responses.FailReason(w, wire.CodeInvalid, "name is required")
		return
	case "details":
		s.responses.FailDetails(w, wire.CodeConflict, conflictDetails(r))
		return
	}
	s.responses.Internal(w)
}

func (s *Server) handleHoldWidget(w http.ResponseWriter, r *http.Request) {
	s.responses.Refuse(w, heldBy(r))
}

func heldBy(r *http.Request) refusal.Refusal {
	held := refusal.Held{Holder: r.URL.Path}
	if r.Method == http.MethodPut {
		held.Note = r.Method
	}
	return held
}

func conflictDetails(r *http.Request) map[string]any {
	details := map[string]any{"field": "name"}
	if r.Method == http.MethodPut {
		details["hint"] = "rename"
	}
	return details
}

func (s *Server) recovered(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recover() != nil {
				s.responses.Internal(w)
			}
		}()
		h(w, r)
	}
}

func (s *Server) handleListWidgets(w http.ResponseWriter, r *http.Request) {
	s.fail(w, codeFor(r))
}

func codeFor(r *http.Request) wire.ApiErrorCode {
	if r.Method == http.MethodPost {
		return wire.CodeInvalid
	}
	return wire.CodeLimited
}

func (s *Server) fail(w http.ResponseWriter, code wire.ApiErrorCode) { s.responses.Fail(w, code) }
`,
}

// TestHandlerErrorScanResolvesEachPattern proves the scan's sensitivity on a
// fixture module and that the rule reports an emitted, undeclared status.
func TestHandlerErrorScanResolvesEachPattern(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for rel, body := range handlerErrorFixture {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o600))
	}
	tree := lycaonHandlers
	tree.register = map[string]bool{"(*" + lycaonModule + "/internal/api.Server).registerV1Operation": true}
	var handlers []*handlerErrors
	var details detailEmissions
	for _, root := range []string{"lycaon/cmd", "lycaon/config", "lycaon/pkg", "lycaon/test"} {
		contractcheck.FailErr(t, "mkdir "+root, os.MkdirAll(filepath.Join(dir, root), 0o755))
	}
	res := invariants.Evaluate(invariants.LoadFixture(dir), invariants.Invariant{
		Name:    "scan",
		Claim:   "Each handler error maps to a declared response so clients can interpret it.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal/api")},
		Check:   func(r *invariants.Run) { handlers, details, _ = handlerScan(r, tree) },
	})
	if res.Failed() {
		t.Fatalf("scan the fixture module:\n%s", res)
	}
	got := map[string][]string{}
	for _, h := range handlers {
		for code := range h.codes {
			got[h.operation] = append(got[h.operation], code)
		}
		if len(h.unresolved) > 0 {
			t.Errorf("%s: unresolved code sites %v", h.operation, h.unresolved)
		}
	}
	contractcheck.FailSetEqual(t, "getWidget codes", []string{"widget_not_found", "invalid_request", "widget_conflict", "internal_error"}, got["operationGetWidget"])
	contractcheck.FailSetEqual(t, "putWidget codes", []string{"widget_conflict", "widget_missing", "invalid_request", "rate_limited"}, got["operationPutWidget"])
	contractcheck.FailSetEqual(t, "listWidgets codes", []string{"invalid_request", "rate_limited", "internal_error"}, got["operationListWidgets"])

	contractcheck.FailSetEqual(t, "holdWidget codes", []string{"widget_held"}, got["operationHoldWidget"])

	statuses := map[string]int{"widget_not_found": 404, "widget_conflict": 409, "invalid_request": 400, "internal_error": 500, "rate_limited": 429}
	for _, h := range handlers {
		if h.operation != "operationListWidgets" {
			continue
		}
		violations := undeclaredErrorViolations("listWidgets", h, []string{"200", "400", "default"}, func(code string) int { return statuses[code] })
		contractcheck.FailSetEqual(t, "listWidgets violations",
			[]string{"listWidgets: " + h.handler + " emits rate_limited (429) but declares 200 400 default"}, violations)
	}

	for code, keys := range map[string][]string{"invalid_request": {"reason"}, "widget_conflict": {"field", "hint"}, "widget_held": {"holder", "note"}} {
		var gotKeys []string
		for key := range details.keys[code] {
			gotKeys = append(gotKeys, key)
		}
		contractcheck.FailSetEqual(t, code+" details keys", keys, gotKeys)
	}
	if len(details.unresolved) != 1 {
		t.Errorf("sites that leave out a fact = %v, want the refusal without until", details.unresolved)
	}
	details.unresolved = nil
	notices := map[string]map[string]bool{"invalid_request": {"reason": true}, "widget_conflict": {"field": true}, "widget_held": {"holder": true, "note": true}}
	contractcheck.FailSetEqual(t, "details violations",
		[]string{"widget_conflict: details.hint is not declared by its notice context_schema"},
		handlerMessages(t, undeclaredDetailViolations(details, func(code string) (map[string]bool, bool) {
			keys, ok := notices[code]
			return keys, ok
		})))
}

// TestHandlerErrorScanFollowsTwoHopDetailsHelpers proves that a handler whose
// ErrorResponse.Details map flows through two downstream helper packages outside
// internal/api still produces the same detail-key diagnostics after SSA scoping.
func TestHandlerErrorScanFollowsTwoHopDetailsHelpers(t *testing.T) {
	t.Parallel()
	fixture := map[string]string{
		"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
		"lycaon/pkg/api/types.go": `package api

type ApiErrorCode string

const WidgetConflict ApiErrorCode = "widget_conflict"

type ErrorResponse struct {
	Code    ApiErrorCode
	Details map[string]any
}
`,
		"lycaon/internal/helper2/leaf.go": `package helper2

type labels struct{}

func (labels) add(details map[string]any) { details["extra_key"] = 2 }

func LeafDetails() map[string]any {
	details := map[string]any{"leaf_key": 1}
	labels{}.add(details)
	if len(details) == 0 {
		delete(details, "leaf_key")
	}
	return details
}
`,
		"lycaon/internal/helper1/wrap.go": `package helper1

import "github.com/lycaon/lycaon/internal/helper2"

func WrapDetails() map[string]any {
	return helper2.LeafDetails()
}
`,
		"lycaon/internal/api/server.go": `package api

import (
	"net/http"

	"github.com/lycaon/lycaon/internal/helper1"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type Server struct{}

type operation struct{ id string }

var operationPutWidget = operation{id: "putWidget"}

func (s *Server) registerV1Operation(_ operation, _ http.HandlerFunc) {}

func (s *Server) registerRoutes() {
	s.registerV1Operation(operationPutWidget, s.handlePut)
}

func writeBody(_ http.ResponseWriter, _ wire.ErrorResponse) {}

func (s *Server) handlePut(w http.ResponseWriter, _ *http.Request) {
	writeBody(w, wire.ErrorResponse{Code: wire.WidgetConflict, Details: helper1.WrapDetails()})
}
`,
	}
	dir := t.TempDir()
	for rel, body := range fixture {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o600))
	}
	tree := lycaonHandlers
	tree.register = map[string]bool{"(*" + lycaonModule + "/internal/api.Server).registerV1Operation": true}
	var handlers []*handlerErrors
	var details detailEmissions
	for _, root := range []string{"lycaon/cmd", "lycaon/config", "lycaon/pkg", "lycaon/test"} {
		contractcheck.FailErr(t, "mkdir "+root, os.MkdirAll(filepath.Join(dir, root), 0o755))
	}
	res := invariants.Evaluate(invariants.LoadFixture(dir), invariants.Invariant{
		Name:    "scan",
		Claim:   "Each handler error maps to a declared response so clients can interpret it.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal/api")},
		Check:   func(r *invariants.Run) { handlers, details, _ = handlerScan(r, tree) },
	})
	if res.Failed() {
		t.Fatalf("scan two-hop details fixture:\n%s", res)
	}
	if len(handlers) != 1 {
		t.Fatalf("handlers = %d, want 1", len(handlers))
	}
	var gotKeys []string
	for k := range details.keys["widget_conflict"] {
		gotKeys = append(gotKeys, k)
	}
	contractcheck.FailSetEqual(t, "two-hop details keys", []string{"leaf_key", "extra_key"}, gotKeys)
	if len(details.unresolved) != 0 {
		t.Fatalf("unexpected unresolved detail sites: %v", details.unresolved)
	}
	notices := map[string]map[string]bool{"widget_conflict": {"leaf_key": true}}
	contractcheck.FailSetEqual(t, "two-hop details violations",
		[]string{"widget_conflict: details.extra_key is not declared by its notice context_schema"},
		handlerMessages(t, undeclaredDetailViolations(details, func(code string) (map[string]bool, bool) {
			keys, ok := notices[code]
			return keys, ok
		})))
}

func handlerMessages(t *testing.T, issues []handlerIssue) []string {
	t.Helper()
	var messages []string
	for _, issue := range issues {
		if !issue.pos.IsValid() || issue.key == "" {
			t.Errorf("missing detail site for %s", issue.message)
		}
		messages = append(messages, issue.message)
	}
	return messages
}

func TestGuardedFallbackTracesReturnedSentinelsAndRejectsMissingCodeDeclaration(t *testing.T) {
	t.Parallel()
	fixture := map[string]string{
		"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
		"lycaon/pkg/api/types.go": `package api

type ApiErrorCode string

const (
	CodeInternalError          ApiErrorCode = "internal_error"
	CodeConfinementUnavailable ApiErrorCode = "confinement_unavailable"
)

type ErrorResponse struct {
	Code ApiErrorCode
}
`,
		"lycaon/internal/confine/confine.go": `package confine

import "errors"

var ErrNotConfined = errors.New("not confined")

func RequireApplied(ok bool) error {
	if !ok {
		return ErrNotConfined
	}
	return nil
}
`,
		"lycaon/internal/domain/domain.go": `package domain

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/confine"
)

type route uint8
const (
 private route = iota
 shared
)
type dispatch struct{ path route }
func (d dispatch) inspect()error {
 switch d.path{
 case private: return confine.RequireApplied(false)
 case shared: return nil
 }
 return errors.New("invalid route")
}
func restricted() dispatch { return dispatch{path: private} }
func selectRoute(r route) dispatch { return dispatch{path: r} }
func delegate(d dispatch) error { return d.inspect() }
func routed(d dispatch) error { return delegate(d) }
func RunRestricted() error {
    chosen := restricted()
    return routed(chosen)
}
func RunShared() error {
    _ = restricted()
    chosen := selectRoute(shared)
    return routed(chosen)
}

func RunConfined() error {
	if err := confine.RequireApplied(false); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	return nil
}

type wrappedErr struct {
	cause      error
	diagnostic error
}

func (e *wrappedErr) Error() string { return "wrapped" }
func (e *wrappedErr) Unwrap() error { return e.cause }

func wrapWithUnwrap(err error) error {
	return &wrappedErr{cause: err}
}

func wrapDiagnosticOnly(err error) error {
	return &wrappedErr{diagnostic: err}
}

func RunWrappedUnwrap() error {
	if err := confine.RequireApplied(false); err != nil {
		return wrapWithUnwrap(err)
	}
	return nil
}

func RunDiagnosticFieldUnwrap() error {
	if err := confine.RequireApplied(false); err != nil {
		return wrapDiagnosticOnly(err)
	}
	return nil
}

func RunDiagnosticFormat() error {
	if err := confine.RequireApplied(false); err != nil {
		return fmt.Errorf("diagnostic: %v", err)
	}
	return nil
}

func consumeAndReturnOther(err error) error {
	_ = err
	return errors.New("unrelated failure")
}

func RunConsumedUnrelated() error {
	return consumeAndReturnOther(confine.RequireApplied(false))
}

func ClassifyOnly(err error) string {
	if errors.Is(err, confine.ErrNotConfined) {
		return "confinement"
	}
	return "other"
}

func ReadStore() error {
	return errors.New("store closed")
}
`,
		"lycaon/internal/api/httpio/responder.go": `package httpio

import (
	"errors"
	"net/http"

	"github.com/lycaon/lycaon/internal/confine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type Responder struct{}

func (Responder) Fail(_ http.ResponseWriter, code wire.ApiErrorCode) {
	_ = wire.ErrorResponse{Code: code}
}

func (s Responder) ConfinementError(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, confine.ErrNotConfined) {
		return false
	}
	s.Fail(w, wire.CodeConfinementUnavailable)
	return true
}

func (s Responder) InternalError(w http.ResponseWriter, err error) {
	if s.ConfinementError(w, err) {
		return
	}
	s.Fail(w, wire.CodeInternalError)
}
`,
		"lycaon/internal/api/server.go": `package api

import (
	"net/http"
	"sync"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/domain"
)

type Server struct{ responses httpio.Responder }

type operation struct{ id string }

var (
	operationFallbackProducer      = operation{id: "fallbackProducer"}
	operationWrappedUnwrap         = operation{id: "wrappedUnwrap"}
	operationDiagnosticFieldUnwrap = operation{id: "diagnosticFieldUnwrap"}
	operationDiagnosticFormat      = operation{id: "diagnosticFormat"}
	operationConsumedUnrelated     = operation{id: "consumedUnrelated"}
	operationClassifierOnly        = operation{id: "classifierOnly"}
	operationRestricted = operation{id:"restricted"}
 operationShared = operation{id:"shared"}
	operationOnce = operation{id: "once"}
 operationExplicitBoundary      = operation{id: "explicitBoundary"}
)

func (s *Server) registerV1Operation(_ operation, _ http.HandlerFunc) {}

func (s *Server) registerRoutes() {
	s.registerV1Operation(operationFallbackProducer, s.handleFallbackProducer)
	s.registerV1Operation(operationWrappedUnwrap, s.handleWrappedUnwrap)
	s.registerV1Operation(operationDiagnosticFieldUnwrap, s.handleDiagnosticFieldUnwrap)
	s.registerV1Operation(operationDiagnosticFormat, s.handleDiagnosticFormat)
	s.registerV1Operation(operationConsumedUnrelated, s.handleConsumedUnrelated)
	s.registerV1Operation(operationClassifierOnly, s.handleClassifierOnly)
	s.registerV1Operation(operationExplicitBoundary, s.handleExplicitBoundary)
 s.registerV1Operation(operationRestricted,s.handleRestricted)
 s.registerV1Operation(operationShared,s.handleShared)
	s.registerV1Operation(operationOnce, s.handleOnce)
}

func (s *Server) handleFallbackProducer(w http.ResponseWriter, _ *http.Request) {
	if err := domain.RunConfined(); err != nil {
		s.responses.InternalError(w, err)
	}
}

func (s *Server) handleWrappedUnwrap(w http.ResponseWriter, _ *http.Request) {
	if err := domain.RunWrappedUnwrap(); err != nil {
		s.responses.InternalError(w, err)
	}
}

func (s *Server) handleDiagnosticFieldUnwrap(w http.ResponseWriter, _ *http.Request) {
	if err := domain.RunDiagnosticFieldUnwrap(); err != nil {
		s.responses.InternalError(w, err)
	}
}

func (s *Server) handleDiagnosticFormat(w http.ResponseWriter, _ *http.Request) {
	if err := domain.RunDiagnosticFormat(); err != nil {
		s.responses.InternalError(w, err)
	}
}

func (s *Server) handleConsumedUnrelated(w http.ResponseWriter, _ *http.Request) {
	if err := domain.RunConsumedUnrelated(); err != nil {
		s.responses.InternalError(w, err)
	}
}

func (s *Server) handleClassifierOnly(w http.ResponseWriter, _ *http.Request) {
	if err := domain.ReadStore(); err != nil {
		_ = domain.ClassifyOnly(err)
		s.responses.InternalError(w, err)
	}
}

func(s *Server) handleRestricted(w http.ResponseWriter,_ *http.Request){
 if err:=domain.RunRestricted();err!=nil{s.responses.InternalError(w,err)}
}
func(s *Server) handleShared(w http.ResponseWriter,_ *http.Request){
 if err:=domain.RunShared();err!=nil{s.responses.InternalError(w,err)}
}

var pool = sync.OnceValues(openPool)

func openPool() (int, error) { return 0, domain.RunConfined() }

func (s *Server) handleOnce(w http.ResponseWriter, _ *http.Request) {
	if _, err := pool(); err != nil {
		s.responses.InternalError(w, err)
	}
}

func (s *Server) handleExplicitBoundary(w http.ResponseWriter, _ *http.Request) {
	if err := domain.ReadStore(); err != nil {
		if s.responses.ConfinementError(w, err) {
			return
		}
		s.responses.InternalError(w, err)
	}
}
`,
	}
	dir := t.TempDir()
	for rel, body := range fixture {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o600))
	}
	tree := lycaonHandlers
	tree.register = map[string]bool{"(*" + lycaonModule + "/internal/api.Server).registerV1Operation": true}
	statuses := map[string]int{"internal_error": 500, "confinement_unavailable": 503}
	var handlers []*handlerErrors
	var guardedCodes map[string]bool
	for _, root := range []string{"lycaon/cmd", "lycaon/config", "lycaon/pkg", "lycaon/test"} {
		contractcheck.FailErr(t, "mkdir "+root, os.MkdirAll(filepath.Join(dir, root), 0o755))
	}
	res := invariants.Evaluate(invariants.LoadFixture(dir), invariants.Invariant{
		Name:    "scan",
		Claim:   "Guarded fallbacks declare the codes they return.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal/api")},
		Check: func(r *invariants.Run) {
			prog := tree.load(r.Types(), r.Go().ModuleDir)
			prog.analyzeFallbacks(r.Types(), func(code string) int { return statuses[code] })
			var problems []handlerIssue
			handlers, problems = prog.scan()
			for _, p := range problems {
				r.ReportAt(p.pos, invariants.ID{Call: "check", Finding: "violation", Key: p.key}, "%s", p.message)
			}
			guardedCodes = prog.sentinels.guardedCodes
		},
	})
	if res.Failed() {
		t.Fatalf("scan fallback fixture:\n%s", res)
	}
	got := map[string][]string{}
	byOp := map[string]*handlerErrors{}
	for _, h := range handlers {
		byOp[h.operation] = h
		for code := range h.codes {
			got[h.operation] = append(got[h.operation], code)
		}
		if len(h.unresolved) > 0 {
			t.Errorf("%s: unexpected unresolved sites %v", h.operation, h.unresolved)
		}
	}
	// Wrapped producers (%w and Unwrap-returned cause field) get confinement_unavailable;
	// diagnostic-only Unwrap struct fields, %v diagnostic formatting, consumed-and-replaced
	// errors, and classifier-only paths do not; explicit always does.
	contractcheck.FailSetEqual(t, "fallbackProducer codes", []string{"internal_error", "confinement_unavailable"}, got["operationFallbackProducer"])
	contractcheck.FailSetEqual(t, "wrappedUnwrap codes", []string{"internal_error", "confinement_unavailable"}, got["operationWrappedUnwrap"])
	contractcheck.FailSetEqual(t, "diagnosticFieldUnwrap codes", []string{"internal_error"}, got["operationDiagnosticFieldUnwrap"])
	contractcheck.FailSetEqual(t, "diagnosticFormat codes", []string{"internal_error"}, got["operationDiagnosticFormat"])
	contractcheck.FailSetEqual(t, "consumedUnrelated codes", []string{"internal_error"}, got["operationConsumedUnrelated"])
	contractcheck.FailSetEqual(t, "classifierOnly codes", []string{"internal_error"}, got["operationClassifierOnly"])
	contractcheck.FailSetEqual(t, "restricted constructor", []string{"internal_error", "confinement_unavailable"}, got["operationRestricted"])
	contractcheck.FailSetEqual(t, "shared constructor", []string{"internal_error"}, got["operationShared"])
	contractcheck.FailSetEqual(t, "function held in a package variable", []string{"internal_error", "confinement_unavailable"}, got["operationOnce"])
	contractcheck.FailSetEqual(t, "explicitBoundary codes", []string{"internal_error", "confinement_unavailable"}, got["operationExplicitBoundary"])

	// Removing confinement_unavailable from an existing 503 operation's x-error-codes must fail.
	violations := undeclaredErrorViolationsWithCodes(
		"fallbackProducer",
		byOp["operationFallbackProducer"],
		[]string{"200", "503", "default"},
		map[string][]string{"503": {"attachment_unavailable"}},
		guardedCodes,
		func(code string) int { return statuses[code] },
	)
	contractcheck.FailSetEqual(t, "missing confinement_unavailable on existing 503",
		[]string{"fallbackProducer: " + byOp["operationFallbackProducer"].handler + " emits confinement_unavailable (503) but 503 x-error-codes does not declare confinement_unavailable"},
		violations)
}
