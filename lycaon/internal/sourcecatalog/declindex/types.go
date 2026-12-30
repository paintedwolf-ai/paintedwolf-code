package declindex

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// DeclarationState records whether a file's persisted declarations are complete.
type DeclarationState string

const (
	DeclarationStateComplete  DeclarationState = "complete"
	DeclarationStateEmpty     DeclarationState = "empty"
	DeclarationStateError     DeclarationState = "error"
	DeclarationStateOversized DeclarationState = "oversized"
)

// IncompleteReason names why a result may leave out declarations.
type IncompleteReason string

const (
	// ReasonWarming, ReasonUncovered and ReasonUnproven answer a warm-only
	// query: a scan is running, some files have none, or nothing shows whether
	// the stored declarations still match the folder.
	ReasonWarming   IncompleteReason = "warm_only_warming"
	ReasonUncovered IncompleteReason = "warm_only_uncovered"
	ReasonUnproven  IncompleteReason = "warm_only_unproven"

	ReasonDiscoveryError         IncompleteReason = "discovery_error"
	ReasonPermissionDenied       IncompleteReason = "permission_denied"
	ReasonAuthorityRevoked       IncompleteReason = "authority_revoked"
	ReasonNotRegular             IncompleteReason = "symlink_or_nonregular"
	ReasonConcurrentModification IncompleteReason = "concurrent_modification"
	ReasonFileOversized          IncompleteReason = "file_oversized"
	ReasonUncoveredFile          IncompleteReason = "uncovered_file"
	ReasonParseOrReadError       IncompleteReason = "parse_or_read_error"
	ReasonDraftParseError        IncompleteReason = "draft_parse_error"
)

// ExtractedDeclaration is one verified declaration returned by a DeclarationExtractor.
type ExtractedDeclaration struct {
	Name    string
	Kind    string
	Line    int // 1-based
	Ordinal int
}

// DeclarationExtraction is the outcome of analyzing one source file's bytes.
type DeclarationExtraction struct {
	Declarations []ExtractedDeclaration
	// Supported is false when the file format has no declaration provider.
	Supported bool
	// Partial indicates a parse error occurred even if partial declarations
	// were produced; partial parses must NOT certify completeness.
	Partial bool
	Err     error
}

// DeclarationExtractor extracts verified source declarations from file bytes.
// Implementations must exclude synthetic headings and never include source text.
type DeclarationExtractor interface {
	ParserVersion() string
	ExtractDeclarations(ctx context.Context, relPath string, content []byte) DeclarationExtraction
}

// ConcurrentDeclarationExtractor is an optional interface implemented by
// DeclarationExtractor implementations that are safe for concurrent
// ExtractDeclarations calls across goroutines. Extractors that do not
// implement it (or return false) are invoked sequentially.
type ConcurrentDeclarationExtractor interface {
	DeclarationExtractor
	ConcurrentSafe() bool
}

// DeclarationDraftOverlay maps root-relative slash paths to live unsaved
// document bytes for a single session. Drafts shadow all persisted disk rows
// for those paths without writing to the shared persistent store.
type DeclarationDraftOverlay map[string][]byte

// DeclarationRow is one persisted or draft-overlaid source declaration.
type DeclarationRow struct {
	Name        string
	FoldKey     string
	Kind        string
	Path        string
	Line        int // 1-based
	Ordinal     int
	RevisionKey string
	FromDraft   bool
}

// DeclarationFileGapKind describes how a file's state leaves its declarations
// incomplete or missing.
type DeclarationFileGapKind string

const (
	DeclarationFileGapNone    DeclarationFileGapKind = ""
	DeclarationFileGapPartial DeclarationFileGapKind = "partial"
	DeclarationFileGapMissing DeclarationFileGapKind = "missing"
)

// DeclarationFileError reports a read, parse, or discovery error for an admitted file or directory.
type DeclarationFileError struct {
	Path  string
	Error string
}

// GapSummary classifies the error and formats a concise diagnostic summary.
func (e DeclarationFileError) GapSummary() (DeclarationFileGapKind, string) {
	if e.Error == "" {
		return DeclarationFileGapNone, ""
	}
	return DeclarationFileGapMissing, fmt.Sprintf("%s: no declarations: %s", e.Path, e.Error)
}

