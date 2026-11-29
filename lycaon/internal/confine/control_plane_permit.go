package confine

import (
	"errors"
	"sync/atomic"
)

// ControlPlanePermit carries one reviewed access to the launch that requested it.
type ControlPlanePermit struct {
	binding  ControlPlaneAccessBinding
	identity ControlPlaneInvocation
	consumed atomic.Bool
}

// ControlPlaneInvocation follows the host's requesting tool call.
type ControlPlaneInvocation struct {
	ProjectID   string
	SessionID   string
	ToolCallID  string
	ExecutionID string
}

// NewControlPlaneReadPermit binds a completed exact read review to one call.
func NewControlPlaneReadPermit(binding ControlPlaneAccessBinding, identity ControlPlaneInvocation) (*ControlPlanePermit, error) {
	if binding.Access != AccessRead {
		return nil, errors.New("control-plane read requires a reviewed read")
	}
	return newControlPlanePermit(binding, identity)
}

// NewControlPlaneWritePermit binds an existing exact write target to one call.
func NewControlPlaneWritePermit(binding ControlPlaneAccessBinding, identity ControlPlaneInvocation) (*ControlPlanePermit, error) {
	if binding.Access != AccessWrite {
		return nil, errors.New("control-plane write requires a reviewed write")
	}
	return newControlPlanePermit(binding, identity)
}

func newControlPlanePermit(binding ControlPlaneAccessBinding, identity ControlPlaneInvocation) (*ControlPlanePermit, error) {
	if !binding.existingReviewComplete() || identity.SessionID == "" || identity.ToolCallID == "" {
		return nil, errors.New("control-plane access requires a reviewed existing entry and invocation")
	}
	return &ControlPlanePermit{binding: binding, identity: identity}, nil
}

// Revoke prevents a pending permit from being applied at launch.
func (p *ControlPlanePermit) Revoke() { p.consumed.Store(true) }

func (p *ControlPlanePermit) covers(identity ControlPlaneInvocation) bool {
	if p.identity.ExecutionID == "" {
		identity.ExecutionID = ""
	}
	return p.identity == identity
}

func (c *Confinement) bindControlPlaneAccess(command EgressCommand) error {
	if len(c.ControlPlanePermits) == 0 {
		return nil
	}
	if c.HostExecution || len(c.ControlPlanePermits) > MaxProtectedPathGrants {
		return errors.New("control-plane access requires one confined launch")
	}
	scope := c.controlPlaneAccessScope()
	identity := ControlPlaneInvocation{
		ProjectID: command.ProjectID, SessionID: command.SessionID, ToolCallID: command.ToolCallID, ExecutionID: command.ActionID,
	}
	for _, permit := range c.ControlPlanePermits {
		if permit == nil || !permit.covers(identity) || permit.consumed.Load() {
			return errors.New("control-plane review does not cover this launch")
		}
		if err := permit.binding.Validate(scope); err != nil {
			return err
		}
	}
	grants := make([]ControlPlaneAccessBinding, 0, len(c.ControlPlanePermits))
	for _, permit := range c.ControlPlanePermits {
		if !permit.consumed.CompareAndSwap(false, true) {
			return errors.New("control-plane review was already used")
		}
		grants = append(grants, permit.binding)
	}
	c.controlPlaneAccess = grants
	return nil
}

func (c Confinement) controlPlaneAccessScope() ControlPlaneAccessScope {
	return ControlPlaneAccessScope{
		Roots: c.Roots, View: c.View, SessionScratch: c.Workspaces.SessionScratch, SessionOutput: c.sessionOutputRoot,
	}
}

// addControlPlaneAccess opens exact reviewed entries after the path floors.
func addControlPlaneAccess(rules *FilesystemRules, c Confinement) {
	if len(c.controlPlaneAccess) == 0 {
		return
	}
	reads := make(map[string]bool)
	for _, grant := range c.controlPlaneAccess {
		if grant.Access == AccessRead {
			reads[grant.ResolvedPath] = true
		}
	}
	var readPaths []string
	for _, grant := range c.controlPlaneAccess {
		path := grant.ResolvedPath
		if grant.Access == AccessRead {
			readPaths = append(readPaths, path)
			continue
		}
		rules.add(fsRule{
			op: opWriteData, allow: true, matches: literalMatches([]string{path}, ""),
			controlPlaneWrite: true, writeOnly: !reads[path],
		})
	}
	rules.add(fsRule{op: opRead, allow: true, matches: literalMatches(readPaths, "")})
	if len(readPaths) == 0 {
		return
	}
	parents := traversalAncestors(
		append(controlPlaneReadDenyRootsResolved(), resolveEach(c.View.DeniedPaths)...),
		readPaths,
	)
	rules.add(fsRule{op: opReadMetadata, allow: true, matches: literalMatches(parents, "")})
}
