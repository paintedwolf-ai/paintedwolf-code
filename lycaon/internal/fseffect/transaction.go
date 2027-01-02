// Package fseffect applies changes through verified directory descriptors.
package fseffect

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	// ErrDestinationExists means exclusive publication left an occupant intact.
	ErrDestinationExists = fmt.Errorf("commit exclusive create: %w", os.ErrExist)
	// ErrInvalidPath marks an absolute, empty, or traversing relative path.
	ErrInvalidPath = errors.New("filesystem effect path is invalid")
	// ErrSymlink marks a path component that would require symlink traversal.
	// Reads follow links only while every hop remains inside the root.
	ErrSymlink = errors.New("filesystem effect refuses symlink traversal")
	// ErrPostcondition means committed bytes differ from the staged stream.
	ErrPostcondition = errors.New("filesystem effect postcondition failed")
	// ErrUnsupported means the host lacks the descriptor-relative implementation.
	ErrUnsupported = errors.New("filesystem effect unsupported on this platform")
)

// Location pairs a root capability with a relative target.
type Location struct {
	Root string
	Rel  string
}

// Result identifies staged bytes and the publication state actually reached.
// An error does not imply that the destination remained unchanged.
type Result struct {
	Bytes       int64
	SHA256      string
	Publication PublicationState
	Verified    bool   // Committed bytes confirmed independently of directory sync.
	Remainder   string // Path to the earlier version left aside when the save landed but the final unlink failed.
}

// Target exposes the destination through its held parent.
type Target interface {
	Open() (*os.File, error)
	Lstat() (os.FileInfo, error)
}

// ReplaceRequest describes one guarded atomic replacement.
type ReplaceRequest struct {
	Location
	// ExpectedParentIdentity fences publication to an observed directory.
	ExpectedParentIdentity string
	Source                 io.Reader
	// CopyBuffer is caller-admitted stream scratch, retained through Commit.
	CopyBuffer []byte
	// Mode never publishes setuid or setgid: those bits belong to the content they were granted to.
	Mode os.FileMode
	// CreateOnly publishes only at a free name; a taken one returns os.ErrExist.
	// A volume that cannot rename exclusively gets the content written at the
	// name itself, where a stop or a failure can leave a partial file.
	CreateOnly bool
	// PreserveMode resolves the destination mode under the target lock.
	PreserveMode bool
	// DirMode applies to created parents; zero uses defaultDirMode.
	DirMode os.FileMode
	// ReviewStaged may await user input without holding the destination lock.
	ReviewStaged func(Target, Result) error
	// BeforeCommit revalidates the destination under the lock.
	BeforeCommit func(Target, Result) error
	// NoReplace requires the held rename to leave an existing entry intact.
	NoReplace bool
}

// RemovalKind is the entry selected before a removal is authorized.
type RemovalKind uint8

const (
	RemoveFile RemovalKind = iota + 1
	RemoveFolder
	RemoveLink
)

// Matches checks an observed entry without following links.
func (kind RemovalKind) Matches(mode os.FileMode) bool {
	switch kind {
	case RemoveFile:
		return mode.IsRegular()
	case RemoveFolder:
		return mode.IsDir()
	case RemoveLink:
		return mode&os.ModeSymlink != 0
	}
	return false
}

func (r RemoveRequest) validate() error {
	switch r.Kind {
	case RemoveFile:
		if r.LinkSHA256 == "" {
			return nil
		}
	case RemoveFolder:
		if r.BeforeCommit == nil && r.LinkSHA256 == "" {
			return nil
		}
	case RemoveLink:
		if r.LinkSHA256 != "" {
			return nil
		}
	}
	return fmt.Errorf("invalid removal kind or verification")
}

// RemoveRequest describes a descriptor-relative deletion.
// BeforeCommit verifies the selected regular file or, after its text, the link.
type RemoveRequest struct {
	Kind RemovalKind
	Location
	BeforeCommit func(Target) error
	// LinkSHA256 pins the text of a symbolic link removed as an entry.
	LinkSHA256 string
}

// LinkRequest publishes a symbolic link as an entry. Target is stored exactly
// as supplied; callers must admit its resolved address before publication.
type LinkRequest struct {
	Location
	Target       string
	Replace      bool
	BeforeCommit func(Target) error
}

// Link creates or atomically replaces a symbolic link through a held parent.
func Link(req LinkRequest) (PublicationState, error) { return platformLink(req) }

// ModeUpdateRequest describes a guarded permission change on one held entry.

type ModeUpdateRequest struct {
	Location
	Update       func(os.FileMode) os.FileMode
	BeforeCommit func(*os.File, os.FileInfo) error
}

// ModeUpdateResult reports the permission transition applied to the held entry.
type ModeUpdateResult struct {
	Before os.FileMode
	After  os.FileMode
}

