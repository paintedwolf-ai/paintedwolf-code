package confine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fseffect"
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
	NativeRead  bool
}

// NewControlPlanePermit binds a completed exact-entry review to one call.
func NewControlPlanePermit(binding ControlPlaneAccessBinding, identity ControlPlaneInvocation) (*ControlPlanePermit, error) {
	if !binding.ReviewComplete() || (identity.NativeRead && (binding.Access != AccessRead || binding.EntryIdentity == "" || identity.ExecutionID == "")) || identity.SessionID == "" || identity.ToolCallID == "" {
		return nil, errors.New("control-plane access requires a reviewed entry and invocation")
	}
	return &ControlPlanePermit{binding: binding, identity: identity}, nil
}

// Revoke prevents a pending permit from being applied at launch.
func (p *ControlPlanePermit) Revoke() { p.consumed.Store(true) }

// NativeReadPath returns the reviewed path only for the bound native stage.
func (p *ControlPlanePermit) NativeReadPath(identity ControlPlaneInvocation) string {
	if p == nil || !identity.NativeRead || !p.covers(identity) || p.consumed.Load() {
		return ""
	}
	return p.binding.Path
}

// OpenNativeRead settles the one-use permission at the descriptor boundary.
func (p *ControlPlanePermit) OpenNativeRead(identity ControlPlaneInvocation, path string, scope ControlPlaneAccessScope) (*os.File, error) {
	if path == "" || p.NativeReadPath(identity) != path || !p.consumed.CompareAndSwap(false, true) {
		return nil, errors.New("control-plane read does not cover this native action")
	}
	if err := p.binding.Validate(scope); err != nil {
		return nil, err
	}
	resolved := p.binding.ResolvedPath
	return fseffect.OpenApprovedFileRead(fseffect.Location{Root: filepath.Dir(resolved), Rel: filepath.Base(resolved)}, p.binding.ParentIdentity, p.binding.EntryIdentity)
}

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

// prepareControlPlaneEntries rechecks the bound review for this exact launch.
// Only an explicitly reviewed absent write can publish a new private file.
func (c *Confinement) prepareControlPlaneEntries() error {
	if len(c.controlPlaneAccess) == 0 {
		return nil
	}
	scope := c.controlPlaneAccessScope()
	for _, binding := range c.controlPlaneAccess {
		if err := binding.Validate(scope); err != nil {
			return err
		}
	}
	c.controlPlaneAccess = slices.Clone(c.controlPlaneAccess)
	for i, binding := range c.controlPlaneAccess {
		if binding.EntryIdentity != "" {
			continue
		}
		path := binding.ResolvedPath
		loc := fseffect.Location{Root: filepath.Dir(path), Rel: filepath.Base(path)}
		identity, err := fseffect.CreateApprovedFile(loc, binding.ParentIdentity)
		if err != nil {
			return err
		}
		binding.EntryIdentity = identity
		if err := binding.Validate(scope); err != nil {
			return err
		}
		c.controlPlaneAccess[i] = binding
	}
	return nil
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
