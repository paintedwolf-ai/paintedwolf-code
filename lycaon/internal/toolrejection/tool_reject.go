package toolrejection

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Outbound secret screens share one public outcome vocabulary.
const (
	// OutboundSecretDeniedCode means the reviewed send did not proceed.
	OutboundSecretDeniedCode = "OUTBOUND_SECRET_DENIED"
	// OutboundSecretScreenFailedCode means review could not be requested.
	OutboundSecretScreenFailedCode = "OUTBOUND_SECRET_SCREEN_FAILED"
)

// ToolReject carries a structured tool-failure observation.
type ToolReject struct {
	SecretRequestPosition string                               `json:"-"`
	ProtectedRedirect     *ProtectedRedirect                   `json:"-"`
	CapabilityContract    *toolcontract.ToolCapabilitySnapshot `json:"-"`
	ReviewDetails         *ReviewDetails                       `json:"-"`
	ArgumentValidation    bool                                 `json:"-"`
	BeforeEffect          bool                                 `json:"-"`
	// Guest-visible HTTP facts are set by the native refusal constructors.
	httpRefusal HTTPRefusalFacts
	// NoFallback marks a policy refusal that stays terminal instead of falling
	// back to an installed external binary as a native gap.
	NoFallback   bool `json:"-"`
	Code         string
	Observation  string // snake_case observation token (≠ Decision hint id)
	Data         map[string]any
	FailureClass string
	Retryable    bool
	OwnerRef     string
}

// ProtectedRedirect carries the already screened facts for a refused redirect.
type ProtectedRedirect struct {
	Hops       httpevidence.RedirectHops
	References []string
}

// ReviewDetails is a sealed carrier for authoritative review refusal observations
// produced by internal/workflow/review, kept separate from untrusted diagnostic metadata.
type ReviewDetails struct {
	sourceSymbol  string
	values        map[string]any
	authenticated bool
}

// NewReviewDetails mints an authenticated ReviewDetails carrier for the review refusal domain.
// Mutable slices and maps are deep-copied on capture so later caller mutations cannot alter
// the observation. Provenance is enforced by forbidden-calls/review-details-minted-only-in-review-domain.
func NewReviewDetails(sourceSymbol string, values map[string]any) *ReviewDetails {
	return &ReviewDetails{
		sourceSymbol:  strings.TrimSpace(sourceSymbol),
		values:        deepCopyReviewMap(values),
		authenticated: true,
	}
}

// Authenticated reports whether d was minted through NewReviewDetails rather than a zero literal.
func (d *ReviewDetails) Authenticated() bool {
	return d != nil && d.authenticated
}

// SourceSymbol returns the bound producer symbol for d.
func (d *ReviewDetails) SourceSymbol() string {
	if d == nil {
		return ""
	}
	return d.sourceSymbol
}

// Value returns a deep-copied projected review fact by its published OAR name.
func (d *ReviewDetails) Value(name string) (any, bool) {
	if d == nil || d.values == nil {
		return nil, false
	}
	v, ok := d.values[name]
	if !ok {
		return nil, false
	}
	return deepCopyReviewValue(v), true
}

// CloneValues returns a deep copy of the projected review fact map.
func (d *ReviewDetails) CloneValues() map[string]any {
	if d == nil {
		return nil
	}
	return deepCopyReviewMap(d.values)
}

func deepCopyReviewMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = deepCopyReviewValue(v)
	}
	return out
}

func deepCopyReviewValue(v any) any {
	switch x := v.(type) {
	case []string:
		if x == nil {
			return []string(nil)
		}
		out := make([]string, len(x))
		copy(out, x)
		return out
	case map[string]any:
		return deepCopyReviewMap(x)
	case []map[string]any:
		if x == nil {
			return []map[string]any(nil)
		}
		out := make([]map[string]any, len(x))
		for i, item := range x {
			out[i] = deepCopyReviewMap(item)
		}
		return out
	case []any:
		if x == nil {
			return []any(nil)
		}
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCopyReviewValue(item)
		}
		return out
	default:
		return v
	}
}

// HTTPBodyError carries the native body's failed constraint without request bytes.
type HTTPBodyError struct {
	method   string
	maxBytes int
}

func BodyNotAllowed(method string) *HTTPBodyError { return &HTTPBodyError{method: method} }

func BodyTooLarge(maxBytes int) *HTTPBodyError { return &HTTPBodyError{maxBytes: maxBytes} }

