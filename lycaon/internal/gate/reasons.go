package gate

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ProcessAccess names a host-resolved native process operation.
type ProcessAccess string

const (
	ProcessAccessList   ProcessAccess = "list"
	ProcessAccessSignal ProcessAccess = "signal"
)

// AllProcessAccessValues returns every declared native process operation.
func AllProcessAccessValues() []ProcessAccess {
	return []ProcessAccess{ProcessAccessList, ProcessAccessSignal}
}

// ParseProcessAccess maps a raw operation name to a declared ProcessAccess.
func ParseProcessAccess(raw string) (ProcessAccess, bool) {
	switch ProcessAccess(strings.TrimSpace(raw)) {
	case ProcessAccessList:
		return ProcessAccessList, true
	case ProcessAccessSignal:
		return ProcessAccessSignal, true
	default:
		return "", false
	}
}

// Declared gate fact keys shared by producers and card/review consumers.
const (
	FactKeyBoundaryExecution       = "boundary.execution"
	FactKeyFileExists              = "file.exists"
	FactKeyDestinationState        = "destination.state"
	FactKeySessionState            = "session.state"
	FactKeyEffectClass             = "effect.class"
	FactKeySecretIssuerUnverified  = "secret.issuer_unverified"
)

var leadFactKeys = []string{
	FactKeyFileExists,
	FactKeyDestinationState,
	FactKeySessionState,
	FactKeyEffectClass,
}

// LeadFactKeys returns the declared approval-card lead fact keys in priority order.
func LeadFactKeys() []string {
	return slices.Clone(leadFactKeys)
}

// IsExecutionBoundary reports whether this cited fact represents an execution-boundary gate.
func (f Fact) IsExecutionBoundary() bool {
	return f.Key == FactKeyBoundaryExecution
}

// IsExecutionBoundary reports whether the decision cites an execution-boundary fact.
func (d *Decision) IsExecutionBoundary() bool {
	if d == nil {
		return false
	}
	for _, f := range d.Cited {
		if f.IsExecutionBoundary() {
			return true
		}
	}
	return false
}

// UnobservedChannelKind identifies the declared subject class of an unobserved-channel gate.
type UnobservedChannelKind string

const (
	UnobservedHostExecution   UnobservedChannelKind = "host_execution"
	UnobservedProcessControl  UnobservedChannelKind = "process_control"
	UnobservedCredentialStore UnobservedChannelKind = "credential_store"
	UnobservedNativeProcess   UnobservedChannelKind = "native_process"
	UnobservedDirectIP        UnobservedChannelKind = "direct_ip"
	UnobservedUnconfined      UnobservedChannelKind = "unconfined"
	UnobservedSockets         UnobservedChannelKind = "socket"
)

// UnobservedChannelSpec declares the host properties for one unobserved-channel kind.
type UnobservedChannelSpec struct {
	Kind             UnobservedChannelKind
	ExactActionQuiet bool
	ElevatedEffect   api.ElevatedAccessEffect
	QuietLabel       string
}

var unobservedChannelSpecs = map[UnobservedChannelKind]UnobservedChannelSpec{
	UnobservedHostExecution: {
		Kind:             UnobservedHostExecution,
		ExactActionQuiet: true,
		ElevatedEffect:   api.ElevatedAccessEffectHostExecution,
		QuietLabel:       "this exact command outside the sandbox",
	},
	UnobservedProcessControl: {
		Kind:             UnobservedProcessControl,
		ExactActionQuiet: true,
		ElevatedEffect:   api.ElevatedAccessEffectProcessControl,
		QuietLabel:       "this exact command with process control",
	},
	UnobservedCredentialStore: {
		Kind:             UnobservedCredentialStore,
		ExactActionQuiet: true,
		ElevatedEffect:   api.ElevatedAccessEffectCredentialStore,
		QuietLabel:       "this exact command reading the OS credential store",
	},
	UnobservedNativeProcess: {
		Kind:             UnobservedNativeProcess,
		ExactActionQuiet: true,
	},
	UnobservedDirectIP: {
		Kind:           UnobservedDirectIP,
		ElevatedEffect: api.ElevatedAccessEffectDirectNetwork,
		QuietLabel:     "direct network access",
	},
	UnobservedUnconfined: {
		Kind:           UnobservedUnconfined,
		ElevatedEffect: api.ElevatedAccessEffectHostExecution,
		QuietLabel:     "commands that run unconfined",
	},
	UnobservedSockets: {
		Kind:           UnobservedSockets,
		ElevatedEffect: api.ElevatedAccessEffectLocalService,
		QuietLabel:     "this local service",
	},
}

// AllUnobservedChannelKinds returns every declared unobserved-channel kind.
func AllUnobservedChannelKinds() []UnobservedChannelKind {
	return []UnobservedChannelKind{
		UnobservedHostExecution,
		UnobservedProcessControl,
		UnobservedCredentialStore,
		UnobservedNativeProcess,
		UnobservedDirectIP,
		UnobservedUnconfined,
		UnobservedSockets,
	}
}

