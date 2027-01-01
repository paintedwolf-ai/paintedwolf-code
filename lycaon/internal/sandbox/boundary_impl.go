package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// ErrToolNotAllowedByProfile classifies a profile allow-list rejection.
var ErrToolNotAllowedByProfile = errors.New("tool not allowed by profile")

// ReconcilePath is the recorded destination of one contested change.
type ReconcilePath struct {
	Root string
	Rel  string
}

// MergeReconcileAllowlister permits writes on active overlay-promote conflict
// paths by a profile that declares merge_reconcile_writes.
type MergeReconcileAllowlister interface {
	Allowed(ctx context.Context, sessionID, projectDir, relPath string) (bool, error)
}

// ProfileSource resolves tool profiles for one session evaluation.
// Nil or a nil/empty return keeps the boot-time profile map.
type ProfileSource func(ctx context.Context, sessionID string) []ToolProfile

// Boundary implements SandboxBoundary using sandbox.yaml and tool profiles.
type Boundary struct {
	cfg            Config
	profiles       map[string]ToolProfile
	profileSource  ProfileSource
	pathScopes     PathScopeRegistry
	mergeReconcile MergeReconcileAllowlister
}

// NewBoundary constructs a sandbox boundary from config and profiles.
func NewBoundary(cfg Config, profiles []ToolProfile) *Boundary {
	m := make(map[string]ToolProfile, len(profiles))
	for _, p := range profiles {
		m[p.ID] = p
	}
	return &Boundary{cfg: cfg, profiles: m}
}

// SetMergeReconcileAllowlister sets session conflict-path write overrides.
func (b *Boundary) SetMergeReconcileAllowlister(l MergeReconcileAllowlister) {
	if b == nil {
		return
	}
	b.mergeReconcile = l
}

// SetPathScopes wires named path scopes for AssertNamedWriteScope.
func (b *Boundary) SetPathScopes(reg PathScopeRegistry) {
	if b == nil {
		return
	}
	b.pathScopes = reg
}

// SetProfileSource installs a per-session profile resolver. Nil clears it.
func (b *Boundary) SetProfileSource(src ProfileSource) {
	if b == nil {
		return
	}
	b.profileSource = src
}

func (b *Boundary) lookupProfile(ctx context.Context, profileID string) (ToolProfile, bool) {
	if b == nil {
		return ToolProfile{}, false
	}
	if snap, ok := toolProfileSnapshotFromContext(ctx); ok && snap.boundary == b && snap.profile.ID == profileID {
		return snap.profile, !snap.missing
	}
	if b.profileSource != nil {
		if sid := SessionIDFromContext(ctx); sid != "" {
			for _, p := range b.profileSource(ctx, sid) {
				if p.ID == profileID {
					return p, true
				}
			}
		}
	}
	prof, ok := b.profiles[profileID]
	return prof, ok
}

// WithToolProfileSnapshot pins one effective profile for a tool invocation.
func (b *Boundary) WithToolProfileSnapshot(ctx context.Context, profileID string) (context.Context, error) {
	if b == nil {
		return ctx, nil
	}
	// A nested capture must preserve the identity of the original lookup,
	// even if the caller has since changed its context session.
	if snap, ok := toolProfileSnapshotFromContext(ctx); ok && snap.boundary == b && snap.profile.ID == profileID && !snap.missing {
		return ctx, nil
	}
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return ctx, fmt.Errorf("unknown tool profile %q", profileID)
	}
	// A nested capture must preserve the identity of the original lookup,
	// even if the caller has since changed its context session.
	if snap, ok := toolProfileSnapshotFromContext(ctx); ok && snap.boundary == b && snap.profile.ID == profileID {
		return ctx, nil
	}
	return withToolProfileSnapshot(ctx, toolProfileSnapshot{session: SessionIDFromContext(ctx), boundary: b, profile: prof.clone()}), nil
}