func (e *HTTPBodyError) Error() string {
	switch e.method {
	case "GET", "HEAD":
		return e.method + " requests cannot carry a body; set an explicit body-capable method"
	default:
		return fmt.Sprintf("request body exceeds %d bytes", e.maxBytes)
	}
}

func (e *HTTPBodyError) Reject(tool string) *ToolReject {
	reason := e.Error()
	return &ToolReject{Code: "TOOL_ARGS_INVALID", httpRefusal: HTTPRefusalFacts{BodyReason: reason}, Data: map[string]any{"reason": reason, "tool": tool}}
}

// HTTPRefusalFacts are the typed, value-free details a guest terminal record can use.
type HTTPRefusalFacts struct {
	BodyReason       string
	Port             uint16
	ControlledHeader string
}

func RefuseLoopbackPort(port uint16, target string) *ToolReject {
	return &ToolReject{Code: isolation.CodeTryLoopbackConnect, httpRefusal: HTTPRefusalFacts{Port: port}, Data: map[string]any{"port": port, "url": target}}
}

func RefuseControlledHeader(name string) *ToolReject {
	return &ToolReject{Code: "HTTP_REQUEST_HEADER_CONTROLLED", httpRefusal: HTTPRefusalFacts{ControlledHeader: name}, BeforeEffect: true, Data: map[string]any{"controlled_header": name}}
}

func (r *ToolReject) HTTPFacts() (HTTPRefusalFacts, bool) {
	switch r.Code {
	case isolation.CodeTryLoopbackConnect:
		return r.httpRefusal, r.httpRefusal.Port != 0
	case "HTTP_REQUEST_HEADER_CONTROLLED":
		return r.httpRefusal, r.httpRefusal.ControlledHeader != ""
	default:
		return r.httpRefusal, true
	}
}

// CompleteFailureMetadata fills invocation failure fields.
func CompleteFailureMetadata(reject *ToolReject, tool, owner string) *ToolReject {
	if reject == nil {
		return nil
	}
	outcome, isolationReject := isolation.LookupRejection(strings.TrimSpace(reject.Code))
	if isolationReject {
		reject.FailureClass = api.FailureClassIsolationRejection
		reject.Retryable = outcome.Retryable()
	} else if strings.TrimSpace(reject.FailureClass) == "" {
		reject.FailureClass = api.FailureClassHostRejection
	}
	if strings.TrimSpace(reject.OwnerRef) == "" {
		reject.OwnerRef = strings.TrimSpace(owner)
	}
	if reject.Data == nil {
		reject.Data = map[string]any{}
	}
	if _, ok := reject.Data["tool"]; !ok {
		reject.Data["tool"] = strings.TrimSpace(tool)
	}
	reject.Data["failure_class"] = reject.FailureClass
	reject.Data["retryable"] = reject.Retryable
	if isolationReject {
		reject.Data["isolation_disposition"] = string(outcome.Disposition)
	}
	if reject.OwnerRef != "" {
		reject.Data["owner_ref"] = reject.OwnerRef
	}
	return reject
}

func (e *ToolReject) Error() string {
	if e == nil {
		return ""
	}
	if e.Observation != "" {
		return e.Observation
	}
	return e.Code
}

// MachineErrorCode returns the declared reject Code for OAR mcp_error_code.
func (e *ToolReject) MachineErrorCode() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Code)
}

func (e *ToolReject) ObservationToken() string {
	if e == nil {
		return ""
	}
	if obs := strings.TrimSpace(e.Observation); obs != "" {
		return obs
	}
	code := strings.TrimSpace(e.Code)
	if code == "" {
		return ""
	}
	if obs, ok := rejectCodeObservation[code]; ok {
		return obs
	}
	// Unknown codes publish as a snake_case observation token.
	parts := strings.Split(strings.ToLower(code), "_")
	if len(parts) > 1 {
		return strings.Join(parts[1:], "_")
	}
	return parts[0]
}

// ToolOwnerFailedCode is the subsystem-owner error Code when a handler cannot settle.
const ToolOwnerFailedCode = "TOOL_OWNER_FAILED"

// Model-output rejection codes the host routes on.
const (
	ModelResponseEmptyCode   = "MODEL_RESPONSE_EMPTY"
	ModelResponseInvalidCode = "MODEL_RESPONSE_INVALID"
	ToolCallUnparsedCode     = "TOOL_CALL_UNPARSED"
	ToolActionInTextCode     = "TOOL_ACTION_IN_TEXT"
)

// ToolOwnerInterruptedCode identifies an invocation stopped before settlement.
const ToolOwnerInterruptedCode = "TOOL_OWNER_INTERRUPTED"

