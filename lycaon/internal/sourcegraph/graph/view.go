// Package graph derives source relationships from authorized, immutable host views.
package graph

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/tsparse"
)

const (
	MaxFiles      = 50000
	MaxFileBytes  = tsparse.MaxAnalysisBytes
	MaxNodes      = 200000
	MaxCandidates = 64
	MaxWorkers    = tsparse.MaxAnalysisFiles
)

var (
	// ErrInventoryPartial may accompany a valid subset of files. Other errors abort the invocation.
	ErrInventoryPartial     = errors.New("incomplete file enumeration")
	ErrRevoked              = errors.New("source view no longer available")
	ErrLimit                = errors.New("source work budget reached")
	ErrSyntax               = errors.New("invalid syntax projection")
	ErrNoHistory            = errors.New("no earlier state to compare with")
	ErrHistoryOutsideFolder = errors.New("repository history lies outside the folder")
	ErrHistoryWithheld      = errors.New("repository history withheld by read boundary")
)

// Identity is opaque except for the user-facing Label. RootID includes the
// attachment incarnation. Visibility partitions actor, policy and overlay scope.
type Identity struct{ RootID, Label, SnapshotID, Visibility string }

// File holds a normalized, root-relative path and the lowercase SHA-256 of
// the exact bytes returned by Read, including unsaved editor content.
type File struct {
	Path, Lang, Digest string
	Size               int64
	Generated          bool
}

// View is pinned for the whole invocation. Reads of different files may run
// concurrently. Validate rechecks authority, including transitive inputs.
type View interface {
	Identity() Identity
	Files(context.Context) ([]File, error)
	Read(context.Context, File) ([]byte, error)
	Validate(context.Context) error
	PythonPackageMarker(ctx context.Context, dir string) (PackageMarker, error)
}

// CapturedView can prove membership in an immutable, already authorized
// inventory without accessing storage. Source still checks the entire lease
// at admission, between chunks and before delivering any result.
type CapturedView interface {
	View
	ValidateCapture(context.Context, File) error
}

// SnapshotMeta states when the host pinned a view and whether its file index is
// still catching up. A fact the host does not know stays NULL.
type SnapshotMeta struct {
	GeneratedAt string
	Refreshing  *bool
}

// SnapshotMetaView is a View whose host can state its SnapshotMeta. Every call
// in one invocation returns the same facts.
type SnapshotMetaView interface {
	View
	SnapshotMeta(context.Context) SnapshotMeta
}

func validateFile(ctx context.Context, v View, f File) error {
	if captured, ok := v.(CapturedView); ok {
		return captured.ValidateCapture(ctx, f)
	}
	return v.Validate(ctx)
}

// History supplies an independently authorized base without changing live scope.
type History interface {
	Base(context.Context) (View, error)
}

// PackageMarker reports whether a directory contains a Python __init__.py marker.
type PackageMarker uint8

const (
	// PackageMarkerUnknown means the directory was not listed or listing failed.
	PackageMarkerUnknown PackageMarker = iota
	// PackageMarkerAbsent means the directory was listed and has no __init__.py marker.
	PackageMarkerAbsent
	// PackageMarkerPresent means __init__.py was observed in the directory (even if
	// its content is oversized or unreadable), or drafted as present.
	PackageMarkerPresent
)

// Parser returns a bounded, owned projection of one live syntax tree. Version
// changes on configuration or grammar changes, including path routing changes.
type Parser interface {
	Version() string
	Parse(context.Context, File, []byte) (Syntax, error)
}

// ParserLoader is an optional capability on Parser that loads one-time
// per-process grammar state for files about to be parsed.
type ParserLoader interface {
	PrepareParsers(ctx context.Context, files []File) error
}

// CommentSpan records grammar-recognized trivia separately from semantic nodes.
type CommentSpan struct{ Start, End, Line, Column int }

// Syntax uses preorder with the parent index preceding each non-root child.
// The root parent is -1. All offsets address the original file.
type Syntax struct {
	Comments        []CommentSpan
	Nodes           []Node
	Declarations    []Declaration
	Malformed       bool
	RecoveredPublic bool
}

// Node uses a half-open byte range, one-based line and UTF-8 byte column.
type Node struct {
	Kind, Field        string
	Start, End, Parent int
	Line, Column       int
	DefaultExport      bool
}

// Declaration captures a host definition tag sharing the same parse.
type Declaration struct {
	Name, Kind string
	Start, End int
}
