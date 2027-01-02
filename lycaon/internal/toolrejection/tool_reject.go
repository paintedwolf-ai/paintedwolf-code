package toolrejection

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostfact"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerMessageTooLarge builds the typed rejection for a worker message whose
// framed UTF-8 byte length exceeds limit.
func WorkerMessageTooLarge(field string, bytes, limit int) *ToolReject {
	return &ToolReject{
		Code: policycode.WorkerMessageTooLarge,
		Data: map[string]any{
			"rejection_field": field,
			"bytes":           bytes,
			"cap":             limit,
		},
	}
}

// ToolReject carries a structured tool-failure observation.
type ToolReject struct {
	// FindingBreakerBlocked is set only by the finding audit on a blocking escalation.
	FindingBreakerBlocked bool                                 `json:"-"`
	SecretRequestPosition string                               `json:"-"`
	ProtectedRedirect     *ProtectedRedirect                   `json:"-"`
	CapabilityContract    *toolcontract.ToolCapabilitySnapshot `json:"-"`
	ReviewDetails         *reviewdetails.Details               `json:"-"`
	ArgumentValidation    bool                                 `json:"-"`
	BeforeEffect          bool                                 `json:"-"`
	DatabaseRecovery      DatabaseRecoveryResolver             `json:"-"`
	// History names the file whose recorded changes help to go on.
	History *RecordedFile `json:"-"`
	// Guest-visible HTTP facts are set by the native refusal constructors.
	httpRefusal HTTPRefusalFacts
	// NoFallback marks a policy refusal that stays terminal instead of falling
	// back to an installed external binary as a native gap.
	NoFallback bool `json:"-"`
	// Shown is the part of a file that the refusal shows. Once the refusal is
	// delivered, its reader has read those lines.
	Shown *ShownSource `json:"-"`
	// MCPServerID identifies the MCP server that produced or handled this call.
	MCPServerID string `json:"-"`
	// MCPServerCode is the namespaced code an MCP server declared for its
	// error. It is diagnostic: Code is the policy code the error raises.
	MCPServerCode string `json:"-"`
	Code          policycode.Code
	Observation   string // snake_case observation token (≠ Decision hint id)
	Data          map[string]any
	FailureClass  string
	Retryable     bool
	OwnerRef      string
	cause         error
}

// RecordedFile is a file in the record of a folder. Without a path it is the
// whole folder.
type RecordedFile struct{ RootID, Path string }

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
	return &ToolReject{Code: policycode.ToolArgsInvalid, httpRefusal: HTTPRefusalFacts{BodyReason: reason}, Data: map[string]any{"reason": reason, "tool": tool}}
}

// HTTPRefusalFacts are the typed, value-free details a guest terminal record can use.
type HTTPRefusalFacts struct {
	BodyReason       string
	Port             uint16
	ControlledHeader string
}

func RefuseLoopbackPort(port uint16, target string) *ToolReject {
	return &ToolReject{Code: policycode.SandboxTryLoopbackConnect, httpRefusal: HTTPRefusalFacts{Port: port}, Data: map[string]any{"port": port, "url": target}}
}

func RefuseControlledHeader(name string) *ToolReject {
	return &ToolReject{Code: policycode.HttpRequestHeaderControlled, httpRefusal: HTTPRefusalFacts{ControlledHeader: name}, BeforeEffect: true, Data: map[string]any{"controlled_header": name}}
}

func (r *ToolReject) HTTPFacts() (HTTPRefusalFacts, bool) {
	switch r.Code {
	case policycode.SandboxTryLoopbackConnect:
		return r.httpRefusal, r.httpRefusal.Port != 0
	case policycode.HttpRequestHeaderControlled:
		return r.httpRefusal, r.httpRefusal.ControlledHeader != ""
	default:
		return r.httpRefusal, true
	}
}