// VerifyUnverifiableCode is the stated Code on a settled unverifiable receipt.
const VerifyUnverifiableCode = "VERIFY_UNVERIFIABLE"

// EditorConfigMismatchCode is stated on a landed write whose text breaks rules
// the file's .editorconfig chain declares. The write still stands.
const EditorConfigMismatchCode = "EDITORCONFIG_MISMATCH"

// GitNoRepositoryOnWriteLegCode is stated on a command whose program read Git
// on a worker branch with no repository. The program's own status stands.
const GitNoRepositoryOnWriteLegCode = "GIT_NO_REPOSITORY_ON_WRITE_LEG"

// GrepStoppedFilesCode is stated on a command whose multi-file grep stopped
// one or more inputs on a record budget and searched every other input.
const GrepStoppedFilesCode = "GREP_STOPPED_FILES"

// HTTPRequestWebPageCode is stated on an http_request that delivered a remote
// HTML document while fetch_url was on the turn's plan. The exchange stands.
const HTTPRequestWebPageCode = "HTTP_REQUEST_WEB_PAGE"

const SecretReferenceNotResolvedCode = "SECRET_REFERENCE_NOT_RESOLVED"

// HTTPRequestLoopbackOtherSessionCode is stated on an http_request whose
// loopback first hop was answered by another chat's listener or a competing
// listener alongside a container port publication. The exchange stands.
const HTTPRequestLoopbackOtherSessionCode = "HTTP_REQUEST_LOOPBACK_OTHER_SESSION"

// CommandNotFoundCode identifies a missing executable for habit recovery.
const CommandNotFoundCode = "COMMAND_NOT_FOUND"

// HostRefusal returns a host-authored refusal unchanged.
func HostRefusal(err error) error {
	if reject, ok := guidance.RefusalFromError(err); ok {
		return reject
	}
	return nil
}

// FormatDecisionReject formats an OAR Decision code with template data.
func FormatDecisionReject(code string, data map[string]any, formatter *guidance.StaticRejectFormatter) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("tool rejected")
	}
	if data == nil {
		data = map[string]any{}
	}
	// Preserve structured failure facts through rendering.
	return RenderRejectBlock(code, data, &ToolReject{Code: code, Data: data}, formatter)
}

// RenderReject formats a ToolReject and preserves it as the cause.
func RenderReject(rej *ToolReject, formatter *guidance.StaticRejectFormatter) error {
	if rej == nil {
		return nil
	}
	code := strings.TrimSpace(rej.Code)
	if code == "" {
		return rej
	}
	return RenderRejectBlock(code, rej.Data, rej, formatter)
}

// RenderRejectBlock falls back to the code and subsystem owner's reason.
func RenderRejectBlock(
	code string,
	data map[string]any,
	cause *ToolReject,
	formatter *guidance.StaticRejectFormatter,
) error {
	if formatter != nil {
		renderData := data
		if cause != nil && cause.CapabilityContract != nil {
			renderData = maps.Clone(data)
			if renderData == nil {
				renderData = map[string]any{}
			}
			renderData[oarcopy.CapabilitySnapshotKey] = *cause.CapabilityContract
		}
		if formatted, err := formatter.Format(code, renderData); err == nil {
			return guidance.NewRefusal(code, formatted).WithDetails(data, nil).WithCause(cause)
		}
	}
	block := fmt.Sprintf("%s %s\n%s %s", hostmarker.Rejected, code, hostmarker.CodeLine, code)
	if reason, ok := data["reason"].(string); ok {
		if reason = strings.TrimSpace(reason); reason != "" {
			block += "\nCause: " + reason
		}
	}
	return guidance.NewRefusal(code, block).WithDetails(data, nil).WithCause(cause)
}

// SourceAnalysisUnavailableCode marks a partial result with unavailable source analysis.
const SourceAnalysisUnavailableCode = "SOURCE_ANALYSIS_UNAVAILABLE"

// AsToolReject retains the structured cause of a rendered refusal.
func AsToolReject(err error) *ToolReject {
	if err == nil {
		return nil
	}
	var tr *ToolReject
	if errors.As(err, &tr) && tr != nil {
		return tr
	}
	return nil
}

// RejectInvalidArguments records argument validation independently of diagnostics.
func RejectInvalidArguments(code string, data map[string]any) *ToolReject {
	return &ToolReject{Code: code, Data: data, ArgumentValidation: true, BeforeEffect: true}
}
