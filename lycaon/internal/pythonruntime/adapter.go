package pythonruntime

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"time"
)

// Namespace identifies the distinct filesystem domains exposed to a guest.
type Namespace string

const (
	NamespaceRuntime    Namespace = "runtime"
	NamespacePackages   Namespace = "packages"
	NamespaceScratch    Namespace = "scratch"
	NamespaceWorkspace  Namespace = "workspace"
	NamespaceNullDevice Namespace = "null_device"
)

// CanonicalTarget uniquely identifies a resource across namespaces, roots,
// worker branches, and document/entry identities.
type CanonicalTarget struct {
	Namespace  Namespace `json:"namespace"`
	RootID     string    `json:"root_id,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	RelPath    string    `json:"rel_path"`
	DocumentID string    `json:"document_id,omitempty"`
	EntryID    string    `json:"entry_id,omitempty"`
}

// Errno represents a POSIX/WASI-compatible filesystem error returned across
// the byte-oriented guest descriptor boundary.
type Errno uint32

const (
	ErrnoSuccess Errno = iota
	ErrnoENOENT
	ErrnoEEXIST
	ErrnoEACCES
	ErrnoEPERM
	ErrnoEISDIR
	ErrnoENOTDIR
	ErrnoEXDEV
	ErrnoEINVAL
	ErrnoEBADF
	ErrnoENOSPC
	ErrnoEROFS
	ErrnoEIO
)

// String returns the symbolic POSIX/WASI errno name.
func (e Errno) String() string {
	switch e {
	case ErrnoSuccess:
		return "SUCCESS"
	case ErrnoENOENT:
		return "ENOENT"
	case ErrnoEEXIST:
		return "EEXIST"
	case ErrnoEACCES:
		return "EACCES"
	case ErrnoEPERM:
		return "EPERM"
	case ErrnoEISDIR:
		return "EISDIR"
	case ErrnoENOTDIR:
		return "ENOTDIR"
	case ErrnoEXDEV:
		return "EXDEV"
	case ErrnoEINVAL:
		return "EINVAL"
	case ErrnoEBADF:
		return "EBADF"
	case ErrnoENOSPC:
		return "ENOSPC"
	case ErrnoEROFS:
		return "EROFS"
	case ErrnoEIO:
		return "EIO"
	default:
		return fmt.Sprintf("ERRNO(%d)", uint32(e))
	}
}

// Error implements the error interface for non-zero Errno values.
func (e Errno) Error() string {
	return e.String()
}

// OpenFlags specifies guest file open intent across the descriptor boundary.
type OpenFlags uint32

const (
	OpenRead OpenFlags = 1 << iota
	OpenWrite
	OpenCreate
	OpenExclusive
	OpenTruncate
	OpenAppend
	OpenDirectory
	OpenNoFollow
)

// ReadsExistingContent reports whether opening an existing file with these
// flags lets the caller observe its prior bytes. Write-only opens and
// truncating opens (including read-write truncate such as "w+") cannot expose
// prior content.
func (f OpenFlags) ReadsExistingContent() bool {
	if f&OpenTruncate != 0 {
		return false
	}
	if f&OpenRead != 0 {
		return true
	}
	return f&(OpenWrite|OpenCreate|OpenAppend) == 0
}

// OpenRequest describes a byte-oriented guest file open crossing into Go.
type OpenRequest struct {
	Path        string
	Flags       OpenFlags
	Mode        fs.FileMode
	OriginFrame *DeclaredFrame
}

// StatInfo carries guest-visible file metadata along with its canonical target.
type StatInfo struct {
	Target     CanonicalTarget
	Name       string
	Size       int64
	Mode       fs.FileMode
	AccessTime time.Time
	ModTime    time.Time
	IsDir      bool
	IsSymlink  bool
	Dev        uint64
	Inode      uint64
}

// DirEntry describes a single entry returned by WorkspaceAdapter.ReadDir.
type DirEntry struct {
	Name      string
	IsDir     bool
	IsSymlink bool
	Mode      fs.FileMode
}

// Workspace operations a Python run publishes. PublishedChange, overlay
// events and publication records name one of these.
const (
	WorkspaceCreate = "create"
	WorkspaceWrite  = "write"
	WorkspaceDelete = "delete"
	WorkspaceMove   = "move"
	WorkspaceMkdir  = "mkdir"
)

// WorkspaceOpLandsFile reports whether a landed operation changes one file
// at its target: a create, write, delete or move does; mkdir does not.
func WorkspaceOpLandsFile(op string) bool {
	switch op {
	case WorkspaceCreate, WorkspaceWrite, WorkspaceDelete, WorkspaceMove:
		return true
	default:
		return false
	}
}

// PublishedChange records one surviving workspace mutation committed during
// clean-success settlement.
type PublishedChange struct {
	Target            CanonicalTarget  `json:"target"`
	Operation         string           `json:"operation"`
	PreviousTarget    *CanonicalTarget `json:"previous_target,omitempty"`
	BaseRevision      string           `json:"base_revision,omitempty"`
	CommittedRevision string           `json:"committed_revision,omitempty"`
	BytesWritten      int64            `json:"bytes_written,omitempty"`
}

// RevisionConflict records a canonical target whose revision changed between
// earliest base pin and settlement.
type RevisionConflict struct {
	Target           CanonicalTarget `json:"target"`
	ExpectedRevision string          `json:"expected_revision"`
	ActualRevision   string          `json:"actual_revision"`
}

// FileChangeFailure is why a file change that was to go through is not on disk.
type FileChangeFailure string

const (
	// FileChangeConflict: the file changed after the program was allowed to.
	FileChangeConflict FileChangeFailure = "conflict"
	// FileChangeRefused: the change was refused while it was made.
	FileChangeRefused FileChangeFailure = "refused"
	// FileChangeUnresolved: a stop left it open whether the change was made.
	FileChangeUnresolved FileChangeFailure = "unresolved"
	// FileChangeDependent: an earlier change to the same entry was not made.
	FileChangeDependent FileChangeFailure = "dependent"
	// FileChangeUnmerged: the open document holds the change. The file changed
	// outside the editor, so a person has to merge both.
	FileChangeUnmerged FileChangeFailure = "unmerged"
	// FileChangeUnsaved: the open document holds the change. Saving it failed.
	FileChangeUnsaved FileChangeFailure = "unsaved"
	// FileChangeStopped: its chat was deleted first.
	FileChangeStopped FileChangeFailure = "stopped"
	// FileChangeFailed: writing failed.
	FileChangeFailed FileChangeFailure = "failed"
)

// FailedChange is a file change that was to go through and is not on disk. The
// other changes of its program are.
type FailedChange struct {
	Target    CanonicalTarget   `json:"target"`
	Operation string            `json:"operation"`
	Reason    FileChangeFailure `json:"reason"`
	Conflict  *RevisionConflict `json:"conflict,omitempty"`
}

// SettlementReport summarizes clean-success publication or failure discard of
// the per-program workspace overlay.
type SettlementReport struct {
	CleanCompletion bool              `json:"clean_completion"`
	Published       []PublishedChange `json:"published,omitempty"`
	Discarded       []CanonicalTarget `json:"discarded,omitempty"`
	// Unsaved names the changes that a failed publication did not reach.
	Unsaved   []CanonicalTarget  `json:"unsaved,omitempty"`
	Conflicts []RevisionConflict `json:"conflicts,omitempty"`
	Failed    []FailedChange     `json:"failed,omitempty"`
	// Waiting changes go through and are not made yet.
	Waiting             []CanonicalTarget `json:"waiting,omitempty"`
	PartialFailure      error             `json:"-"`
	PartialFailureError string            `json:"partial_failure_error,omitempty"`
}

// NotSaved names the changes that are not on disk. One that may or may not have
// been made is not among them.
func (r *SettlementReport) NotSaved() []CanonicalTarget {
	out := slices.Concat(r.Discarded, r.Unsaved)
	for _, failed := range r.Failed {
		if failed.Reason != FileChangeUnresolved {
			out = append(out, failed.Target)
		}
	}
	return append(out, r.Waiting...)
}

// GuestFile is the byte-oriented open descriptor handle returned by
// WorkspaceAdapter.Open. CPython handles text codecs and buffering above it.
type GuestFile interface {
	Read(p []byte) (int, Errno)
	Write(p []byte) (int, Errno)
	SeekGuest(offset int64, whence int) (int64, Errno)
	Truncate(size int64) Errno
	Sync() Errno
	Stat() (StatInfo, Errno)
	Close() Errno
}

// TimestampAdapter is optionally implemented by WorkspaceAdapter instances
// that support path-level timestamp mutations with explicit follow control.
type TimestampAdapter interface {
	Utimens(ctx context.Context, path string, atim, mtim int64, followSymlinks bool) Errno
}

// TimestampGuestFile is optionally implemented by GuestFile handles that
// support descriptor-level timestamp mutations.
type TimestampGuestFile interface {
	Utimens(atim, mtim int64) Errno
}

// MeteredGuestFile is optionally implemented by GuestFile handles that compute
// exact staged memory growth (including loading unloaded text and sparse gaps)
// and reserve it through reserve before allocating.
type MeteredGuestFile interface {
	WriteMetered(p []byte, reserve func(int64) bool) (int, Errno)
	TruncateMetered(size int64, reserve func(int64) bool) Errno
}

// WorkspaceAdapter mediates all guest filesystem operations.
type WorkspaceAdapter interface {
	Open(ctx context.Context, req OpenRequest) (GuestFile, Errno)
	Stat(ctx context.Context, path string) (StatInfo, Errno)
	Lstat(ctx context.Context, path string) (StatInfo, Errno)
	ReadDir(ctx context.Context, path string) ([]DirEntry, Errno)
	Mkdir(ctx context.Context, path string, perm fs.FileMode) Errno
	Unlink(ctx context.Context, path string) Errno
	Rmdir(ctx context.Context, path string) Errno
	// Rename moves oldPath to newPath within the same mount, returning
	// ErrnoEXDEV for unsupported cross-mount renames.
	Rename(ctx context.Context, oldPath, newPath string) Errno
	Readlink(ctx context.Context, path string) (string, Errno)
}

// SettledWorkspace is the workspace of one program, whose changes are held until
// the program ends.
type SettledWorkspace interface {
	WorkspaceAdapter
	// Settle makes the changes of a program that finished cleanly and drops
	// those of any other.
	Settle(ctx context.Context, cleanCompletion bool) (*SettlementReport, error)
}
