// Package layeredfs implements the platform-neutral layered filesystem core
// and mutation journal for worker views.
package layeredfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// FormatVersion is the durable mutation journal schema version.
const FormatVersion = 1

var (
	ErrViewReleased = errors.New("layeredfs: view has been released")
	// ErrBackingUnavailable is a parked view whose backing directories cannot be reopened as they were.
	ErrBackingUnavailable         = errors.New("layeredfs: view backing is unavailable")
	ErrStaleHandle                = errors.New("layeredfs: stale or invalid handle")
	ErrPathEscape                 = errors.New("layeredfs: path escapes root boundary")
	ErrSymlinkEscape              = errors.New("layeredfs: symlink or directory replacement escapes root boundary")
	ErrSourceChangedDuringCapture = errors.New("layeredfs: source changed during coherent base capture")
	ErrGitPending                 = errors.New("layeredfs: private git initialization is pending")
	ErrBarrierActive              = errors.New("layeredfs: checkpoint barrier is active")
	// ErrBarrierExpired is a checkpoint barrier that held mutations past its bound; it has already
	// admitted them again.
	ErrBarrierExpired       = errors.New("layeredfs: checkpoint barrier passed its hold bound")
	ErrInvalidRoot          = errors.New("layeredfs: invalid or unknown root")
	ErrUnsupportedOperation = errors.New("layeredfs: operation not supported")
)

type NodeID uint64
type Generation uint64
type HandleID uint64
type LayerSource string

const (
	LayerPrivate LayerSource = "private"
	LayerParent  LayerSource = "parent"
	LayerTrunk   LayerSource = "trunk"
	LayerGit     LayerSource = "git"
)

type EntryKind string

const (
	EntryAbsent    EntryKind = "absent"
	EntryRegular   EntryKind = "regular"
	EntryDirectory EntryKind = "directory"
	EntrySymlink   EntryKind = "symlink"
	EntryFIFO      EntryKind = "fifo"
	EntrySocket    EntryKind = "socket"
)

// IsSpecial reports a rendezvous node. Its state lives in the kernel, so it exists in a live view
// but has no content: checkpoints and promotion treat its path as absent.
func (k EntryKind) IsSpecial() bool { return k == EntryFIFO || k == EntrySocket }

type QualifiedPath struct {
	RootID string `json:"root_id"`
	Rel    string `json:"rel"`
}

type RootSpec struct {
	ID        string
	Label     string
	TrunkPath string
	Subroot   string
	IsPrimary bool
	// Hidden are root-relative paths of engine storage the root contains. They resolve as absent, are
	// never listed, and cannot be created.
	Hidden []string
	// HiddenNames are names of engine storage hidden at any depth, such as a placement folder made
	// after the view started.
	HiddenNames []string
	// Folding is how the root's source compares names. Left unset, the core reads it from the
	// filesystem holding TrunkPath.
	Folding NameFolding
}

type ParentEntry struct {
	Kind       EntryKind         `json:"kind"`
	Mode       fs.FileMode       `json:"mode"`
	Size       int64             `json:"size"`
	ModTime    time.Time         `json:"mod_time"`
	SHA256     string            `json:"sha256,omitempty"`
	LinkTarget string            `json:"link_target,omitempty"`
	Xattrs     map[string][]byte `json:"xattrs,omitempty"`
	LinkGroup  string            `json:"link_group,omitempty"`
	BackingAbs string            `json:"-"`
	// Synthetic is a folder known only from what a checkpoint records in it.
	Synthetic bool `json:"-"`
	// Replaced is a folder made where there was a file or link, so nothing older is in it.
	Replaced bool `json:"-"`
}

type ParentLayer interface {
	Lookup(qpath QualifiedPath) (ParentEntry, bool, error)
	OpenContent(qpath QualifiedPath) (*osFileReadHandle, error)
	ListDir(qpath QualifiedPath) (map[string]ParentEntry, error)
}

type LowerProvider interface {
	Lstat(rel string) (LowerEntry, error)
	ReadDir(rel string) ([]LowerDirEntry, error)
	OpenRead(rel string) (ReadSeekCloser, LowerEntry, error)
	Readlink(rel string) (string, error)
	ListXattr(rel string) (map[string][]byte, error)
}

