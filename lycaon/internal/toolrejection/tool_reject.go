package toolrejection

import (
	"context"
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
	DatabaseRecovery      DatabaseRecoveryResolver             `json:"-"`
	SecretRequestPosition string                               `json:"-"`
	ProtectedRedirect     *ProtectedRedirect                   `json:"-"`
	CapabilityContract    *toolcontract.ToolCapabilitySnapshot `json:"-"`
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

// DatabaseRecoveryResolver projects live database recovery for a recipient's
// session and profile. It returns ok=false when the recipient is not the
// producer's audience or the database view can no longer be verified.
type DatabaseRecoveryResolver func(ctx context.Context, session, profile string) (DatabaseRecovery, bool)

// DatabaseRecovery holds recipient facts, never sentences. Operands are the
// host-quoted command words the standing prompt teaches.
type DatabaseRecovery struct {
	// Discovery is the referenced entry when still visible, else the first.
	Discovery, Relation string
	// Namespace is the quoted namespace folder word.
	Namespace string
	// Visible lists at most DatabaseVisibleCap operands in authorized order;
	// More counts the rest.
	Visible []string
	More    int
	// Roots lists at most DatabaseVisibleCap writable database operands in
	// authorized order when Save holds (a one-element list for the referenced
	// writable entry when visible); RootsMore counts the rest.
	Roots     []string
	RootsMore int
	// Save holds when the recipient may write an ordinary file; Writable when
	// it may also save changes to the referenced database.
	Save, Writable bool
	// Python holds when the managed Python route reaches these databases.
	Python bool
}

// DatabaseVisibleCap bounds the operands one refusal lists.
const DatabaseVisibleCap = 5

// ProtectedRedirect carries the already screened facts for a refused redirect.
type ProtectedRedirect struct {
	Hops       httpevidence.RedirectHops
	References []string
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

// DatabaseLimitedFilesCode is stated on a command whose completed database
// statements left files out at the resource limit, only by reads a path
// prefix narrows. The statements' results stand.
const DatabaseLimitedFilesCode = "COMMAND_DATABASE_LIMITED_FILES"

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