// WithListingProfile pins both successful and missing profile lookups for one tool list.
func (b *Boundary) WithListingProfile(ctx context.Context, profileID string) context.Context {
	frozen, err := b.WithToolProfileSnapshot(ctx, profileID)
	if err == nil {
		return frozen
	}
	return withToolProfileSnapshot(ctx, toolProfileSnapshot{session: SessionIDFromContext(ctx), boundary: b, profile: ToolProfile{ID: profileID}, missing: true})
}

// NamedWriteGlobs returns the configured allow globs for a named scope.
func (b *Boundary) NamedWriteGlobs(scopeName string) []string {
	_, write, _ := ResolveScopeGlobs(b.pathScopes, scopeName)
	return write
}

// AssertNamedWriteScope enforces a named path scope.
func (b *Boundary) AssertNamedWriteScope(ctx context.Context, projectDir, relPath, scopeName string) error {
	if err := b.AssertPathAllowed(ctx, projectDir, relPath, PathOpWrite); err != nil {
		return err
	}
	return b.AssertNamedWriteGlobs(ctx, relPath, scopeName)
}

// AssertNamedWriteGlobs enforces a named path scope's globs alone, for a path
// whose parent containment the caller already verified without following the
// final component.
func (b *Boundary) AssertNamedWriteGlobs(ctx context.Context, relPath, scopeName string) error {
	if strings.ContainsRune(relPath, 0) {
		return fmt.Errorf("path contains NUL byte")
	}
	if settingsoverlay.IsRecoveryRelPath(relPath) || settingsoverlay.HasRecoverySegment(relPath) {
		return fmt.Errorf("%w: %q", ErrPathEscape, relPath)
	}
	if b.pathScopes == nil {
		return fmt.Errorf("path scopes not configured")
	}
	scope, ok := b.pathScopes[scopeName]
	if !ok {
		return fmt.Errorf("unknown path scope %q", scopeName)
	}
	return CheckWriteInScope(scope, scopeName, branchFoldersFromContext(ctx).within(relPath))
}

// AssertPathAllowed validates a relative path for read/write/edit within projectDir.
func (b *Boundary) AssertPathAllowed(_ context.Context, projectDir, relPath string, _ PathOp) error {
	_, err := b.allowedPath(projectDir, relPath)
	return err
}

func (b *Boundary) allowedPath(projectDir, relPath string) (string, error) {
	if strings.TrimSpace(projectDir) == "" && b.cfg.ProjectRootRequired {
		return "", fmt.Errorf("project root is required")
	}
	if strings.ContainsRune(relPath, 0) {
		return "", fmt.Errorf("path contains NUL byte")
	}
	if settingsoverlay.IsRecoveryRelPath(relPath) || settingsoverlay.HasRecoverySegment(relPath) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, relPath)
	}
	return b.resolveAbs(projectDir, relPath, true)
}

// AssertReadScope enforces profile read scope when configured.
func (b *Boundary) AssertReadScope(ctx context.Context, projectDir, relPath, profileID string) error {
	reached, err := b.allowedPath(projectDir, relPath)
	if err != nil {
		return err
	}
	if err := b.AssertReadGlobs(ctx, relPath, profileID); err != nil {
		return err
	}
	return b.AssertReachedReadScope(ctx, projectDir, relPath, reached, profileID)
}

// AssertReachedReadScope checks the resolved name after admitting the requested spelling.
// Descriptor-based readers use the name of the open object.
func (b *Boundary) AssertReachedReadScope(ctx context.Context, projectDir, relPath, reached, profileID string) error {
	root, err := filepath.Abs(projectDir)
	if err != nil {
		return err
	}
	if filepath.Join(root, relPath) == reached {
		return nil
	}
	actual, err := filepath.Rel(filepath.FromSlash(fspath.CanonicalPath(root)), reached)
	if err != nil || !filepath.IsLocal(actual) {
		return fmt.Errorf("%w: %q", ErrPathEscape, relPath)
	}
	if actual == filepath.Clean(relPath) {
		return nil
	}
	return b.AssertReadGlobs(ctx, filepath.ToSlash(actual), profileID)
}