func resolveModeUpdate(
	current os.FileMode,
	update func(os.FileMode) os.FileMode,
) (ModeUpdateResult, os.FileMode) {
	before := current.Perm()
	after := before
	if update != nil {
		after = update(before).Perm()
	}
	special := current & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	return ModeUpdateResult{Before: before, After: after}, after | special
}

func contentMode(mode os.FileMode) os.FileMode { return mode & (os.ModePerm | os.ModeSticky) }

func (r ReplaceRequest) resolvedMode(target Target) (os.FileMode, error) {
	if !r.PreserveMode {
		return r.Mode, nil
	}
	info, err := target.Lstat()
	if os.IsNotExist(err) {
		return r.Mode, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return r.Mode, nil
	}
	return info.Mode(), nil
}

// defaultDirMode suits tree-visible directories; private state passes 0o700.
const defaultDirMode os.FileMode = 0o755

func (r ReplaceRequest) dirMode() os.FileMode {
	if r.DirMode == 0 {
		return defaultDirMode
	}
	return r.DirMode.Perm()
}

func (r ReplaceRequest) precondition(target Target, staged Result) error {
	if r.BeforeCommit == nil {
		return nil
	}
	return r.BeforeCommit(target, staged)
}

// targetLocks serialize guarded effects on one destination.
var (
	targetLocksMu sync.Mutex
	targetLocks   = map[string]*targetLock{}
)

type targetLock struct {
	mu   sync.Mutex
	refs int
}

func targetLockKey(loc Location) string {
	return filepath.Join(
		filepath.Clean(loc.Root),
		filepath.Clean(loc.Rel),
	)
}

func lockTarget(loc Location) func() {
	key := targetLockKey(loc)
	targetLocksMu.Lock()
	l := targetLocks[key]
	if l == nil {
		l = &targetLock{}
		targetLocks[key] = l
	}
	l.refs++
	targetLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		targetLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(targetLocks, key)
		}
		targetLocksMu.Unlock()
	}
}

// Replace atomically commits a stream through one held parent.
func Replace(req ReplaceRequest) (Result, error) {
	return replace(req, nil)
}

// CreateExclusive publishes without replacing an existing entry.
func CreateExclusive(req ReplaceRequest) (Result, error) {
	req.NoReplace = true
	return replace(req, nil)
}

// StagingTarget gives the intended basename, or empty for an unrelated file.
func StagingTarget(name string) string {
	if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".tmp") {
		return ""
	}
	trimmed := strings.TrimSuffix(name[1:], ".tmp")
	dot := strings.LastIndexByte(trimmed, '.')
	if dot <= 0 {
		return ""
	}
	nonce := trimmed[dot+1:]
	if len(nonce) != 24 {
		return ""
	}
	for i := range len(nonce) {
		c := nonce[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return trimmed[:dot]
}

// PathLocation scopes an effect to a file's immediate parent.
func PathLocation(abs string) Location {
	return Location{Root: filepath.Dir(abs), Rel: filepath.Base(abs)}
}

// stage names one step of Replace. Tests inject faults between stages.
type stage string

const (
	stageCreated    stage = "created"
	stageWritten    stage = "written"
	stageModeSet    stage = "mode-set"
	stageFileSynced stage = "file-synced"
	stageFileClosed stage = "file-closed"
	stageValidated  stage = "validated"
	stageCopied     stage = "copied"
	stageRenamed    stage = "renamed"
	stageDirSynced  stage = "directory-synced"
	stageVerified   stage = "verified"
)

func injectAt(inject func(stage) error, at stage) error {
	if inject == nil {
		return nil
	}
	if err := inject(at); err != nil {
		return fmt.Errorf("injected failure after %s: %w", at, err)
	}
	return nil
}

func cleanLocation(loc Location) (Location, error) {
	root := loc.Root
	if root == "" || !filepath.IsAbs(root) {
		return Location{}, fmt.Errorf("%w: root must be absolute", ErrInvalidPath)
	}
	rel := filepath.Clean(loc.Rel)
	if rel == "" || rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return Location{}, fmt.Errorf("%w: %q", ErrInvalidPath, loc.Rel)
	}
	return Location{Root: filepath.Clean(root), Rel: rel}, nil
}

func cleanReadLocation(loc Location) (Location, error) {
	if loc.Rel == "" {
		return Location{}, fmt.Errorf("%w: %q", ErrInvalidPath, loc.Rel)
	}
	if loc.Rel == "." {
		root := loc.Root
		if root == "" || !filepath.IsAbs(root) {
			return Location{}, fmt.Errorf("%w: root must be absolute", ErrInvalidPath)
		}
		return Location{Root: filepath.Clean(root), Rel: "."}, nil
	}
	return cleanLocation(loc)
}