// CompleteFailureMetadata returns the refusal with the failure fields of its
// invocation.
func CompleteFailureMetadata(reject *ToolReject, tool, owner string) *ToolReject {
	if reject == nil {
		return nil
	}
	reject = reject.Clone()
	outcome, isolationReject := isolation.Lookup(strings.TrimSpace(reject.Code.String()))
	if isolationReject {
		reject.FailureClass = api.FailureClassIsolationRejection
		reject.Retryable = outcome.Retryable()
	} else if strings.TrimSpace(reject.FailureClass) == "" {
		reject.FailureClass = api.FailureClassHostRejection
	}
	if strings.TrimSpace(reject.OwnerRef) == "" {
		reject.OwnerRef = strings.TrimSpace(owner)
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
	return e.Code.String()
}

// MachineErrorCode returns the code OAR mcp_error_code carries: the MCP
// server's own code when it declared one, the reject code otherwise.
func (e *ToolReject) MachineErrorCode() string {
	if e == nil {
		return ""
	}
	if e.MCPServerCode != "" {
		return e.MCPServerCode
	}
	return strings.TrimSpace(e.Code.String())
}

// PolicyCode returns the policy code the reject raises.
func (e *ToolReject) PolicyCode() policycode.Code {
	if e == nil {
		return policycode.Code{}
	}
	return e.Code
}

func (e *ToolReject) ObservationToken() string {
	if e == nil {
		return ""
	}
	if obs := strings.TrimSpace(e.Observation); obs != "" {
		return obs
	}
	code := strings.TrimSpace(e.Code.String())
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

// HostRefusal returns a host-authored refusal unchanged.
func HostRefusal(err error) error {
	if reject, ok := guidance.RefusalFromError(err); ok {
		return reject
	}
	return nil
}

// WithCause attaches the underlying typed error to a copy of ToolReject for
// errors.Is/As inspection without exposing it as rendered model prose.
func (e *ToolReject) WithCause(err error) *ToolReject {
	if e == nil {
		return nil
	}
	copied := e.Clone()
	copied.cause = err
	return copied
}

func (e *ToolReject) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// FormatDecisionReject formats an OAR Decision code with template data.
func FormatDecisionReject(ctx context.Context, code policycode.Code, data map[string]any, formatter *guidance.StaticRejectFormatter) error {
	return FormatDecisionRejectWithCause(ctx, code, data, nil, formatter)
}

// FormatDecisionRejectWithCause formats an OAR Decision code while preserving
// the underlying typed cause for errors.Is / errors.As callers.
func FormatDecisionRejectWithCause(ctx context.Context, code policycode.Code, data map[string]any, cause error, formatter *guidance.StaticRejectFormatter) error {
	if code.IsZero() {
		return fmt.Errorf("tool rejected")
	}
	if data == nil {
		data = map[string]any{}
	}
	// Preserve structured failure facts through rendering.
	return RenderRejectBlock(ctx, code, data, &ToolReject{Code: code, Data: data, cause: cause}, formatter)
}

// RenderReject formats a ToolReject and preserves it as the cause.
func RenderReject(ctx context.Context, rej *ToolReject, formatter *guidance.StaticRejectFormatter) error {
	if rej == nil {
		return nil
	}
	code := rej.Code
	if code.IsZero() {
		return rej
	}
	return RenderRejectBlock(ctx, code, rej.Data, rej, formatter)
}

// RenderRejectBlock falls back to the code and subsystem owner's reason.
func RenderRejectBlock(
	ctx context.Context,
	code policycode.Code,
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
		if formatted, err := formatter.Format(ctx, code.String(), renderData); err == nil {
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

// Clone returns a refusal that shares nothing changeable with the original.
// Its Data is never nil.
func (e *ToolReject) Clone() *ToolReject {
	clone := *e
	clone.Data = map[string]any{}
	for name, value := range e.Data {
		clone.Data[name] = hostfact.CloneValue(value)
	}
	clone.ProtectedRedirect = cloned(e.ProtectedRedirect)
	clone.CapabilityContract = cloned(e.CapabilityContract)
	clone.ReviewDetails = cloned(e.ReviewDetails)
	clone.History = cloned(e.History)
	if e.Shown != nil {
		shown := *e.Shown
		shown.Captured = slices.Clone(shown.Captured)
		clone.Shown = &shown
	}
	return &clone
}

func cloned[T any](value *T) *T {
	if value == nil {
		return nil
	}
	out, _ := hostfact.CloneValue(*value).(T)
	return &out
}

// Amend returns a copy of the refusal the error carries, to add to, and the
// error read through that copy. Whoever raised or keeps the refusal still has it
// as it was. It returns nil and the error itself when there is none.
func Amend(err error) (*ToolReject, error) {
	reject := AsToolReject(err)
	if reject == nil {
		return nil, err
	}
	amended := reject.Clone()
	if direct, ok := err.(*ToolReject); ok && direct == reject { //nolint:errorlint // intentionally checks for an unwrapped *ToolReject; wrapped errors are restated
		return amended, amended
	}
	return amended, Restate(err, amended)
}

// restated is an error read through a changed copy of its refusal.
type restated struct {
	error
	refusal error
}

// Restate returns the cause with the refusal in place of the one it carries.
func Restate(cause, refusal error) error {
	return &restated{error: cause, refusal: refusal}
}

func (r *restated) Unwrap() []error { return []error{r.refusal, r.error} }

// WithOpenHandles returns the facts with the resources of the refused handle's
// kind that the session has open, so the refusal can say that there is none.
func WithOpenHandles(facts map[string]any, open []string) map[string]any {
	out := make(map[string]any, len(facts)+2)
	maps.Copy(out, facts)
	out["none_open"] = len(open) == 0
	out["open_handles"] = append([]string{}, open...)
	return out
}

// AsToolReject retains the structured cause of a rendered refusal.
func AsToolReject(err error) *ToolReject {
	if err == nil {
		return nil
	}
	var tr *ToolReject
	if errors.As(err, &tr) && tr != nil {
		return tr
	}
	var creation *hitl.CreationError
	if errors.As(err, &creation) && creation != nil {
		data := creation.Parent.Facts()
		data["creation_required"] = true
		return &ToolReject{Code: policycode.SystemPathUnavailable, Data: data, BeforeEffect: true}
	}
	var coded interface{ RejectionCode() policycode.Code }
	if errors.As(err, &coded) && coded != nil {
		if code := coded.RejectionCode(); !code.IsZero() {
			return &ToolReject{Code: code, Data: map[string]any{"reason": err.Error()}}
		}
	}
	return nil
}

// RejectInvalidArguments records argument validation independently of diagnostics.
func RejectInvalidArguments(code policycode.Code, data map[string]any) *ToolReject {
	return &ToolReject{Code: code, Data: data, ArgumentValidation: true, BeforeEffect: true}
}
