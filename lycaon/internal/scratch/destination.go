package scratch

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
)

const (
	// SaveAsArgName is the single optional tool property name for saving results to scratch.
	SaveAsArgName = "save_as"

	// ExportInternalDirName is the host-reserved directory inside session scratch
	// holding private same-filesystem staging files prior to atomic rename.
	ExportInternalDirName = ".pw-export"
)

var (
	// ErrInvalidDestination marks a lexically invalid save_as path.
	ErrInvalidDestination = errors.New("invalid scratch export destination")

	// ErrReservedPath marks a destination inside a host-reserved scratch area.
	ErrReservedPath = errors.New("reserved scratch export destination")
)

// Destination is a lexically validated relative target inside session scratch.
type Destination struct {
	// RelPath is the normalized slash-separated path relative to session scratch.
	RelPath string
	// DisplayPath is the model-facing path, spelled by projectroot.ScratchAddress.
	DisplayPath string
	// ParentRel is the normalized parent directory relative to session scratch ("." for root).
	ParentRel string
	// BaseName is the final regular file name.
	BaseName string
}

// NormalizeDestination validates and normalizes a save_as path without touching
// the filesystem. It refuses empty paths, leading/trailing whitespace, absolute
// paths, traversal segments, control characters, backslashes, platform-ambiguous
// segments (colon, trailing dot or space), non-scratch virtual prefixes, and
// reserved host-internal scratch paths.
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
	area, inside, addressed := projectroot.SessionAddress(rel)
	if strings.HasPrefix(rel, "@") || addressed {
		if area != projectroot.VirtualScratchLabel {
			return Destination{}, fmt.Errorf("%w: destination must stay inside session scratch", ErrInvalidDestination)
		}
		rel = inside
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
		if isReservedExportSegment(i, part) {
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
		DisplayPath: projectroot.ScratchAddress(normalized),
		ParentRel:   parentRel,
		BaseName:    parts[len(parts)-1],
	}, nil
}

func isReservedExportSegment(index int, segment string) bool {
	if index == 0 {
		if segment == enginepaths.ProgramTempDirName || segment == ExportInternalDirName {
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