// AssertReadGlobs enforces the profile's read globs alone, for a path whose
// containment the caller enforces with a descriptor-relative open.
func (b *Boundary) AssertReadGlobs(ctx context.Context, relPath, profileID string) error {
	if strings.ContainsRune(relPath, 0) {
		return fmt.Errorf("path contains NUL byte")
	}
	if settingsoverlay.IsRecoveryRelPath(relPath) || settingsoverlay.HasRecoverySegment(relPath) {
		return newOutsideReadScope(relPath, profileID)
	}
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return fmt.Errorf("unknown tool profile %q", profileID)
	}
	if !resolveScope(ctx, prof.ReadGlobs).allows(relPath) {
		return newOutsideReadScope(relPath, profileID)
	}
	return nil
}

// WriteScopeForProfile returns usable patterns for diagnostics and separately
// indicates whether the copy fast path must enforce per-entry authorization.
// A missing profile or a configured scope without usable rules is restricted.
func (b *Boundary) WriteScopeForProfile(ctx context.Context, profileID string) (patterns []string, restricted bool) {
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return nil, true
	}
	scope := resolveScope(ctx, prof.WriteGlobs)
	return scope.patterns, scope.configured
}

// AssertWriteScope enforces profile write scope when configured.
func (b *Boundary) AssertWriteScope(ctx context.Context, projectDir, relPath, profileID string) error {
	if err := b.AssertPathAllowed(ctx, projectDir, relPath, PathOpWrite); err != nil {
		return err
	}
	return b.AssertWriteGlobs(ctx, projectDir, relPath, profileID)
}

// AssertWriteGlobs enforces the profile's write globs and turn write pin alone,
// for a path whose parent containment the caller already verified without
// following the final component.
func (b *Boundary) AssertWriteGlobs(ctx context.Context, projectDir, relPath, profileID string) error {
	if strings.ContainsRune(relPath, 0) {
		return fmt.Errorf("path contains NUL byte")
	}
	if settingsoverlay.IsRecoveryRelPath(relPath) || settingsoverlay.HasRecoverySegment(relPath) {
		return newOutsideWriteScope(relPath, profileID)
	}
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return fmt.Errorf("unknown tool profile %q", profileID)
	}
	scope := resolveScope(ctx, prof.WriteGlobs)
	if !scope.allows(relPath) {
		sid := SessionIDFromContext(ctx)
		if len(scope.patterns) == 0 || !prof.MergeReconcileWrites || b.mergeReconcile == nil ||
			sid == "" {
			return newOutsideWriteScope(relPath, profileID)
		}
		allowed, err := b.mergeReconcile.Allowed(ctx, sid, projectDir, relPath)
		if err != nil {
			return err
		}
		if !allowed {
			return newOutsideWriteScope(relPath, profileID)
		}
	}
	if pin, ok := TurnWritePinFromContext(ctx); ok && !pin.Allows(projectDir, relPath) {
		return newOutsideWriteScope(relPath, profileID)
	}
	return nil
}

// AssertToolAllowed checks tool profile allow/deny lists.
func (b *Boundary) AssertToolAllowed(ctx context.Context, profileID, toolName string, access ToolAccess) error {
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return fmt.Errorf("unknown tool profile %q", profileID)
	}
	if prof.ToolDenied(toolName) {
		return fmt.Errorf("tool %q denied by profile %q", toolName, profileID)
	}
	if access == ToolAccessAll {
		return nil
	}
	if prof.ToolAllowed(toolName) {
		return nil
	}
	return fmt.Errorf("%w: tool %q profile %q", ErrToolNotAllowedByProfile, toolName, profileID)
}

// ToolDeferred reports whether the profile marks toolName as deferred
// (exact name or trailing-* pattern). Open-world tools defer unless sticky.
func (b *Boundary) ToolDeferred(profileID, toolName string, access ToolAccess) bool {
	prof, ok := b.lookupProfile(context.Background(), profileID)
	if !ok {
		return false
	}
	if prof.ToolDeferred(toolName) {
		return true
	}
	if access == ToolAccessAll && !prof.ToolSticky(toolName) {
		return true
	}
	return false
}

