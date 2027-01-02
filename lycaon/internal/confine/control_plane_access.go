package confine

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/socketref"
)

// ControlPlaneSubject identifies host-managed state named by an exact access review.
type ControlPlaneSubject string

const (
	ControlPlaneStateTree       ControlPlaneSubject = "state_tree"
	ControlPlaneLauncher        ControlPlaneSubject = "launcher"
	ControlPlanePlacement       ControlPlaneSubject = "placement"
	ControlPlaneViewStorage     ControlPlaneSubject = "view_storage"
	ControlPlaneSocketReference ControlPlaneSubject = "socket_reference"
	ControlPlaneRawDisk         ControlPlaneSubject = "raw_disk"
	ControlPlaneProjectRecovery ControlPlaneSubject = "project_recovery"
)

// ControlPlaneAccessScope holds trusted action scope used by the existing floors.
type ControlPlaneAccessScope struct {
	Roots          []string
	View           ViewBoundary
	SessionScratch string
	SessionOutput  string
}

// ControlPlaneAccessBinding freezes the exact subject and directory entry
// presented for review. It describes an entry, without conferring authority.
type ControlPlaneAccessBinding struct {
	Path           string              `json:"path"`
	ResolvedPath   string              `json:"resolved_path"`
	Subject        ControlPlaneSubject `json:"subject"`
	Access         FilesystemAccess    `json:"access"`
	ParentIdentity string              `json:"parent_identity"`
	EntryIdentity  string              `json:"entry_identity,omitempty"`
}

// CaptureControlPlaneAccess records a reviewable regular file or special node.
// A missing file can be reviewed for creation if its parent already exists.
func CaptureControlPlaneAccess(path string, access FilesystemAccess, scope ControlPlaneAccessScope) (ControlPlaneAccessBinding, error) {
	if reason := protectedPathSyntaxReason(path); reason != "" || filepath.Clean(path) != path {
		return ControlPlaneAccessBinding{}, errors.New("control-plane access requires a clean absolute path")
	}
	if access != AccessRead && access != AccessWrite {
		return ControlPlaneAccessBinding{}, errors.New("control-plane access requires a read or write")
	}
	parent, ok := fspath.CanonicalPathOrMissing(filepath.Dir(path))
	if !ok {
		return ControlPlaneAccessBinding{}, errors.New("control-plane access parent cannot be resolved")
	}
	resolved := filepath.Join(parent, filepath.Base(path))
	subject := scope.classify(resolved, access)
	if subject == "" {
		return ControlPlaneAccessBinding{}, errors.New("path is outside the control plane")
	}
	parentIdentity, err := fspath.EntryIdentity(parent)
	if err != nil {
		return ControlPlaneAccessBinding{}, err
	}
	entryIdentity, err := controlPlaneEntryIdentity(resolved, access, subject)
	if err != nil {
		return ControlPlaneAccessBinding{}, err
	}
	return ControlPlaneAccessBinding{
		Path: path, ResolvedPath: resolved, Subject: subject, Access: access,
		ParentIdentity: parentIdentity, EntryIdentity: entryIdentity,
	}, nil
}

// ExactReadAsksInScope reports a protected path in scope whose content a
// person can release: a regular file that holds no credentials, read by itself
// under its exact name.
func ExactReadAsksInScope(path string, scope ControlPlaneAccessScope) bool {
	if protectedpath.IsCredentialFile(path) {
		return false
	}
	binding, err := CaptureControlPlaneAccess(path, AccessRead, scope)
	return err == nil && !protectedpath.IsCredentialFile(binding.ResolvedPath)
}

// ExactReadAsks reports a protected path whose content a person can release: a
// regular file that holds no credentials, read by itself under its exact name.
func ExactReadAsks(path, sessionScratch, sessionOutput string) bool {
	return ExactReadAsksInScope(path, ControlPlaneAccessScope{SessionScratch: sessionScratch, SessionOutput: sessionOutput})
}

