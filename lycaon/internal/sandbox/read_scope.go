package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// ReadFilter applies read-profile rules to inventory paths.
type ReadFilter func(relSlash string, isDir bool) bool

// CompiledReadScope is one immutable authorization projection. Key identifies
// its effective policy for caches that must not mix differently scoped views.
// Restricted reports whether the profile declares read rules that limit paths.
type CompiledReadScope struct {
	// Filter is what a search or listing asks. It leaves out what Held holds
	// and records it for the call's result.
	Filter     ReadFilter
	Key        string
	Restricted bool
	// Profile is the profile's own scope, and Held the files the call leaves
	// out; a stored listing keeps the two apart.
	Profile ReadFilter
	Held    func(relSlash string) bool
}

func (b *Boundary) resolveReadScope(ctx context.Context, profileID string) (resolvedScope, bool) {
	prof, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return resolvedScope{}, false
	}
	return resolveScope(ctx, prof.ReadGlobs), true
}

// ReadScopeRestricted reports whether a reader must enforce per-path
// restrictions, including a declaration with no usable token expansions.
func (b *Boundary) ReadScopeRestricted(ctx context.Context, profileID string) bool {
	if b == nil {
		return false
	}
	scope, ok := b.resolveReadScope(ctx, profileID)
	return !ok || scope.configured
}

// CompileReadFilter builds one root-scoped inventory predicate.
func (b *Boundary) CompileReadFilter(ctx context.Context, projectDir, profileID string) (ReadFilter, error) {
	scope, err := b.CompileReadScope(ctx, projectDir, profileID)
	return scope.Filter, err
}

// CompileReadScope builds one root-scoped inventory predicate and stable cache
// identity from the pinned effective profile and boundary configuration.
func (b *Boundary) CompileReadScope(ctx context.Context, projectDir, profileID string) (CompiledReadScope, error) {
	if b == nil {
		return CompiledReadScope{Key: "unrestricted", Restricted: false}.leaveOut(ctx, projectDir), nil
	}
	if strings.TrimSpace(projectDir) == "" && b.cfg.ProjectRootRequired {
		return CompiledReadScope{}, fmt.Errorf("project root is required")
	}
	root, err := b.resolveAbs(projectDir, ".", b.cfg.RejectSymlinkEscape)
	if err != nil {
		return CompiledReadScope{}, err
	}
	scope, ok := b.resolveReadScope(ctx, profileID)
	if !ok {
		return CompiledReadScope{}, &UnknownProfileError{Profile: profileID}
	}
	filter := func(relSlash string, isDir bool) bool {
		if strings.ContainsRune(relSlash, 0) {
			return false
		}
		if settingsoverlay.IsRecoveryRelPath(relSlash) || settingsoverlay.HasRecoverySegment(relSlash) {
			return false
		}
		if !inventoryPathWithinRoot(root, relSlash) {
			return false
		}
		if scope.allows(relSlash) {
			return true
		}
		return isDir && directoryMayContainReadMatch(scope.patterns, scope.folders.within(relSlash))
	}
	return CompiledReadScope{
		Filter:     filter,
		Profile:    filter,
		Key:        scope.readKey(profileID, b.cfg),
		Restricted: scope.configured,
	}.leaveOut(ctx, projectDir), nil
}

func (s resolvedScope) readKey(profileID string, cfg Config) string {
	parts := append([]string(nil), s.patterns...)
	sort.Strings(parts)
	raw := strings.Join([]string{
		strings.TrimSpace(profileID),
		strings.Join(parts, "\x00"),
		fmt.Sprintf("%t:%t:%t", cfg.ProjectRootRequired, cfg.RejectSymlinkEscape, s.configured),
	}, "\x01")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func inventoryPathWithinRoot(root, relSlash string) bool {
	clean := filepath.Clean(filepath.FromSlash(relSlash))
	if filepath.IsAbs(clean) {
		return false
	}
	clean = strings.TrimPrefix(clean, "."+string(filepath.Separator))
	full := filepath.Join(root, clean)
	rel, err := filepath.Rel(root, full)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func directoryMayContainReadMatch(patterns []string, relSlash string) bool {
	dir := strings.Trim(filepath.ToSlash(relSlash), "/")
	if dir == "." {
		dir = ""
	}
	for _, pattern := range patterns {
		pattern = strings.Trim(filepath.ToSlash(pattern), "/")
		// An escaped character ends the literal prefix as a wildcard does.
		wildcard := strings.IndexAny(pattern, "*?[\\")
		if wildcard < 0 {
			if dir == "" || strings.HasPrefix(pattern, dir+"/") {
				return true
			}
			continue
		}
		prefix := pattern[:wildcard]
		if prefix == "" || dir == "" || strings.HasPrefix(prefix, dir+"/") || strings.HasPrefix(dir+"/", prefix) {
			return true
		}
	}
	return false
}
