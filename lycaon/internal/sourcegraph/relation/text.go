package relation

import (
	"context"
	"io"
)

// SourcePin identifies a pinned source file revision and byte extent.
// Kept free of toolcontract imports so sourcegraph/relation remains stdlib-only.
type SourcePin struct {
	SourceID       string
	Revision       string
	SHA256         string
	Representation string
	StartByte      int64
	EndByte        int64
}

// TextFile is one opened readable text file pinned to a revision.
// Reader streams the file's UTF-8 bytes without loading the whole folder into memory.
type TextFile struct {
	Path        string
	FileVersion string
	Pin         SourcePin
	Reader      io.ReadCloser
}

// TextSpan identifies the exact source range of one delivered text cell
// (a line in lines, a body in definitions, or whole content in files).
type TextSpan struct {
	Source    SourcePin
	StartByte int64
	EndByte   int64
	Line      int64
	HasLF     bool
	Text      string
}

// DefinitionSpan locates a definition's exact byte range in its file.
type DefinitionSpan struct {
	Path        string
	StartByte   int
	EndByte     int
	FileVersion string
}

// TextSource provides streaming, path-authorized file text through the host's
// single file reader, plus deterministic path enumeration for unscoped scans.
type TextSource interface {
	// SnapshotID returns the pinned snapshot ID for this invocation.
	SnapshotID() string
	// ListTextPaths lists readable text file paths in deterministic sorted order
	// without reading file contents. partial is true when entries were omitted.
	ListTextPaths(ctx context.Context) (paths []string, partial bool, err error)
	// OpenText opens one file through the unified file reader.
	// When explicit is true (e.g. WHERE path = ...), path rules that ask
	// trigger the same approval question as cat. When explicit is false,
	// closed, binary, or missing files return (TextFile{}, false, nil).
	// omitted is true when a path rule excluded the file.
	OpenText(ctx context.Context, path string, explicit bool) (file TextFile, ok bool, omitted bool, err error)
}
