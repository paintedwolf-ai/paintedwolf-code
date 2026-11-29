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
	if !binding.ReadReviewComplete() || identity.SessionID == "" || identity.ToolCallID == "" {
		return nil, errors.New("control-plane read requires a reviewed invocation")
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
	reads := make([]ControlPlaneAccessBinding, 0, len(c.ControlPlanePermits))
	for _, permit := range c.ControlPlanePermits {
		if !permit.consumed.CompareAndSwap(false, true) {
			return errors.New("control-plane review was already used")
		}
		reads = append(reads, permit.binding)
	}
	c.controlPlaneReads = reads
	return nil
}

func (c Confinement) controlPlaneAccessScope() ControlPlaneAccessScope {
	return ControlPlaneAccessScope{
		Roots: c.Roots, View: c.View, SessionScratch: c.Workspaces.SessionScratch, SessionOutput: c.sessionOutputRoot,
	}
}

// addControlPlaneReads opens only the reviewed entries after all read floors.
func addControlPlaneReads(rules *FilesystemRules, c Confinement) {
	if len(c.controlPlaneReads) == 0 {
		return
	}
	var paths []string
	for _, grant := range c.controlPlaneReads {
		paths = append(paths, grant.ResolvedPath)
	}
	rules.add(fsRule{op: opRead, allow: true, matches: literalMatches(paths, "")})
	parents := traversalAncestors(
		append(controlPlaneReadDenyRootsResolved(), resolveEach(c.View.DeniedPaths)...),
		paths,
	)
	rules.add(fsRule{op: opReadMetadata, allow: true, matches: literalMatches(parents, "")})
}