// MutableGitProvider is an optional LowerProvider capability exposed by privategit
// so Core mutations under .git operate directly on the view's private Git directory.
type MutableGitProvider interface {
	LowerProvider
	ResolveMutableGitTarget(rel string) (hostPath string, isRepoRoot bool, ok bool, err error)
}

type ReadSeekCloser interface {
	Read([]byte) (int, error)
	ReadAt([]byte, int64) (int, error)
	Seek(int64, int) (int64, error)
	Close() error
}

type LowerEntry struct {
	Kind       EntryKind
	Mode       fs.FileMode
	Size       int64
	ModTime    time.Time
	Dev        uint64
	Ino        uint64
	CtimeSec   int64
	CtimeNsec  int64
	UID        uint32
	GID        uint32
	Nlink      uint32
	LinkTarget string
}

type LowerDirEntry struct {
	Name string
	Kind EntryKind
	Mode fs.FileMode
	Ino  uint64
}

type GitInterceptOutcome struct {
	Intercepted  bool
	RedirectRoot string
	RedirectRel  string
}

// GitPreparingError is an access to a private repository that is still being prepared. Done closes when
// it no longer is.
type GitPreparingError struct{ Done <-chan struct{} }

func (*GitPreparingError) Error() string {
	return "layeredfs: private git repository is being prepared"
}

type GitInterceptor interface {
	InterceptGitAccess(viewID string, qpath QualifiedPath, writeIntent bool) (GitInterceptOutcome, error)
}

type ObservationKind string

const (
	ObserveLookup   ObservationKind = "lookup"
	ObserveStat     ObservationKind = "stat"
	ObserveRead     ObservationKind = "read"
	ObserveReadDir  ObservationKind = "readdir"
	ObserveReadlink ObservationKind = "readlink"
)

type ObservationEvent struct {
	ViewID           string
	Path             QualifiedPath
	Layer            LayerSource
	NodeID           NodeID
	Generation       Generation
	Kind             ObservationKind
	Size             int64
	ModTimeNS        int64
	SHA256           string
	Ino              uint64
	Dev              uint64
	WatchEpochBootID string
	WatchEpochValue  uint64
	HasWatchEpoch    bool
}

type ObservationSink interface {
	RecordObservation(ev ObservationEvent)
}

// WatchEpochSnapshotting is optionally implemented by an ObservationSink to
// capture a root's watch epoch when a read begins, before the read finishes.
type WatchEpochSnapshotting interface {
	WatchEpochForRoot(rootID string) (bootID string, value uint64)
}

// FaultHooks provides deterministic test hooks for concurrency barriers and fault injection.
type FaultHooks struct {
	// BarrierExpiry replaces a barrier's hold-bound timer.
	BarrierExpiry          func() <-chan time.Time
	BeforeAppendLock       func(qpath QualifiedPath, data []byte)
	WriteAtFunc            func(qpath QualifiedPath, file *os.File, data []byte, offset int64) (int, error)
	LowerXattrHook         func(qpath QualifiedPath) error
	WorkingFileHashReader  func(qpath QualifiedPath, r io.Reader) (io.Reader, error)
	JournalSyncHook        func(phase string) error
	ReleaseWaitHook        func(stage string)
	NamespacePreCommitHook func(op string, qpath QualifiedPath)
}

// DefaultBarrierHoldBound is how long a checkpoint barrier may hold a view's mutations. A worker's
// writes wait while it holds, so past this a checkpoint fails rather than stalling the worker.
const DefaultBarrierHoldBound = 5 * time.Second

type Config struct {
	// BarrierHoldBound bounds a checkpoint barrier's hold; zero is DefaultBarrierHoldBound.
	BarrierHoldBound time.Duration
	// FoldingProbe reads a root's name folding where its spec leaves it unset; nil uses
	// ProbeNameFolding.
	FoldingProbe   func(dir string) NameFolding
	ViewID         string
	BackingDir     string
	Roots          []RootSpec
	ActiveRootID   string
	ParentLayers   []ParentLayer
	GitInterceptor GitInterceptor
	// MaxGitWaiters bounds the operations that wait for a private repository that is being prepared,
	// for a server whose requests share its places. Any further one, and every write, returns
	// GitPreparingError, for the server to have asked again. Zero is no bound.
	MaxGitWaiters int64
	// GitWait is how long one operation waits for such a repository before it returns
	// GitPreparingError, for a server whose client gives up on a request without an answer. Zero is no
	// bound. The preparation goes on.
	GitWait             time.Duration
	GitAllowPassthrough bool
	ObservationSink     ObservationSink
	MaxCaptureRetries   int
	CaptureRetryHook    func(qpath QualifiedPath, attempt int)
	LookupRaceHook      func(qpath QualifiedPath, component string)
	FaultHooks          *FaultHooks
}

