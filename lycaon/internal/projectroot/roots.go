package projectroot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
)

// RootRef is a project folder root exposed to tools, prompts, and the path resolver.
type RootRef struct {
	ID        string
	Label     string
	Variable  string
	Path      string
	IsPrimary bool
	// External marks approved folders outside the attached roots (grants and
	// host namespaces); they display as canonical absolute paths.
	External bool
	// Outside marks the project's namespace for files beyond every attached root.
	Outside bool
}

// PythonVariable returns the folder key a worked Python example can use without
// exact approval, or none. The guest binds every usable folder; access to
// individual files remains mediated.
func (root RootRef) PythonVariable() string {
	if root.Outside || root.Path == "" || root.ID == "" || root.Variable == "" || confine.PathObservationRestricted(root.Path) {
		return ""
	}
	return root.Variable
}

// DisplayPath renders a ledger (root, relative path) pair in the canonical
// display spelling for a session: bare off the session's active root,
// @label-qualified off any other attached root, and unqualified when the root
// is unknown. A bare path whose first segment reads as a folder address is
// written "./…" so it names the file.
func DisplayPath(roots []RootRef, activeRootID, rootID, rel string) string {
	for _, root := range roots {
		if root.ID == rootID && root.Outside {
			return OutsideAbs(rel)
		}
		if root.ID != rootID {
			continue
		}
		return attachedDisplayPath(root, activeRootIDOf(roots, activeRootID), rel)
	}
	return rel
}

func attachedDisplayPath(root RootRef, activeID, rel string) string {
	if rel == "" {
		rel = "."
	}
	if root.ID == activeID || root.Label == "" {
		if IsFolderAddress(rel) {
			return "./" + rel
		}
		return rel
	}
	if rel == "." {
		return "@" + root.Label
	}
	return "@" + root.Label + "/" + rel
}

// DisplayAbsolute renders an absolute path under one of roots in the session's
// display spelling; a path outside every root keeps its absolute form.
func DisplayAbsolute(roots []RootRef, activeRootID, abs string) string {
	if !filepath.IsAbs(abs) {
		return abs
	}
	abs = filepath.Clean(abs)
	root, _, err := rootForAbsolute(roots, abs)
	if err != nil {
		return abs
	}
	return Qualify(roots, activeRootID, root, abs)
}

// VirtualScratchLabel names the host namespace for the invoking session's
// scratch folder. Virtual roots are addressed like attached roots, so no
// attached root may carry their labels.
const (
	VirtualScratchLabel = "scratch"
	VirtualOutputLabel  = "output"
)

// virtualRootLabels declares every host namespace. Release checks read this
// declaration, so a label outside it is neither reserved nor retired.
var virtualRootLabels = []string{VirtualScratchLabel, VirtualOutputLabel}

// WorkerBranchRootID identifies a worker's own branch when it is addressed as
// one root rather than through the project roots it copies.
const WorkerBranchRootID = "worker-branch"

// SingleRootID identifies the only root of a view that holds one root and
// never maps onto project roots: a sandbox copy, a private Git seed or a mount
// probe.
const SingleRootID = "primary"

// OutsideRepositoryRootID identifies a Git repository outside every attached
// folder while an operation works in it. Such a root is External: it holds no
// project identity, history or instructions.
const OutsideRepositoryRootID = "outside-repository"

var (
	ErrNoProjectRoots   = errors.New("project has no folder roots")
	ErrInvalidRootSet   = errors.New("project root set is invalid")
	ErrUnknownRootLabel = errors.New("unknown root label")
	ErrPathEscape       = errors.New("path escapes project root boundary")
)

// IsVirtualRootLabel reports whether label names a host namespace. Labels
// compare case-insensitively, as attached root labels do.
func IsVirtualRootLabel(label string) bool {
	_, ok := CanonicalVirtualRootLabel(label)
	return ok
}

// CanonicalVirtualRootLabel returns the declared spelling of a virtual root
// label, matched without regard to case.
func CanonicalVirtualRootLabel(label string) (string, bool) {
	label = strings.TrimSpace(label)
	for _, virtual := range virtualRootLabels {
		if strings.EqualFold(label, virtual) {
			return virtual, true
		}
	}
	return "", false
}

// BranchDirForID derives a stable host-only directory from a root ID.
func BranchDirForID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("project root id required")
	}
	sum := sha256.Sum256([]byte(id))
	return branchRootDirPrefix + hex.EncodeToString(sum[:]), nil
}

