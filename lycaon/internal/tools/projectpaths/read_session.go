package projectpaths

import (
	"context"
	"os"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
)

// ReadSession holds admitted roots open for descriptor-relative reads.
// Paths outside those roots use ResolveRead.
type ReadSession struct {
	boundary *sandbox.Boundary
	tctx     tools.ToolContext
	// admitted reports that the call's attached roots passed validation.
	admitted bool

	mu      sync.Mutex
	roots   map[string]*fseffect.ReadRoot
	closed  bool
	observe ReadObserver
}

// ReadObserver sees each file a session opens, before any byte is consumed.
// An error refuses the open; the observer must not move the file offset.
type ReadObserver func(Resolved, *os.File) error

// Observe installs the observer for every later open through this session.
func (s *ReadSession) Observe(observer ReadObserver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observe = observer
}

// SetClosedPlaces replaces the path rules for later opens, after a review of
// the call opened some of their places.
func (s *ReadSession) SetClosedPlaces(closed *pathrule.Closed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tctx.Files.ClosedPlaces = closed
}

// NewReadSession admits tctx's attached roots for the reads of one call. Every
// open through it obeys the call's path rules.
func NewReadSession(b *sandbox.Boundary, tctx tools.ToolContext) *ReadSession {
	admitted := strings.TrimSpace(tctx.Source.WorkerBranchRoot) == "" && len(tctx.Source.Roots) > 0 &&
		tools.ValidateAttachedRootsForAction(actionRootPaths(tctx)) == nil
	return &ReadSession{boundary: b, tctx: tctx, admitted: admitted, roots: map[string]*fseffect.ReadRoot{}}
}

// Resolve applies ResolveRead's rules to modelPath.
func (s *ReadSession) Resolve(ctx context.Context, modelPath string) (Resolved, error) {
	if resolved, ok, err := s.resolveBeneathRoot(ctx, modelPath); ok {
		return resolved, err
	}
	return s.ResolveChecked(ctx, modelPath)
}

// ResolveChecked retains the complete per-path checks of ResolveRead for
// captures that need the control-plane decision.
// Only attached-root admission is shared by the enclosing read session.
func (s *ReadSession) ResolveChecked(ctx context.Context, modelPath string) (Resolved, error) {
	if s.admitted {
		return resolveUnderAdmittedRoots(ctx, s.boundary, s.tctx, modelPath, sandbox.PathOpRead)
	}
	return ResolveRead(ctx, s.boundary, s.tctx, modelPath)
}

// resolveBeneathRoot places an ordinary path beneath an admitted attached
// root; ok is false for every other path.
func (s *ReadSession) resolveBeneathRoot(ctx context.Context, modelPath string) (Resolved, bool, error) {
	if !s.admitted || s.hostAddressed(modelPath) {
		return Resolved{}, false, nil
	}
	abs, root, beneath := s.placeBeneathRoot(modelPath)
	if !beneath {
		return Resolved{}, false, nil
	}
	placed, err := placeInFolder(s.tctx, root, abs, modelPath, sandbox.PathOpRead)
	if err != nil {
		return Resolved{}, true, err
	}
	if s.boundary != nil {
		if err := s.boundary.AssertReadGlobs(ctx, placed.ScopeRel, s.tctx.ProfileID()); err != nil {
			return Resolved{}, true, err
		}
	}
	return placed, true, nil
}

// placeBeneathRoot resolves modelPath against the attached roots. A path the
// roots cannot place is left to the general resolver, which reports why.
func (s *ReadSession) placeBeneathRoot(modelPath string) (abs string, root projectroot.RootRef, ok bool) {
	abs, root, err := projectroot.ResolveAbs(s.tctx.Source.Roots, s.tctx.Source.ActiveRootID, modelPath)
	if err != nil {
		return "", projectroot.RootRef{}, false
	}
	return abs, root, true
}

// hostAddressed reports a path the host's own namespaces answer before any
// attached root: agent spill output and the session scratch folder.
func (s *ReadSession) hostAddressed(modelPath string) bool {
	if host := strings.TrimSpace(s.tctx.Host.HostDataDir); host != "" {
		if _, ok := tooloutput.AgentWireSpillScopeRel(host, modelPath); ok {
			return true
		}
	}
	_, _, _, ok := sessionRel(s.tctx, modelPath)
	return ok
}

// Stat reports metadata for a path Resolve returned through the session's held root,
// following only symlinks that remain inside the root.
func (s *ReadSession) Stat(resolved Resolved) (fseffect.EntryStat, error) {
	return s.stat(resolved, true)
}

// Lstat reports no-follow metadata for a path Resolve returned through the session's held root,
// refusing symlinks in parent components that escape the root.
func (s *ReadSession) Lstat(resolved Resolved) (fseffect.EntryStat, error) {
	return s.stat(resolved, false)
}

func (s *ReadSession) stat(resolved Resolved, follow bool) (fseffect.EntryStat, error) {
	loc := resolved.EffectLocation()
	root, err := s.heldRoot(loc.Root)
	if err != nil {
		return fseffect.EntryStat{}, err
	}
	rel := loc.Rel
	if rel == "" {
		rel = "."
	}
	return root.Stat(rel, follow, nil)
}

// Open opens a path Resolve returned relative to its root's held descriptor,
// exactly as fseffect.OpenRead would open it.
func (s *ReadSession) Open(ctx context.Context, resolved Resolved) (*os.File, error) {
	s.mu.Lock()
	closed := s.tctx.Files.ClosedPlaces
	s.mu.Unlock()
	if err := admitRead(closed, resolved.Abs); err != nil {
		return nil, err
	}
	loc := resolved.EffectLocation()
	root, err := s.heldRoot(loc.Root)
	if err != nil {
		return nil, err
	}
	file, err := OpenSessionFile(ctx, s.tctx, resolved, root)
	if err != nil {
		return nil, err
	}
	if err := tools.ObserveCommandFileRead(ctx, resolved.Abs); err != nil {
		_ = file.Close()
		return nil, err
	}
	s.mu.Lock()
	observe := s.observe
	s.mu.Unlock()
	if observe != nil {
		if err := observe(resolved, file); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	return file, nil
}

func (s *ReadSession) heldRoot(path string) (*fseffect.ReadRoot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	if root := s.roots[path]; root != nil {
		return root, nil
	}
	root, err := fseffect.OpenReadRoot(path)
	if err != nil {
		return nil, err
	}
	s.roots[path] = root
	return root, nil
}

// Close releases the held roots. Files already opened stay readable.
func (s *ReadSession) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for path, root := range s.roots {
		_ = root.Close()
		delete(s.roots, path)
	}
}