// EntryAttr carries unified attributes returned by Stat/Lstat/GetAttr.
type EntryAttr struct {
	NodeID     NodeID
	OriginID   NodeID
	Generation Generation
	Layer      LayerSource
	Kind       EntryKind
	Mode       fs.FileMode
	Size       int64
	ModTime    time.Time
	ATime      time.Time
	CTime      time.Time
	Nlink      uint32
	LinkTarget string
	Xattrs     map[string][]byte
}

type DirEntry struct {
	Name       string
	NodeID     NodeID
	OriginID   NodeID
	Generation Generation
	Kind       EntryKind
	Mode       fs.FileMode
	Size       int64
	ModTime    time.Time
	Layer      LayerSource
}

// StableID is the identity a protocol handle or inode number should carry: a copied-up node keeps
// the identity of the lower object it came from.
func (a EntryAttr) StableID() NodeID {
	if a.OriginID != 0 {
		return a.OriginID
	}
	return a.NodeID
}

// StableID is the identity of a listed entry, matching EntryAttr.StableID for the same object.
func (e DirEntry) StableID() NodeID {
	if e.OriginID != 0 {
		return e.OriginID
	}
	return e.NodeID
}

// BackingCapacity is the capacity of the filesystem holding private working storage.
type BackingCapacity struct {
	TotalBytes, FreeBytes, AvailableBytes, TotalFiles, FreeFiles uint64
}

type Stats struct {
	LowerDirReads int64
	LowerLookups  int64
	// LowerContentReads counts lower files opened for content, leaving out Git metadata.
	LowerContentReads int64
	PhysicalCopyUps   int64
	LogicalChanges    int64
	CapturedBaseBytes int64
	JournalEntries    int64
	Flushes           int64
	// BarrierExpiries counts checkpoint barriers their hold bound ended.
	BarrierExpiries int64
	// WorkingLogRecords counts records appended to the working log.
	WorkingLogRecords int64
}

type OpenFlags int

const (
	OpenReadOnly  OpenFlags = 0
	OpenWriteOnly OpenFlags = 1 << 0
	OpenReadWrite OpenFlags = 1 << 1
	OpenCreate    OpenFlags = 1 << 2
	OpenExclusive OpenFlags = 1 << 3
	OpenTruncate  OpenFlags = 1 << 4
	OpenAppend    OpenFlags = 1 << 5
	OpenNoFollow  OpenFlags = 1 << 6
	OpenDirectory OpenFlags = 1 << 7
)

func (f OpenFlags) hasWriteIntent() bool {
	return f&(OpenWriteOnly|OpenReadWrite|OpenCreate|OpenTruncate|OpenAppend) != 0
}

type SetAttrRequest struct {
	Mode     *fs.FileMode
	UID      *uint32
	GID      *uint32
	Size     *int64
	ATime    *time.Time
	MTime    *time.Time
	NoFollow bool
}

func MapErrno(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	var preparing *GitPreparingError
	switch {
	case errors.Is(err, ErrStaleHandle), errors.Is(err, ErrViewReleased):
		return syscall.ESTALE
	case errors.As(err, &preparing):
		return syscall.EAGAIN
	case errors.Is(err, ErrPathEscape), errors.Is(err, ErrSymlinkEscape), errors.Is(err, ErrGitPending):
		return syscall.EACCES
	case errors.Is(err, ErrSourceChangedDuringCapture), errors.Is(err, ErrBarrierActive):
		return syscall.EAGAIN
	case errors.Is(err, ErrUnsupportedOperation):
		return syscall.ENOTSUP
	case errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, fs.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, fs.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, fs.ErrInvalid):
		return syscall.EINVAL
	default:
		return syscall.EIO
	}
}