// branchRootDirPrefix starts every branch directory BranchDirForID derives.
const branchRootDirPrefix = "root-"

// IsRootScopedBranchRel reports whether a branch-relative path lies under a
// root's branch directory rather than in branch metadata.
func IsRootScopedBranchRel(branchRel string) bool {
	dir, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(branchRel)), "/")
	return strings.HasPrefix(dir, branchRootDirPrefix)
}

// PrimaryRoot returns the sole primary root.
func PrimaryRoot(roots []RootRef) (RootRef, error) {
	if len(roots) == 0 {
		return RootRef{}, ErrNoProjectRoots
	}
	var primary RootRef
	count := 0
	for _, r := range roots {
		if r.IsPrimary {
			primary = r
			count++
		}
	}
	if count != 1 {
		return RootRef{}, fmt.Errorf("%w: expected one primary root, found %d", ErrInvalidRootSet, count)
	}
	return primary, nil
}

// WithPrimary returns roots with rootID as the primary one, or as they are when
// they do not hold it.
func WithPrimary(roots []RootRef, rootID string) []RootRef {
	if _, ok := RootRefByID(roots, rootID); !ok {
		return roots
	}
	out := slices.Clone(roots)
	for i := range out {
		out[i].IsPrimary = out[i].ID == rootID
	}
	return out
}

// ActiveRoot resolves workspace_root_id against roots, defaulting to primary.
func ActiveRoot(roots []RootRef, activeRootID string) (RootRef, error) {
	if len(roots) == 0 {
		return RootRef{}, ErrNoProjectRoots
	}
	want := strings.TrimSpace(activeRootID)
	if want != "" {
		for _, r := range roots {
			if r.ID == want {
				return r, nil
			}
		}
		return RootRef{}, fmt.Errorf("%w: %s", ErrUnknownRootLabel, want)
	}
	return PrimaryRoot(roots)
}

// ResolveAbs maps a model path to an absolute filesystem path under a project
// root. @label/path and $variable/path name an attached folder; a $name no
// folder carries is an ordinary file name.
func ResolveAbs(roots []RootRef, activeRootID, path string) (abs string, root RootRef, err error) {
	chosen, rel, err := addressed(roots, activeRootID, path)
	if err != nil {
		return "", RootRef{}, err
	}
	abs, err = resolveUnderRoot(chosen.Path, rel)
	if err != nil {
		return "", RootRef{}, err
	}
	return abs, chosen, nil
}

// LeadsTo is where a model path leads, also outside the folder that it starts
// from. It is empty for a path that names no folder.
func LeadsTo(roots []RootRef, activeRootID, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	chosen, rel, err := addressed(roots, activeRootID, path)
	if err != nil {
		return ""
	}
	return filepath.Join(chosen.Path, rel)
}

// addressed splits a model path into the folder that it names and the rest.
func addressed(roots []RootRef, activeRootID, path string) (chosen RootRef, rel string, err error) {
	if len(roots) == 0 {
		return RootRef{}, "", ErrNoProjectRoots
	}
	if strings.ContainsRune(path, 0) {
		return RootRef{}, "", fmt.Errorf("path contains NUL byte")
	}
	raw := path
	if raw == "" {
		return RootRef{}, "", ErrNoProjectRoots
	}
	if expanded, matched, expandErr := ExpandVariableAddress(roots, raw); matched && expandErr == nil {
		raw = expanded
	}

	if strings.HasPrefix(raw, "@") {
		rest := strings.TrimPrefix(raw, "@")
		slash := strings.Index(rest, "/")
		label := rest
		if slash >= 0 {
			label = rest[:slash]
			rel = strings.TrimPrefix(rest[slash:], "/")
		}
		if label == "" {
			return RootRef{}, "", fmt.Errorf("%w: %q", ErrUnknownRootLabel, raw)
		}
		chosen, err = rootByLabel(roots, label)
		if err != nil {
			return RootRef{}, "", err
		}
		if rel == "" {
			rel = "."
		}
	} else if filepath.IsAbs(raw) {
		clean := filepath.Clean(raw)
		chosen, rel, err = rootForAbsolute(roots, clean)
		if err != nil {
			return RootRef{}, "", err
		}
	} else {
		chosen, err = ActiveRoot(roots, activeRootID)
		if err != nil {
			return RootRef{}, "", err
		}
		rel = strings.TrimPrefix(filepath.Clean(raw), "."+string(os.PathSeparator))
		if rel == "." {
			rel = "."
		}
	}

	return chosen, rel, nil
}

