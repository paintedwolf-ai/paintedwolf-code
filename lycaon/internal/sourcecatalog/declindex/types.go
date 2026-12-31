package declindex

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
)

// DeclarationState records what is known of one file's declarations.
type DeclarationState string

const (
	DeclarationStateComplete DeclarationState = "complete"
	// DeclarationStateEmpty also covers a file whose language has no
	// declarations, whatever its size.
	DeclarationStateEmpty DeclarationState = "empty"
	// DeclarationStatePartial has the declarations that were recognised in a
	// file of which a part, or all, cannot be read. Others can be missing.
	DeclarationStatePartial   DeclarationState = "partial"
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
	ReasonDraftParseError        IncompleteReason = "draft_parse_error"
	ReasonUncoveredFile          IncompleteReason = "uncovered_file"
	ReasonParseOrReadError       IncompleteReason = "parse_or_read_error"
	ReasonPartlyRead             IncompleteReason = "partly_read"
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
	// Err says why declarations are missing, or can be.
	Err error
	// Final reports that unchanged bytes give the same declarations and the same
	// error again, as with a syntax error. After any other failure, such as a
	// parse timeout, there are none and the file is retried.
	Final bool
	// Facts are stored even for bytes that do not parse. It is nil when
	// nothing is known of the file.
	Facts *filefacts.File
}

// outcome names the state these declarations leave a file in, and why some are
// missing.
func (e DeclarationExtraction) outcome() (DeclarationState, string) {
	switch {
	case e.Err == nil:
		return DeclarationStateComplete, ""
	case e.Final:
		return DeclarationStatePartial, e.Err.Error()
	}
	return DeclarationStateError, e.Err.Error()
}

// DeclarationExtractor extracts verified source declarations from file bytes.
// Implementations must exclude synthetic headings and never include source text.
// ExtractDeclarations is called from several goroutines at once.
type DeclarationExtractor interface {
	ParserVersion() string
	// Provides reports whether files in this file's language have declarations.
	// The first bytes of a file that is too large to analyze are enough.
	Provides(ctx context.Context, relPath string, content []byte) bool
	ExtractDeclarations(ctx context.Context, relPath string, content []byte) DeclarationExtraction
}

// DeclarationRow is one persisted source declaration.
type DeclarationRow struct {
	Name        string
	FoldKey     string
	Kind        string
	Path        string
	Line        int // 1-based
	Ordinal     int
	RevisionKey string
}

// DeclarationFileGapKind describes how a file's state leaves its declarations
// incomplete or missing.
type DeclarationFileGapKind string

const (
	DeclarationFileGapNone    DeclarationFileGapKind = ""
	DeclarationFileGapPartial DeclarationFileGapKind = "partial"
	DeclarationFileGapMissing DeclarationFileGapKind = "missing"
)

// DeclarationFileError names an admitted file or directory whose declarations
// are not all known. The message does not repeat the path.
type DeclarationFileError struct {
	Path string
	// State is partial when the file's recognised declarations are among the
	// rows, and otherwise says why it has none.
	State DeclarationState
	Error string
}

// GapSummary classifies the error and formats a concise diagnostic summary.
func (e DeclarationFileError) GapSummary() (DeclarationFileGapKind, string) {
	if e.Error == "" {
		return DeclarationFileGapNone, ""
	}
	if e.State == DeclarationStatePartial {
		return DeclarationFileGapPartial, fmt.Sprintf("%s: partial declarations: %s", e.Path, e.Error)
	}
	return DeclarationFileGapMissing, fmt.Sprintf("%s: no declarations: %s", e.Path, e.Error)
}

