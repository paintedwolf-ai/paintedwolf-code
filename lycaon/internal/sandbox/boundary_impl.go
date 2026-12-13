package sandbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// ErrToolNotAllowedByProfile classifies a profile allow-list rejection.
var ErrToolNotAllowedByProfile = errors.New("tool not allowed by profile")

// MergeReconcileAllowlister permits coordinator writes on active overlay-promote conflict paths.
// Implemented by session.Manager; wired from app (sandbox must not import session).
type MergeReconcileAllowlister interface {
	Allowed(sessionID, relPath string) bool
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
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return ctx, fmt.Errorf("unknown tool profile %q", profileID)
	}
	prof.Tools = maps.Clone(prof.Tools)
	prof.StickyTools = maps.Clone(prof.StickyTools)
	prof.DeferredTools = maps.Clone(prof.DeferredTools)
	prof.DenyTools = append([]string(nil), prof.DenyTools...)
	prof.RecallViewGrants = maps.Clone(prof.RecallViewGrants)
	prof.RecallViewDenies = maps.Clone(prof.RecallViewDenies)
	prof.MCPDeny = append([]string(nil), prof.MCPDeny...)
	prof.ReadGlobs = append([]string(nil), prof.ReadGlobs...)
	prof.WriteGlobs = append([]string(nil), prof.WriteGlobs...)
	prof.RecallViews = append([]string(nil), prof.RecallViews...)
	return withToolProfileSnapshot(ctx, toolProfileSnapshot{boundary: b, profile: prof}), nil
}

// WithListingProfile pins both successful and missing profile lookups for one tool list.
func (b *Boundary) WithListingProfile(ctx context.Context, profileID string) context.Context {
	frozen, err := b.WithToolProfileSnapshot(ctx, profileID)
	if err == nil {
		return frozen
	}
	return withToolProfileSnapshot(ctx, toolProfileSnapshot{boundary: b, profile: ToolProfile{ID: profileID}, missing: true})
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
	if b.pathScopes == nil {
		return fmt.Errorf("path scopes not configured")
	}
	scope, ok := b.pathScopes[scopeName]
	if !ok {
		return fmt.Errorf("unknown path scope %q", scopeName)
	}
	return CheckWriteInScope(scope, scopeName, relPath)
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
	if len(prof.ReadGlobs) == 0 {
		return nil
	}
	globs := SubstituteScopeGlobs(prof.ReadGlobs, ScopeTokensFromContext(ctx))
	if !matchAnyGlob(globs, relPath) {
		return newOutsideReadScope(relPath, profileID)
	}
	return nil
}

// WriteGlobsForProfile returns resolved write globs for profileID (empty when
// unrestricted). It reads the session-effective profile so a rejection message
// cites the same globs the enforcement in AssertWriteScope applied — including
// an extension-pack or project overlay that narrowed the base profile.
func (b *Boundary) WriteGlobsForProfile(ctx context.Context, profileID string) []string {
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok || len(prof.WriteGlobs) == 0 {
		return nil
	}
	return append([]string(nil), prof.WriteGlobs...)
}

// AssertWriteScope enforces profile write scope when configured.
func (b *Boundary) AssertWriteScope(ctx context.Context, projectDir, relPath, profileID string) error {
	if err := b.AssertPathAllowed(ctx, projectDir, relPath, PathOpWrite); err != nil {
		return err
	}
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return fmt.Errorf("unknown tool profile %q", profileID)
	}
	if len(prof.WriteGlobs) > 0 {
		globs := SubstituteScopeGlobs(prof.WriteGlobs, ScopeTokensFromContext(ctx))
		if !matchAnyGlob(globs, relPath) {
			if b.mergeReconcile != nil && profileID == "coordinator" {
				if sid := SessionIDFromContext(ctx); sid != "" && b.mergeReconcile.Allowed(sid, relPath) {
					return nil
				}
			}
			return newOutsideWriteScope(relPath, profileID)
		}
	}
	if pin, ok := TurnWritePinFromContext(ctx); ok && !pin.Allows(projectDir, relPath) {
		return newOutsideWriteScope(relPath, profileID)
	}
	return nil
}

// ProfileAllowsTool reports whether profileID may invoke toolName (deny list wins).
func (b *Boundary) ProfileAllowsTool(profileID, toolName string) bool {
	if b == nil {
		return false
	}
	return b.AssertToolAllowed(context.Background(), profileID, toolName, ToolAccessProfile) == nil
}

// RecallRecordOnly reports whether profileID projects recall in record-only mode
// within the session/project catalog bound to ctx.
func (b *Boundary) RecallRecordOnly(ctx context.Context, profileID string) bool {
	if b == nil {
		return false
	}
	prof, ok := b.lookupProfile(ctx, profileID)
	return ok && prof.RecallRecordOnlyProjection()
}

// RecallViewPolicy returns the profile's translated recall view grants/denies,
// record-only flag, and whole-successor denial within the catalog bound to ctx.
func (b *Boundary) RecallViewPolicy(ctx context.Context, profileID string) (grants, denies map[string]bool, recordOnly, recallDenied bool) {
	if b == nil {
		return nil, nil, false, false
	}
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return nil, nil, false, false
	}
	recallDenied = prof.ToolDenied("recall")
	grants = maps.Clone(prof.RecallViewGrants)
	denies = maps.Clone(prof.RecallViewDenies)
	// Support Go struct literal fixtures that populate RecallViews/DenyTools
	// without going through ParseToolProfile.
	if !recallDenied && len(prof.RecallViews) > 0 {
		if grants == nil {
			grants = make(map[string]bool, len(prof.RecallViews))
		}
		for _, v := range prof.RecallViews {
			if !denies[v] {
				grants[v] = true
			}
		}
	}
	for legacyOp, view := range LegacyRecallReaderViews {
		if prof.ToolDenied(legacyOp) {
			if denies == nil {
				denies = make(map[string]bool)
			}
			denies[view] = true
			delete(grants, view)
		} else if !recallDenied && !denies[view] && prof.ToolAllowed(legacyOp) {
			if grants == nil {
				grants = make(map[string]bool)
			}
			grants[view] = true
		}
	}
	if recallDenied {
		grants = nil
	}
	recordOnly = prof.RecallRecordOnlyProjection()
	if !recordOnly && !recallDenied && !prof.ToolAllowed("recall") && len(grants) > 0 {
		recordOnly = true
	}
	return grants, denies, recordOnly, recallDenied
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

// ExecMode returns subprocess policy for a profile, read from the
// session-effective profile so an overlay that grants or removes `command`
// is honored — consistent with the tool-allow and write-scope checks.
func (b *Boundary) ExecMode(ctx context.Context, profileID string) ExecMode {
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return ExecModeNone
	}
	if prof.Tools["command"] {
		return ExecModeAllowlisted
	}
	return ExecModeNone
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