// DeclarationResult is the output of Enumerate.
type DeclarationResult struct {
	Rows              []DeclarationRow
	Errors            []DeclarationFileError
	Incomplete        bool
	IncompleteReasons []IncompleteReason
	Limited           bool
	FilesScanned      int
	FilesReused       int
	FilesErrored      int
	TreeWalks         int
	RowsExamined      int64
	SubseqSteps       int64
	ParserVersion     string
	Revision          uint64
}

// ScanCouldHelp reports whether running another index scan could resolve any
// reason this result is incomplete (missing, stale, or still-owed files).
// A running scan, an unproven folder, or a lasting parse, size, or draft
// problem on the current file revisions cannot be resolved by scanning again
// until a file changes.
func (r DeclarationResult) ScanCouldHelp() bool {
	if !r.Incomplete {
		return false
	}
	for _, reason := range r.IncompleteReasons {
		switch reason {
		case ReasonUncovered, ReasonUncoveredFile, ReasonConcurrentModification:
			return true
		case ReasonWarming, ReasonUnproven,
			ReasonParseOrReadError, ReasonFileOversized, ReasonDraftParseError,
			ReasonDiscoveryError, ReasonPermissionDenied, ReasonAuthorityRevoked, ReasonNotRegular:
		}
	}
	return false
}

// Scope selects audience and hidden-file admission for declaration queries.
type Scope struct {
	HumanAudience bool
	IncludeHidden bool
}

// Mask encodes Scope into a coverage bitmask.
func (s Scope) Mask() int {
	mask := 0
	if s.HumanAudience {
		mask |= 1
	}
	if s.IncludeHidden {
		mask |= 2
	}
	return mask
}

// FileStamp captures modified/change timestamps and file identity for revision keys.
type FileStamp struct {
	Modified int64
	Changed  int64
	Device   uint64
	Inode    uint64
}

// BoundaryFunc identifies a lazy indexing boundary for a root-relative path.
// Returning an empty string means the path is not bounded out.
type BoundaryFunc func(rel string, isDir bool) string

// Boundary is the policy that leaves paths of a root out of the inventory.
// Coverage proved under one identity says nothing under another.
type Boundary struct {
	Identity string
	Path     BoundaryFunc
}

// WatchProof is a process-local freshness token for a root whose filesystem
// watcher has complete, non-faulted coverage. Keep both generations:
// an attached root can advance before its nested store is invalidated.
type WatchProof struct {
	WatchRoot  string
	WatchEpoch uint64
	BootID     string
	Epoch      uint64
	Opened     uint64
	Valid      bool
}

// CleanIndex supplies pinned, watched catalog coverage without a filesystem walk.
type CleanIndex interface {
	Instance() uint64
	Revision() uint64
	ValidateCoverage(ctx context.Context) (instance uint64, revision uint64, clean bool)
	DiscoverFiles(ctx context.Context, subtree string) ([]DiscoveredFile, error)
	Close() error
}

// Host supplies repository-level integration callbacks owned by sourcecatalog.
type Host struct {
	DirPath         func() (string, error)
	IsRootFenced    func(projectID, rootPath string) bool
	AdmitBackground func(ctx context.Context, projectID, rootID, rootPath string) (context.Context, func(), error)
	StampOf         func(os.FileInfo) FileStamp
	PathAllowed     func(rel string, scope Scope) bool
	AdmitStore      func(ctx context.Context, rootPath, file string, admit func() error) error
	MaxOpenStores   int
}

// Query selects declarations from a root's declaration inventory.
type Query struct {
	ProjectID        string
	RootID           string
	RootPath         string
	Scope            Scope
	SubtreePrefix    string
	Name             string
	Prefix           string
	Subseq           string
	FoldCase         bool
	Drafts           DeclarationDraftOverlay
	Extractor        DeclarationExtractor
	Admits           func(relPath string) bool
	AdmitsDir        func(relPath string) bool
	AdmitsCacheKey   string
	Boundary         Boundary
	OpenCleanIndex   func(ctx context.Context) (CleanIndex, bool)
	WatchState       func(ctx context.Context) WatchProof
	MaxFilesPerBatch int
	MaxFileBytes     int64
	WarmOnly         bool
	Limit            int
	RowBudget        func(rowBytes int64) error
	BackgroundWarm   bool
}

// metaRecord holds one row from decl_meta.
type metaRecord struct {
	parserVersion string
	revision      uint64
	totalFiles    int
}

// fileRecord holds one row from decl_files.
type fileRecord struct {
	path          string
	revisionKey   string
	parserVersion string
	state         DeclarationState
	errorMsg      string
	writeGen      uint64
}

