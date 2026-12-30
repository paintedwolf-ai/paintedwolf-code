package capabilitygrants

import (
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// State is where a session stands on one capability_request field.
type State string

const (
	StateGranted     State = "granted"
	StateRequestable State = "requestable"
	StateDenied      State = "denied"
	StateUnsupported State = "unsupported"
)

// Standing is a session's position on one capability_request field.
type Standing struct {
	Field string
	State State
	// Scope is the widest live grant's; empty without one.
	Scope hitl.ApprovalGrantScope
	// AskRequired is whether the next request asks the person. Nil when that
	// depends on what the request names.
	AskRequired *bool
}

// Call is one call's authority: the boundary its processes get and the grants
// that live around it.
type Call struct {
	Request confine.Request
	// HostResources and HostProcesses are what the call was approved to reach
	// besides its boundary.
	HostResources, HostProcesses bool
	// Confined is whether a sandbox can be set up for the session's commands.
	Confined bool
	// Live is the widest live scope of each capability, from LiveScopes.
	Live map[toolcontract.Capability]hitl.ApprovalGrantScope
	// Offered are the fields the agent's process tools accept.
	Offered []string
}

// Standings reports the call's position on every capability_request field.
// verdict is policy's answer to a request for one capability, nil when that
// depends on what the request names.
func (c Call) Standings(verdict func(toolcontract.Capability) (*hitl.ApprovalResult, error)) ([]Standing, error) {
	held, routes := c.held(), confine.SupportedRoutes()
	var out []Standing
	for _, field := range toolcontract.CapabilityRequestFields() {
		capability, _ := toolcontract.CapabilityForRequestField(field)
		scope := c.Live[capability]
		if held&capability != 0 {
			scope = WiderScope(hitl.ApprovalGrantScopeOnce, scope)
		}
		if !c.supports(routes, capability) || scope == "" && !slices.Contains(c.Offered, field) {
			out = append(out, Standing{Field: field, State: StateUnsupported})
			continue
		}
		answer, err := verdict(capability)
		if err != nil {
			return nil, err
		}
		out = append(out, standingFor(field, scope, answer))
	}
	return out, nil
}

func standingFor(field string, scope hitl.ApprovalGrantScope, answer *hitl.ApprovalResult) Standing {
	if answer != nil && answer.Denied {
		return Standing{Field: field, State: StateDenied}
	}
	standing := Standing{Field: field, State: StateRequestable, Scope: scope}
	if scope != "" {
		standing.State = StateGranted
	}
	if answer != nil {
		standing.AskRequired = new(answer.Required())
	}
	return standing
}

// held gathers the capabilities the call carries itself.
func (c Call) held() toolcontract.Capability {
	var held toolcontract.Capability
	carry := func(present bool, capability toolcontract.Capability) {
		if present {
			held |= capability
		}
	}
	req := c.Request
	carry(c.HostResources, toolcontract.CapabilityHostResource)
	carry(len(req.SocketGrants) > 0, toolcontract.CapabilitySocket)
	carry(req.ProcessControl || c.HostProcesses, toolcontract.CapabilityProcessControl)
	carry(req.CredentialStore, toolcontract.CapabilityCredentialStore)
	carry(req.HostExecution, toolcontract.CapabilityHostExecution)
	carry(req.Egress == confine.EgressDirectIP, toolcontract.CapabilityDirectIP)
	carry(req.LocalListen, toolcontract.CapabilityLocalListen)
	carry(req.LoopbackConnect, toolcontract.CapabilityLoopbackConnect)
	carry(len(req.GrantedWriteRoots)+len(req.GrantedWriteFiles) > 0, toolcontract.CapabilityWriteRoot)
	carry(len(req.GrantedReadRoots)+len(req.GrantedReadFiles) > 0, toolcontract.CapabilityReadPath)
	return held
}

// supports reports whether the session's boundary can carry a capability. Only
// host execution runs without one, and only these two are refused for want of
// one that applies.
func (c Call) supports(routes confine.RouteSupport, capability toolcontract.Capability) bool {
	switch capability {
	case toolcontract.CapabilityHostExecution:
		return true
	case toolcontract.CapabilityProcessControl, toolcontract.CapabilityCredentialStore:
		return routes.ProcessSandbox && c.Confined
	case toolcontract.CapabilitySocket:
		return routes.UnixSocketGrants
	case toolcontract.CapabilityDirectIP:
		return routes.DirectIP
	default:
		return routes.ProcessSandbox
	}
}

var scopeWidth = []hitl.ApprovalGrantScope{
	hitl.ApprovalGrantScopeOnce, hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantScopeProject, hitl.ApprovalGrantScopeDevice,
}

// WiderScope returns the wider of two grant scopes; empty is narrowest.
func WiderScope(a, b hitl.ApprovalGrantScope) hitl.ApprovalGrantScope {
	if slices.Index(scopeWidth, b) > slices.Index(scopeWidth, a) {
		return b
	}
	return a
}

// LiveScopes maps each requestable capability to the widest scope of the
// live grants that give the project any of it.
func LiveScopes(grants []hitl.ApprovalGrant, projectID string, now time.Time) map[toolcontract.Capability]hitl.ApprovalGrantScope {
	scopes := map[toolcontract.Capability]hitl.ApprovalGrantScope{}
	for _, grant := range grants {
		if grant.Unavailable || grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) ||
			grant.Scope != hitl.ApprovalGrantScopeDevice && grant.ProjectID != "" && grant.ProjectID != projectID {
			continue
		}
		for _, capability := range grantedCapabilities(grant.Predicate) {
			scopes[capability] = WiderScope(scopes[capability], grant.Scope)
		}
	}
	return scopes
}

// grantedCapabilities lists the capabilities a predicate answers for.
func grantedCapabilities(p hitl.ApprovalGrantPredicate) []toolcontract.Capability {
	var granted []toolcontract.Capability
	add := func(held bool, capability toolcontract.Capability) {
		if held {
			granted = append(granted, capability)
		}
	}
	if p.Category == hitl.ApprovalGrantCategoryExecutionCapability {
		capability, known := toolcontract.CapabilityForRequestField(p.Pattern)
		add(known, capability)
	}
	add(p.Category == hitl.ApprovalGrantCategoryHostResource, toolcontract.CapabilityHostResource)
	add(p.Category == hitl.ApprovalGrantCategorySocketPath || p.Socket != nil, toolcontract.CapabilitySocket)
	add(p.DirectIP != nil, toolcontract.CapabilityDirectIP)
	if p.Path != nil {
		add(p.Path.Access.Permits(pathgrant.AccessWrite), toolcontract.CapabilityWriteRoot)
		add(p.Path.Access.Permits(pathgrant.AccessRead), toolcontract.CapabilityReadPath)
	}
	if p.LocalPort != nil {
		add(p.LocalPort.Listen, toolcontract.CapabilityLocalListen)
		add(p.LocalPort.Connect, toolcontract.CapabilityLoopbackConnect)
	}
	return granted
}
