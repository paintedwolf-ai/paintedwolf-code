package capabilitygrants

import (
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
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

// LiveScopes maps each capability_request field to the widest scope of the
// live grants that give the project any of it.
func LiveScopes(grants []hitl.ApprovalGrant, projectID string, now time.Time) map[string]hitl.ApprovalGrantScope {
	scopes := map[string]hitl.ApprovalGrantScope{}
	for _, grant := range grants {
		if grant.Unavailable || grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) ||
			grant.Scope != hitl.ApprovalGrantScopeDevice && grant.ProjectID != "" && grant.ProjectID != projectID {
			continue
		}
		for _, field := range grantFields(grant.Predicate) {
			scopes[field] = WiderScope(scopes[field], grant.Scope)
		}
	}
	return scopes
}

// grantFields names the capability_request fields a predicate answers.
func grantFields(p hitl.ApprovalGrantPredicate) []string {
	var fields []string
	add := func(held bool, field string) {
		if held {
			fields = append(fields, field)
		}
	}
	add(p.Category == hitl.ApprovalGrantCategoryExecutionCapability, p.Pattern)
	add(p.Category == hitl.ApprovalGrantCategoryHostResource, "host_resources")
	add(p.Category == hitl.ApprovalGrantCategorySocketPath || p.Socket != nil, "socket_paths")
	add(p.DirectIP != nil, "direct_ip")
	if p.Path != nil {
		add(p.Path.Access.Permits(pathgrant.AccessWrite), "write_root")
		add(p.Path.Access.Permits(pathgrant.AccessRead), "read_path")
	}
	if p.LocalPort != nil {
		add(p.LocalPort.Listen, "local_listen")
		add(p.LocalPort.Connect, "loopback_connect")
	}
	return fields
}
