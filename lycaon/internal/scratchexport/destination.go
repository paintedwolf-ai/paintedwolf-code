package scratchexport

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
)

const (
	// InternalDirName is the host-reserved directory inside session scratch
	// holding private same-filesystem staging files prior to atomic rename.
	// Publication intents and provenance metadata live under HostMetaRoot
	// outside the agent-writable scratch directory.
	InternalDirName = scratch.ExportInternalDirName
	stageSubdir     = InternalDirName + "/stage"

	intentsSubdir = "intents"
	provenanceDir = "provenance"

	scratchVirtualPrefix = "@scratch/"
)

// PreflightDestination performs lexical validation followed by a rooted,
// descriptor-safe filesystem check under scratchRoot without following symlinks.
// It fails if any intermediate component is a symlink, if the parent directory
// does not already exist as a real directory, or if anything already occupies
// the destination (regular file, symlink, directory, FIFO, device, socket, or
// hard-link alias).
func PreflightDestination(scratchRoot, raw string) (scratch.Destination, error) {
	dest, err := scratch.NormalizeDestination(raw)
	if err != nil {
		return scratch.Destination{}, err
	}
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return scratch.Destination{}, fmt.Errorf("open scratch root: %w", err)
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
					return scratch.Destination{}, fmt.Errorf("%w: %s", ErrParentMissing, prefix)
				}
				if errors.Is(statErr, fseffect.ErrSymlink) {
					return scratch.Destination{}, fmt.Errorf("%w: %s", ErrSymlinkComponent, prefix)
				}
				return scratch.Destination{}, fmt.Errorf("inspect parent %q: %w", prefix, statErr)
			}
			if st.Mode&fs.ModeSymlink != 0 {
				return scratch.Destination{}, fmt.Errorf("%w: %s", ErrSymlinkComponent, prefix)
			}
			if !st.Mode.IsDir() {
				return scratch.Destination{}, fmt.Errorf("%w: %s", ErrParentNotDirectory, prefix)
			}
		}
	}

	st, statErr := root.Stat(dest.RelPath, false, nil)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return dest, nil
		}
		if errors.Is(statErr, fseffect.ErrSymlink) {
			return scratch.Destination{}, fmt.Errorf("%w: %s", ErrSymlinkComponent, dest.RelPath)
		}
		return scratch.Destination{}, fmt.Errorf("inspect destination %q: %w", dest.RelPath, statErr)
	}
	return scratch.Destination{}, classifyExistingTarget(dest.RelPath, st)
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