func rootByLabel(roots []RootRef, label string) (RootRef, error) {
	for _, r := range roots {
		if strings.EqualFold(r.Label, label) {
			return r, nil
		}
	}
	return RootRef{}, fmt.Errorf("%w: %s", ErrUnknownRootLabel, label)
}

func rootForAbsolute(roots []RootRef, abs string) (RootRef, string, error) {
	var match RootRef
	var rel string
	found := false
	for _, r := range roots {
		rootAbs, err := filepath.Abs(r.Path)
		if err != nil {
			continue
		}
		rootAbs = filepath.Clean(rootAbs)
		relPath, err := filepath.Rel(rootAbs, abs)
		if err != nil {
			continue
		}
		if relPath == ".." || strings.HasPrefix(relPath, ".."+string(os.PathSeparator)) {
			continue
		}
		if !found || len(relPath) < len(rel) {
			match = r
			rel = relPath
			found = true
		}
	}
	if !found {
		return RootRef{}, "", fmt.Errorf("%w: %q", ErrPathEscape, abs)
	}
	if rel == "" {
		rel = "."
	}
	return match, rel, nil
}

func resolveUnderRoot(rootPath, rel string) (string, error) {
	root, err := filepath.Abs(rootPath)
	if err != nil {
		return "", fmt.Errorf("invalid root path: %w", err)
	}
	root = filepath.Clean(root)
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	clean = strings.TrimPrefix(clean, "."+string(os.PathSeparator))
	full := filepath.Join(root, clean)
	relCheck, err := filepath.Rel(root, full)
	if err != nil {
		return "", fmt.Errorf("path resolution failed: %w", err)
	}
	if relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	return full, nil
}

// activeRootIDOf returns the session's active root ID, falling back to the
// primary root when activeRootID is empty or unknown.
func activeRootIDOf(roots []RootRef, activeRootID string) string {
	if active, err := ActiveRoot(roots, activeRootID); err == nil {
		return active.ID
	}
	if primary, err := PrimaryRoot(roots); err == nil {
		return primary.ID
	}
	return ""
}

// Qualify returns the canonical display path for abs under root, keyed on the
// session's active root: bare off the active root, @label-qualified off any
// other attached root, and the absolute path when the root is unlabeled or an
// approved outside-root folder.
func Qualify(roots []RootRef, activeRootID string, root RootRef, abs string) string {
	if root.External {
		return filepath.ToSlash(abs)
	}
	rootAbs, err := filepath.Abs(root.Path)
	if err != nil {
		return abs
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return abs
	}
	if root.Outside {
		return filepath.ToSlash(abs)
	}
	activeID := activeRootIDOf(roots, activeRootID)
	if rel == "." && root.ID != activeID && root.Label == "" {
		return abs
	}
	return attachedDisplayPath(root, activeID, filepath.ToSlash(rel))
}

// ScopeRel returns the repo-relative path used for sandbox profile globs.
func ScopeRel(root RootRef, abs string) string {
	rootAbs, err := filepath.Abs(root.Path)
	if err != nil {
		return abs
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(rel)
}

// PathWithinRoot reports whether candidatePath resolves within rootPath after symlink evaluation.
func PathWithinRoot(rootPath, candidatePath string) bool {
	canonRoot, ok := canonicalizePath(rootPath)
	if !ok {
		return false
	}
	canonCandidate, ok := canonicalizePath(candidatePath)
	if !ok {
		return false
	}
	rel, err := filepath.Rel(canonRoot, canonCandidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// MatchRoot resolves candidatePath against the project's roots after symlink
// evaluation and returns the most specific matching root and slash-normalized
// relative path.
func MatchRoot(roots []RootRef, candidatePath string) (RootRef, string, bool) {
	canonCandidate, ok := canonicalizePath(candidatePath)
	if !ok {
		return RootRef{}, "", false
	}
	var match RootRef
	var bestRel string
	found := false
	for _, r := range roots {
		canonRoot, ok := canonicalizePath(r.Path)
		if !ok {
			continue
		}
		rel, err := filepath.Rel(canonRoot, canonCandidate)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		if !found || len(rel) < len(bestRel) {
			match = r
			bestRel = rel
			found = true
		}
	}
	if !found {
		return RootRef{}, "", false
	}
	if bestRel == "" {
		bestRel = "."
	}
	return match, filepath.ToSlash(bestRel), true
}

// Relative operands are anchored before asking the filesystem identity authority.
func canonicalizePath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	canonical := fspath.CanonicalPath(abs)
	return canonical, canonical != ""
}