// ReviewComplete checks the durable shape of a review. A missing regular file
// requires an explicit creation review and an already existing parent.
func (b ControlPlaneAccessBinding) ReviewComplete() bool {
	if b.Access != AccessRead && b.Access != AccessWrite {
		return false
	}
	switch b.Subject {
	case ControlPlaneStateTree, ControlPlanePlacement, ControlPlaneViewStorage, ControlPlaneProjectRecovery:
	case ControlPlaneLauncher, ControlPlaneSocketReference, ControlPlaneRawDisk:
		if b.EntryIdentity == "" {
			return false
		}
	default:
		return false
	}
	return (b.EntryIdentity != "" || b.Access == AccessWrite) && b.ParentIdentity != "" &&
		protectedPathSyntaxReason(b.Path) == "" && filepath.Clean(b.Path) == b.Path &&
		protectedPathSyntaxReason(b.ResolvedPath) == "" && filepath.Clean(b.ResolvedPath) == b.ResolvedPath
}

// Validate detects a changed subject, symlink, parent, or entry. An absent file
// becoming present also changes the reviewed identity.
func (b ControlPlaneAccessBinding) Validate(scope ControlPlaneAccessScope) error {
	actual, err := CaptureControlPlaneAccess(b.Path, b.Access, scope)
	if err != nil {
		return err
	}
	if actual != b {
		return errors.New("control-plane access target changed after review")
	}
	return nil
}

func controlPlaneEntryIdentity(path string, access FilesystemAccess, subject ControlPlaneSubject) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) && access == AccessWrite &&
			subject != ControlPlaneSocketReference && subject != ControlPlaneRawDisk && subject != ControlPlaneLauncher {
			return "", nil
		}
		return "", err
	}
	mode := info.Mode()
	match := mode.IsRegular()
	switch subject {
	case ControlPlaneStateTree, ControlPlaneLauncher, ControlPlanePlacement, ControlPlaneViewStorage, ControlPlaneProjectRecovery:
	case ControlPlaneSocketReference:
		match = mode&os.ModeSocket != 0
	case ControlPlaneRawDisk:
		match = mode&os.ModeDevice != 0
	}
	if !match {
		return "", errors.New("control-plane entry is not a reviewable file or device")
	}
	return fspath.EntryIdentity(path)
}

func (s ControlPlaneAccessScope) classify(resolved string, access FilesystemAccess) ControlPlaneSubject {
	if WithinSessionDirectory(resolved, s.SessionScratch) || (access == AccessRead && WithinSessionDirectory(resolved, s.SessionOutput)) {
		return ""
	}
	if executable, err := os.Executable(); err == nil && PathEqual(resolved, fspath.CanonicalPath(executable)) {
		return ControlPlaneLauncher
	}
	if pattern := socketref.ControlPlanePathPattern(); pattern != "" {
		if matched, _ := regexp.MatchString(pattern, resolved); matched {
			return ControlPlaneSocketReference
		}
	}
	if isControlPlaneRawDisk(resolved) {
		return ControlPlaneRawDisk
	}
	if s.InRecoveryStore(resolved) {
		return ControlPlaneProjectRecovery
	}
	viewAllowed := s.View.ReopenedPaths
	if access == AccessRead {
		viewAllowed = append(slices.Clone(viewAllowed), s.View.ReopenedReadPaths...)
	}
	if underAny(resolved, resolveEach(s.View.DeniedPaths)) && !underAny(resolved, resolveEach(viewAllowed)) {
		return ControlPlaneViewStorage
	}
	current := CurrentControlPlane()
	if !current.Contains(resolved) {
		return ""
	}
	if len(current.Tops) > 1 && underAny(resolved, current.Tops[1:]) {
		return ControlPlanePlacement
	}
	return ControlPlaneStateTree
}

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
		Roots: c.Roots, View: c.View, SessionScratch: c.Workspaces.SessionScratch, SessionOutput: c.Workspaces.SessionOutput,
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
		identity, _, err := fseffect.CreateApprovedFile(loc, binding.ParentIdentity, 0o600)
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