// DeclarationResult is the output of Enumerate. A file that cannot be used takes
// away its own declarations only: Rows has those of every other file.
type DeclarationResult struct {
	Rows   []DeclarationRow
	Errors []DeclarationFileError
	// Unscanned means that files were left out because no scan has settled them
	// yet, so another scan would find more. Errors do not need one.
	Unscanned bool
	// Retry means that a failure among Errors may pass: another scan tries those
	// files again, whether or not they changed.
	Retry             bool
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

// ChangeFloor decides whether an unchanged revision key proves unchanged
// bytes. It is taken before the observation and the read.
type ChangeFloor interface {
	Settles(seen fspath.FileObservation) bool
}

// BoundaryFunc names the lazy indexing boundary that holds a root-relative
// directory, or returns an empty string when none does. A file is bounded by
// the directories above it.
type BoundaryFunc func(dir string) string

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
	DiscoverFiles(ctx context.Context) ([]DiscoveredFile, error)
	Close() error
}

// Host supplies repository-level integration callbacks owned by sourcecatalog.
type Host struct {
	SecretMatcher    *secretmatch.Matcher
	SecretMatcherErr error
	DirPath          func() (string, error)
	IsRootFenced     func(projectID, rootPath string) bool
	AdmitBackground  func(ctx context.Context, projectID, rootID, rootPath string) (context.Context, func(), error)
	StampOf          func(os.FileInfo) FileStamp
	PathAllowed      func(rel string, scope Scope) bool
	AdmitStore       func(ctx context.Context, rootPath, file string, admit func() error) error
	MaxOpenStores    int
	// AwaitFile waits until no maintenance is about to remove the store file.
	AwaitFile func(ctx context.Context, file string) error
	// YieldBackground gives up the scan's admission and waits to be admitted
	// again, so that more urgent work goes first.
	YieldBackground func(ctx context.Context) error
	// ChangeFloor asks what is promised about later changes to the open file.
	// Nil asks the platform.
	ChangeFloor func(*os.File) ChangeFloor
}

// Tree names the files one store holds the declarations of.
type Tree struct {
	Key       string
	ProjectID string
	RootID    string
	RootPath  string
	// Within is the attached root that holds RootPath. Empty means RootPath.
	Within string
}

func (t Tree) attached() string {
	return filepath.Clean(cmp.Or(t.Within, t.RootPath))
}

// DeclarationDraftOverlay maps root-relative slash paths to live unsaved
// editor buffer bytes that supersede persisted rows for those paths.
type DeclarationDraftOverlay map[string][]byte

// DeclarationRowBytes estimates the working-memory footprint of one DeclarationRow.
func DeclarationRowBytes(r DeclarationRow) int64 {
	return 96 + int64(len(r.Name)+len(r.FoldKey)+len(r.Kind)+len(r.Path)+len(r.RevisionKey))
}

// Query selects declarations from a root's declaration inventory.
type Query struct {
	ProjectID        string
	RootID           string
	RootPath         string
	Within           string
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
	facts            FactQuery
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
	contentSHA256 string
	// settled means the bytes were read while any later change had to move
	// ctime, so a matching revisionKey is enough. On macOS that excludes changes
	// another program holds unflushed in a memory map.
	settled       bool
	parserVersion string
	state         DeclarationState
	errorMsg      string
	writeGen      uint64
}

// fileUpdate describes one scanned file ready for pre-publish recheck and commit.
type fileUpdate struct {
	path          string
	revisionKey   string
	contentSHA256 string
	settled       bool
	state         DeclarationState
	errorMsg      string
	writeGen      uint64
	rows          []DeclarationRow
	facts         *filefacts.File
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
	// CatalogMetaOnly is true when discovered from an index (size:mtime prefix)
	// rather than live os.Lstat (size:mtime:ctime:mode:dev:ino).
	CatalogMetaOnly bool
	Size            int64
}

// fileIssue is an entry of decl_files_issues.
type fileIssue struct {
	path     string
	state    DeclarationState
	errorMsg string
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
			ok, _ := runeSubseqMatchSteps(row.FoldKey, strings.ToLower(req.Subseq))
			return ok
		}
		ok, _ := runeSubseqMatchSteps(row.Name, req.Subseq)
		return ok
	}
	return true
}
func appendUniqueReason(reasons []IncompleteReason, reason IncompleteReason) []IncompleteReason {
	if reason == "" || slices.Contains(reasons, reason) {
		return reasons
	}
	return append(reasons, reason)
}