// fileUpdate describes one scanned file ready for pre-publish recheck and commit.
type fileUpdate struct {
	path        string
	revisionKey string
	state       DeclarationState
	errorMsg    string
	writeGen    uint64
	rows        []DeclarationRow
	// openedInfo, readBytes, and contentHash are held for pre-publish
	// identity, revision, and bounded content validation.
	openedInfo     os.FileInfo
	readBytes      int64
	contentHash    [32]byte
	hasContentHash bool
	// transient marks a read/inspect failure that is not a property of the
	// file's content. Transient failures are reported to the caller without
	// being persisted under the file's revision or marking the file covered.
	transient       bool
	transientReason IncompleteReason
}

// DiscoveredFile is one regular file discovered from a clean index or root walk.
type DiscoveredFile struct {
	Path        string
	RevisionKey string
}

// fileIssue records an errored or oversized file entry from decl_files_issues.
type fileIssue struct {
	path     string
	state    DeclarationState
	errorMsg string
}

// DeclarationRowBytes estimates the working-memory footprint of one DeclarationRow.
func DeclarationRowBytes(r DeclarationRow) int64 {
	return 96 + int64(len(r.Name)+len(r.FoldKey)+len(r.Kind)+len(r.Path)+len(r.RevisionKey))
}

// CompareDeclarationOrder compares two declarations by the canonical readtags
// order: unsigned name bytes, unsigned path bytes, 1-based line, unsigned kind
// bytes, and parser ordinal.
func CompareDeclarationOrder(a, b DeclarationRow) int {
	if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
		return cmp
	}
	if cmp := strings.Compare(a.Path, b.Path); cmp != 0 {
		return cmp
	}
	if a.Line != b.Line {
		if a.Line < b.Line {
			return -1
		}
		return 1
	}
	if cmp := strings.Compare(a.Kind, b.Kind); cmp != 0 {
		return cmp
	}
	if a.Ordinal != b.Ordinal {
		if a.Ordinal < b.Ordinal {
			return -1
		}
		return 1
	}
	return 0
}

// sortRows sorts declaration rows in canonical readtags order.
func sortRows(rows []DeclarationRow) {
	slices.SortFunc(rows, CompareDeclarationOrder)
}

// FormatRevisionKey formats a canonical revision key (size:mtime:ctime:mode:dev:ino).
func FormatRevisionKey(info os.FileInfo, stamp FileStamp) string {
	if stamp.Device == 0 && stamp.Inode == 0 {
		stamp.Device, stamp.Inode, _ = fspath.StatDevIno(info)
	}
	return fmt.Sprintf("%d:%d:%d:%x:%d:%d", info.Size(), stamp.Modified, stamp.Changed, uint32(info.Mode()), stamp.Device, stamp.Inode)
}

// PathInSubtree reports whether rel is equal to or nested under subtree.
func PathInSubtree(rel, subtree string) bool {
	if subtree == "" || subtree == "." {
		return true
	}
	return rel == subtree || strings.HasPrefix(rel, subtree+"/")
}

func normalizeDir(dir string) string {
	dir = filepath.ToSlash(dir)
	if dir == "" {
		return "."
	}
	if fs.ValidPath(dir) {
		return dir
	}
	return strings.TrimPrefix(path.Clean("/"+dir), "/")
}

func normalizeDraftOverlay(drafts DeclarationDraftOverlay) map[string][]byte {
	if len(drafts) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(drafts))
	for rel, data := range drafts {
		if rel == "." || !fs.ValidPath(rel) {
			continue
		}
		out[rel] = data
	}
	return out
}

func matchesFilter(row DeclarationRow, req Query) bool {
	if req.Name != "" {
		if req.FoldCase {
			return row.FoldKey == strings.ToLower(req.Name)
		}
		return row.Name == req.Name
	}
	if req.Prefix != "" {
		if req.FoldCase {
			return strings.HasPrefix(row.FoldKey, strings.ToLower(req.Prefix))
		}
		return strings.HasPrefix(row.Name, req.Prefix)
	}
	if req.Subseq != "" {
		if req.FoldCase {
			return runeSubseqMatch(row.FoldKey, strings.ToLower(req.Subseq))
		}
		return runeSubseqMatch(row.Name, req.Subseq)
	}
	return true
}

func appendUniqueReason(reasons []IncompleteReason, reason IncompleteReason) []IncompleteReason {
	if reason == "" || slices.Contains(reasons, reason) {
		return reasons
	}
	return append(reasons, reason)
}