// WaitConditions returns the profile's closed condition vocabulary.
func (b *Boundary) WaitConditions(profileID string) []string {
	prof, ok := b.lookupProfile(context.Background(), profileID)
	if !ok {
		return nil
	}
	return append([]string(nil), prof.WaitConditions...)
}

// WatchConditions returns the profile's closed watch condition vocabulary.
func (b *Boundary) WatchConditions(profileID string) []string {
	prof, ok := b.lookupProfile(context.Background(), profileID)
	if !ok {
		return nil
	}
	return append([]string(nil), prof.WatchConditions...)
}

// ResolveAbs returns the absolute path for relPath under projectDir after sandbox checks.
func (b *Boundary) ResolveAbs(projectDir, relPath string) (string, error) {
	return b.resolveAbs(projectDir, relPath, b.cfg.RejectSymlinkEscape)
}

func (b *Boundary) resolveAbs(projectDir, relPath string, evalSymlinks bool) (string, error) {
	root, err := filepath.Abs(projectDir)
	if err != nil {
		return "", fmt.Errorf("invalid project dir: %w", err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("project dir not accessible: %w", err)
	}
	if !rootInfo.IsDir() {
		return "", fmt.Errorf("project dir is not a directory")
	}
	if evalSymlinks {
		canonical := fspath.CanonicalPath(root)
		if canonical == "" {
			return "", fmt.Errorf("project dir identity unavailable")
		}
		root = filepath.FromSlash(canonical)
	}

	clean := filepath.Clean(relPath)
	if filepath.IsAbs(clean) {
		full := clean
		if evalSymlinks {
			canonical, err := canonicalizeWithinRoot(root, full, relPath)
			if err != nil {
				return "", err
			}
			parent := fspath.CanonicalPath(filepath.Dir(clean))
			if parent == "" {
				return "", fmt.Errorf("path parent identity unavailable")
			}
			clean = filepath.Join(filepath.FromSlash(parent), filepath.Base(clean))
			full = canonical
		}
		rel, err := filepath.Rel(root, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "", fmt.Errorf("%w: %q", ErrPathEscape, relPath)
		}
		return full, nil
	}

	clean = strings.TrimPrefix(clean, "."+string(os.PathSeparator))

	full := filepath.Join(root, clean)
	rel, err := filepath.Rel(root, full)
	if err != nil {
		return "", fmt.Errorf("path resolution failed: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, relPath)
	}

	if evalSymlinks {
		canonical, err := canonicalizeWithinRoot(root, full, relPath)
		if err != nil {
			return "", err
		}
		full = canonical
	}

	return full, nil
}

// canonicalizeWithinRoot resolves the current path before checking containment.
func canonicalizeWithinRoot(root, full, relPath string) (string, error) {
	resolved, ok := fspath.CanonicalExistingPath(full)
	if !ok {
		var err error
		resolved, err = canonicalizeWithMissingTail(full, relPath)
		if err != nil {
			return "", err
		}
	}
	resolved = filepath.FromSlash(resolved)
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w via symlink: %q", ErrPathEscape, relPath)
	}
	return resolved, nil
}

// canonicalizeWithMissingTail validates the existing ancestor before resolving
// the complete identity so a dangling link does not look like a missing tail.
func canonicalizeWithMissingTail(full, relPath string) (string, error) {
	existing := full
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("symlink evaluation failed: %w", err)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("path %q has no accessible parent", relPath)
		}
		existing = parent
	}
	if _, err := os.Stat(existing); err != nil {
		return "", fmt.Errorf("symlink evaluation failed: %w", err)
	}
	resolved := fspath.CanonicalPath(full)
	if resolved == "" {
		return "", fmt.Errorf("path identity unavailable: %q", relPath)
	}
	return resolved, nil
}
