package declindex

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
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
	// file with a syntax error. Others can be missing.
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
	ReasonUncoveredFile          IncompleteReason = "uncovered_file"
	ReasonParseOrReadError       IncompleteReason = "parse_or_read_error"
	ReasonSyntaxError            IncompleteReason = "syntax_error"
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
	// SyntaxError reports that the bytes themselves do not parse, so unchanged
	// bytes give the same declarations and the same error again. After any other
	// failure, such as a parse timeout, there are none and the file is retried.
	SyntaxError bool
	Err         error
	// Facts are stored even for bytes that do not parse. It is nil when
	// nothing is known of the file.
	Facts *filefacts.File
}

// outcome names the state these declarations leave a file in, and why some are
// missing.
func (e DeclarationExtraction) outcome() (DeclarationState, string) {
	switch {
	case e.SyntaxError && e.Err == nil:
		return DeclarationStatePartial, "syntax error"
	case e.SyntaxError:
		return DeclarationStatePartial, e.Err.Error()
	case e.Err != nil:
		return DeclarationStateError, e.Err.Error()
	}
	return DeclarationStateComplete, ""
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

// DeclarationRow is one persisted or draft-overlaid source declaration.
type DeclarationRow struct {
	Name        string
	FoldKey     string
	Kind        string
	Path        string
	Line        int // 1-based
	Ordinal     int
	RevisionKey string
}

// DeclarationFileError names an admitted file or directory whose declarations
// are not all known. The message does not repeat the path.
type DeclarationFileError struct {
	Path string
	// State is partial when the file's recognised declarations are among the
	// rows, and otherwise says why it has none.
	State DeclarationState
	Error string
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

// FileStamp captures modified and metadata-change timestamps for revision identity.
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

// WatchProof is a process-local freshness token for a root whose filesystem
// watcher has complete, non-faulted coverage. Keep both generations:
// an attached root can advance before its nested store is invalidated.
type WatchProof struct {
	WatchRoot      string
	WatchEpoch     uint64
	BootID         string
	Epoch          uint64
	Opened         uint64
	PolicyIdentity string
	Valid          bool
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
	DirPath         func() (string, error)
	IsRootFenced    func(projectID, rootPath string) bool
	AdmitBackground func(ctx context.Context, projectID, rootID, rootPath string) (context.Context, func(), error)
	StampOf         func(os.FileInfo) FileStamp
	PathAllowed     func(rel string, scope Scope) bool
	MaxOpenStores   int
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

// Query selects declarations from a root's declaration inventory.
type Query struct {
	ProjectID      string
	RootID         string
	RootPath       string
	Within         string
	Scope          Scope
	Name           string
	Prefix         string
	Subseq         string
	FoldCase       bool
	Extractor      DeclarationExtractor
	Admits         func(relPath string) bool
	Boundary       BoundaryFunc
	OpenCleanIndex func(ctx context.Context) (CleanIndex, bool)
	WatchState     func(ctx context.Context) WatchProof
	WarmOnly       bool
	Limit          int
	BackgroundWarm bool
	facts          FactQuery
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
	// openedInfo and readBytes are held for pre-publish identity/revision recheck.
	openedInfo os.FileInfo
	readBytes  int64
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
	return fmt.Sprintf("%d:%d:%d:%x:%x:%x", info.Size(), stamp.Modified, stamp.Changed, uint32(info.Mode()), stamp.Device, stamp.Inode)
}

// CatalogMetaPrefix formats the (size:mtime:) prefix used by index-discovered files.
func CatalogMetaPrefix(size int64, modTime time.Time) string {
	return fmt.Sprintf("%d:%d:", size, modTime.UnixNano())
}

func appendUniqueReason(reasons []IncompleteReason, reason IncompleteReason) []IncompleteReason {
	if reason == "" || slices.Contains(reasons, reason) {
		return reasons
	}
	return append(reasons, reason)
}