// UnobservedChannelSpecFor looks up the declared properties of kind.
func UnobservedChannelSpecFor(kind UnobservedChannelKind) (UnobservedChannelSpec, bool) {
	spec, ok := unobservedChannelSpecs[kind]
	return spec, ok
}

// Reason is a structured approval-gate firing reason.
type Reason struct {
	Gate           api.ApprovalGate
	Subject        string
	UnobservedKind UnobservedChannelKind
	ProcessAccess  ProcessAccess
	FileMode       FileMode
	FileDir        string
	RuleCategory   string
	RulePattern    string
}

// Segment formats the canonical "gate:subject" reason segment.
func (r Reason) Segment() string {
	if r.Gate == "" || r.Subject == "" {
		return ""
	}
	return string(r.Gate) + ":" + r.Subject
}

// ExactActionQuiet reports whether quieting this reason must bind to the exact action digest.
func (r Reason) ExactActionQuiet() bool {
	if ExactActionQuiet(r.Gate) {
		return true
	}
	if r.Gate == api.GateUnobservedChannel {
		spec, ok := UnobservedChannelSpecFor(r.UnobservedKind)
		return ok && spec.ExactActionQuiet
	}
	return false
}

// ElevatedEffects returns the elevated-access descriptors implied by this reason.
func (r Reason) ElevatedEffects() []api.ElevatedAccessEffect {
	if r.Gate != api.GateUnobservedChannel {
		return nil
	}
	if r.UnobservedKind == UnobservedNativeProcess {
		if r.ProcessAccess == ProcessAccessSignal {
			return []api.ElevatedAccessEffect{api.ElevatedAccessEffectProcessControl}
		}
		return nil
	}
	spec, ok := UnobservedChannelSpecFor(r.UnobservedKind)
	if !ok || spec.ElevatedEffect == "" {
		return nil
	}
	return []api.ElevatedAccessEffect{spec.ElevatedEffect}
}

// ParseReasonSegment decodes one "gate:subject" segment into a structured Reason.
func ParseReasonSegment(segment string) (Reason, bool) {
	gateName, rest, ok := strings.Cut(strings.TrimSpace(segment), ":")
	if !ok || gateName == "" {
		return Reason{}, false
	}
	r := Reason{
		Gate:    api.ApprovalGate(gateName),
		Subject: rest,
	}
	switch r.Gate {
	case api.GateUnobservedChannel:
		switch {
		case rest == string(UnobservedHostExecution):
			r.UnobservedKind = UnobservedHostExecution
		case rest == string(UnobservedProcessControl):
			r.UnobservedKind = UnobservedProcessControl
		case rest == string(UnobservedCredentialStore):
			r.UnobservedKind = UnobservedCredentialStore
		case rest == string(UnobservedDirectIP):
			r.UnobservedKind = UnobservedDirectIP
		case rest == string(UnobservedUnconfined):
			r.UnobservedKind = UnobservedUnconfined
		case strings.HasPrefix(rest, UnobservedSocketsPrefix):
			r.UnobservedKind = UnobservedSockets
		case strings.HasPrefix(rest, string(UnobservedNativeProcess)+":"):
			r.UnobservedKind = UnobservedNativeProcess
			op, _ := strings.CutPrefix(rest, string(UnobservedNativeProcess)+":")
			r.ProcessAccess = ProcessAccess(op)
		}
	case api.GateOutsideRootsWrite, api.GateOutsideRootsRead:
		if mode, dir, split := strings.Cut(rest, ":"); split {
			r.FileMode = FileMode(mode)
			r.FileDir = dir
		}
	case api.GateUserRule:
		if category, pattern, split := strings.Cut(rest, ":"); split {
			r.RuleCategory = category
			r.RulePattern = pattern
		}
	case api.GateAgentPolicyChange, api.GateSecretOutbound, api.GateConsentDrift,
		api.GateRemotePackageExecution, api.GateRemotePackageExecutionKnown,
		api.GateAuthorityMisuse, api.GateSensitiveLocation, api.GateSecretExposedOutbound,
		api.GateAgentChosenOutbound, api.GateFirstHost, api.GateMCPUnleased,
		api.GateExplicitApprovalRequest, api.GateCapabilityWidening, api.GateIncompleteFacts:
	}
	return r, true
}

// ParsedReasons returns the structured reasons carried by d, falling back to
// parsing ReasonSegments when a decision was constructed with ReasonKey only.
func (d *Decision) ParsedReasons() []Reason {
	if d == nil {
		return nil
	}
	if len(d.Reasons) > 0 {
		return slices.Clone(d.Reasons)
	}
	segments := d.ReasonSegments()
	if len(segments) == 0 {
		return nil
	}
	out := make([]Reason, 0, len(segments))
	for _, seg := range segments {
		if r, ok := ParseReasonSegment(seg); ok {
			out = append(out, r)
		}
	}
	return out
}
