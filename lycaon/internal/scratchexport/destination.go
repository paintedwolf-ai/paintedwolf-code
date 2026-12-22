package scratchexport

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
)

const (
	// InternalDirName is the host-reserved directory inside session scratch
	// holding private same-filesystem staging files prior to atomic rename.
	// Publication intents and provenance metadata live under HostMetaRoot
	// outside the agent-writable scratch directory.
	InternalDirName = ".pw-export"
	stageSubdir     = InternalDirName + "/stage"

	intentsSubdir = "intents"
	provenanceDir = "provenance"

	scratchVirtualPrefix = "@scratch/"
)

// Destination is a lexically validated relative target inside session scratch.
type Destination struct {
	// RelPath is the normalized slash-separated path relative to session scratch.
	RelPath string
	// DisplayPath is the model-facing @scratch/<rel> path.
	DisplayPath string
	// ParentRel is the normalized parent directory relative to session scratch ("." for root).
	ParentRel string
	// BaseName is the final regular file name.
	BaseName string
}

// NormalizeDestination validates and normalizes a save_as path without touching
// the filesystem. It refuses empty paths, absolute paths, traversal segments,
// control characters, backslashes, non-scratch virtual prefixes, and reserved
// host-internal scratch paths.
func NormalizeDestination(raw string) (Destination, error) {
	if strings.TrimSpace(raw) == "" {
		return Destination{}, fmt.Errorf("%w: destination path is empty", ErrInvalidDestination)
	}
	if strings.HasPrefix(raw, " ") || strings.HasSuffix(raw, " ") {
		return Destination{}, fmt.Errorf("%w: destination path has leading or trailing whitespace", ErrInvalidDestination)
	}
	for _, r := range raw {
		if r == 0 || r == '\\' || unicode.IsControl(r) {
			return Destination{}, fmt.Errorf("%w: unsupported character in destination", ErrInvalidDestination)
		}
	}

	rel := raw
	if strings.HasPrefix(rel, "@") {
		if rel == "@scratch" {
			return Destination{}, fmt.Errorf("%w: destination must name a file inside @scratch", ErrInvalidDestination)
		}
		if !strings.HasPrefix(rel, scratchVirtualPrefix) {
			return Destination{}, fmt.Errorf("%w: destination must stay inside @scratch", ErrInvalidDestination)
		}
		rel = strings.TrimPrefix(rel, scratchVirtualPrefix)
	}

	if rel == "" || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || hasDrivePrefix(rel) {
		return Destination{}, fmt.Errorf("%w: absolute destination path refused", ErrInvalidDestination)
	}

	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return Destination{}, fmt.Errorf("%w: traversal or empty path segment refused", ErrInvalidDestination)
		}
		if strings.ContainsRune(part, ':') || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return Destination{}, fmt.Errorf("%w: platform-ambiguous path segment refused", ErrInvalidDestination)
		}
		if isReservedSegment(i, part) {
			return Destination{}, fmt.Errorf("%w: %q is reserved", ErrReservedPath, part)
		}
	}

	normalized := strings.Join(parts, "/")
	parentRel := "."
	if len(parts) > 1 {
		parentRel = strings.Join(parts[:len(parts)-1], "/")
	}
	return Destination{
		RelPath:     normalized,
		DisplayPath: scratchVirtualPrefix + normalized,
		ParentRel:   parentRel,
		BaseName:    parts[len(parts)-1],
	}, nil
}

// PreflightDestination performs lexical validation followed by a rooted,
// descriptor-safe filesystem check under scratchRoot without following symlinks.
// It fails if any intermediate component is a symlink, if the parent directory
// does not already exist as a real directory, or if anything already occupies
// the destination (regular file, symlink, directory, FIFO, device, socket, or
// hard-link alias).
func PreflightDestination(scratchRoot, raw string) (Destination, error) {
	dest, err := NormalizeDestination(raw)
	if err != nil {
		return Destination{}, err
	}
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return Destination{}, fmt.Errorf("open scratch root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if dest.ParentRel != "." {
		parts := strings.Split(dest.ParentRel, "/")
		prefix := ""
		for _, part := range parts {
			if prefix == "" {
				prefix = part
			} else {
				prefix += "/" + part
			}
			st, statErr := root.Stat(prefix, false, nil)
			if statErr != nil {
				if errors.Is(statErr, fs.ErrNotExist) {
					return Destination{}, fmt.Errorf("%w: %s", ErrParentMissing, prefix)
				}
				if errors.Is(statErr, fseffect.ErrSymlink) {
					return Destination{}, fmt.Errorf("%w: %s", ErrSymlinkComponent, prefix)
				}
				return Destination{}, fmt.Errorf("inspect parent %q: %w", prefix, statErr)
			}
			if st.Mode&fs.ModeSymlink != 0 {
				return Destination{}, fmt.Errorf("%w: %s", ErrSymlinkComponent, prefix)
			}
			if !st.Mode.IsDir() {
				return Destination{}, fmt.Errorf("%w: %s", ErrParentNotDirectory, prefix)
			}
		}
	}

	st, statErr := root.Stat(dest.RelPath, false, nil)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return dest, nil
		}
		if errors.Is(statErr, fseffect.ErrSymlink) {
			return Destination{}, fmt.Errorf("%w: %s", ErrSymlinkComponent, dest.RelPath)
		}
		return Destination{}, fmt.Errorf("inspect destination %q: %w", dest.RelPath, statErr)
	}
	return Destination{}, classifyExistingTarget(dest.RelPath, st)
}

func classifyExistingTarget(relPath string, st fseffect.EntryStat) error {
	switch {
	case st.Mode&fs.ModeSymlink != 0:
		return fmt.Errorf("%w: %s", ErrSymlinkComponent, relPath)
	case !st.Mode.IsRegular():
		return fmt.Errorf("%w: %s (%s)", ErrNonRegularTarget, relPath, st.Mode.Type())
	case st.POSIX && st.Links > 1:
		return fmt.Errorf("%w: %s (links=%d)", ErrHardLinkTarget, relPath, st.Links)
	default:
		return fmt.Errorf("%w: %s", ErrDestinationExists, relPath)
	}
}

func isReservedSegment(index int, segment string) bool {
	if index == 0 {
		if segment == enginepaths.ProgramTempDirName || segment == InternalDirName {
			return true
		}
	}
	return strings.HasPrefix(segment, ".lycaon-tmp-")
}

func hasDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// expectedStagedRel returns the exact validated private staging path for intentID.
func expectedStagedRel(intentID string) (string, error) {
	if !validSingleToken(intentID) {
		return "", fmt.Errorf("%w: invalid intent id %q", ErrProvenanceMismatch, intentID)
	}
	return stageSubdir + "/" + intentID + ".tmp", nil
}

func validSingleToken(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if r == '/' || r == '\\' || r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}
