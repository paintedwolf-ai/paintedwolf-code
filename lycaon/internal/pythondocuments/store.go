package pythondocuments

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// ErrRevisionConflict indicates that a canonical workspace target's revision
// changed between its earliest pinned base and settlement publication.
var ErrRevisionConflict = errors.New(policycode.CommandRevisionConflict.String())

// RevisionConflictError wraps ErrRevisionConflict with structured conflict
// details for host settlement and receipts.
type RevisionConflictError struct {
	Conflict pythonruntime.RevisionConflict
}

func (e *RevisionConflictError) Error() string {
	return fmt.Sprintf("%s: target %s/%s expected %q, actual %q",
		policycode.CommandRevisionConflict,
		e.Conflict.Target.RootID,
		e.Conflict.Target.RelPath,
		e.Conflict.ExpectedRevision,
		e.Conflict.ActualRevision,
	)
}

func (e *RevisionConflictError) Unwrap() error {
	return ErrRevisionConflict
}

// UnsavedEditError reports an edit that the open document holds and the file on
// disk does not. The edit stands and must not be repeated.
type UnsavedEditError struct {
	// ChangedOutside reports that the file changed outside the editor, so the
	// document waits for a person to merge both. Otherwise saving failed.
	ChangedOutside bool
	Err            error
}

func (e *UnsavedEditError) Error() string { return e.Err.Error() }
func (e *UnsavedEditError) Unwrap() error { return e.Err }

// DocumentRevision is the state in which a program found a workspace entry: a
// version of an open document, the bytes of a file on disk, or no file.
type DocumentRevision struct {
	RootID     string `json:"root_id,omitempty"`
	Branch     string `json:"branch,omitempty"`
	DocumentID string `json:"document_id,omitempty"`
	// Version is the document's revision, or 0 when the state came from disk.
	Version         int64  `json:"version,omitempty"`
	DiskSHA256      string `json:"disk_sha256,omitempty"`
	BackingIdentity string `json:"backing_identity,omitempty"`
	ModTimeUnixNano int64  `json:"mod_time_unix_nano,omitempty"`
	HasModTime      bool   `json:"has_mod_time,omitempty"`
	Absent          bool   `json:"absent,omitempty"`
	UnsavedDraft    bool   `json:"unsaved_draft,omitempty"`
}

// DocumentVersion is the version of an open document that a change is based on.
// Only a recorded state yields one, so a change to a document cannot be based on
// a version that its program never found.
type DocumentVersion struct {
	id, diskSHA256 string
	revision       int64
	absent         bool
}

// ID names the document.
func (v DocumentVersion) ID() string { return v.id }

// Revision is the document's revision.
func (v DocumentVersion) Revision() int64 { return v.revision }

// DiskSHA256 is the file that the version sits on.
func (v DocumentVersion) DiskSHA256() string { return v.diskSHA256 }

// Absent reports that the version has no file.
func (v DocumentVersion) Absent() bool { return v.absent }

// Document returns the document version of r. It is false for a state that came
// from disk.
func (r DocumentRevision) Document() (DocumentVersion, bool) {
	return DocumentVersion{id: r.DocumentID, revision: r.Version, diskSHA256: r.DiskSHA256, absent: r.Absent}, r.DocumentID != "" && r.Version > 0
}

func absentDocumentRevision(target pythonruntime.CanonicalTarget) DocumentRevision {
	return DocumentRevision{
		RootID:     target.RootID,
		Branch:     target.Branch,
		DocumentID: target.DocumentID,
		Absent:     true,
	}
}

// Identity returns a canonical string identifying this revision state.
// Including both Version and DiskSHA256 ensures that a revision
// change is detected even if bytes later return to an earlier content hash.
func (r DocumentRevision) Identity() string {
	if r.Absent {
		if r.Version > 0 {
			return fmt.Sprintf("absent@%d", r.Version)
		}
		return "absent"
	}
	parts := make([]string, 0, 3)
	if r.DocumentID != "" {
		parts = append(parts, "doc="+r.DocumentID)
	}
	if r.Version > 0 {
		parts = append(parts, fmt.Sprintf("rev=%d", r.Version))
	}
	if r.DiskSHA256 != "" {
		parts = append(parts, "sha256="+r.DiskSHA256)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "|")
}

// HasIdentity reports whether r carries sufficient authoritative revision
// identity to advance a pin after commit.
func (r DocumentRevision) HasIdentity() bool {
	if r.Absent {
		return true
	}
	return r.Version > 0 || r.DiskSHA256 != "" || r.BackingIdentity != ""
}

// Matches reports whether r and other represent the same host revision.
func (r DocumentRevision) Matches(other DocumentRevision) bool {
	if r.Absent != other.Absent {
		return false
	}
	if r.UnsavedDraft != other.UnsavedDraft {
		return false
	}
	if r.Absent {
		return r.Version == 0 || other.Version == 0 || r.Version == other.Version
	}
	if r.DocumentID != "" && other.DocumentID != "" && r.DocumentID != other.DocumentID {
		return false
	}
	if r.Version != 0 && other.Version != 0 && r.Version != other.Version {
		return false
	}
	if r.DiskSHA256 != "" && other.DiskSHA256 != "" && r.DiskSHA256 != other.DiskSHA256 {
		return false
	}
	if (r.Version == 0 || other.Version == 0) && (r.DiskSHA256 == "" || other.DiskSHA256 == "") {
		if r.BackingIdentity != "" && other.BackingIdentity != "" && r.BackingIdentity != other.BackingIdentity {
			return false
		}
		if r.HasModTime && other.HasModTime && r.ModTimeUnixNano != other.ModTimeUnixNano {
			return false
		}
	}
	return true
}

// RootSpec describes an attached workspace root and its worker branch/view.
type RootSpec struct {
	ID          string
	Label       string
	Branch      string
	GuestPath   string
	PhysicalDir string
	Folding     layeredfs.NameFolding
	Default     bool
	ReadOnly    bool
	// Materialize puts a file the host creates on demand in place before the
	// guest reads it. It returns nil for every other path.
	Materialize func(ctx context.Context, relPath string) error
}

// hostPath is where relPath lies on the host, as guests spell it.
func (r RootSpec) hostPath(relPath string) string {
	return filepath.Join(filepath.FromSlash(r.GuestPath), filepath.FromSlash(relPath))
}

// ReadRules answers for one program which files on the host a person's rules
// keep from it. Paths are absolute host paths.
type ReadRules interface {
	// Hides reports, and records, an entry that a listing leaves out.
	Hides(path string) bool
	// ReviewRead answers before the program gets the content of the file at
	// reached, which it opened as named. It can wait for a person.
	ReviewRead(ctx context.Context, named, reached string) error
}

// DocumentSnapshot is the host-captured representation of a workspace entry,
// including unsaved editor bytes when present.
type DocumentSnapshot struct {
	Target     pythonruntime.CanonicalTarget
	HostPath   string // where the content is on the host, when it is a file there
	Revision   DocumentRevision
	Size       int64
	Text       *Text // only of a file, from ReadDocument; its reader closes it
	Mode       fs.FileMode
	AccessTime time.Time
	ModTime    time.Time
	IsDir      bool
	IsSymlink  bool
	LinkTarget string
	Dev        uint64
	Inode      uint64
}

// PublishWriteRequest publishes a created or updated file through the host
// write door against its canonical earliest-base revision.
type PublishWriteRequest struct {
	// Unrecoverable accepts that what is replaced or removed cannot be restored.
	Unrecoverable       bool
	OperationID         string
	Target              pythonruntime.CanonicalTarget
	BaseRevision        DocumentRevision
	Bytes               []byte
	Mode                fs.FileMode
	Create              bool
	OriginExternal      bool
	OriginURLs          []string
	HasOriginURLs       bool
	PreservedOriginPath string
}

// PublishDeleteRequest removes an existing file or directory through the host
// write door against its canonical earliest-base revision.
type PublishDeleteRequest struct {
	// Unrecoverable accepts that what is replaced or removed cannot be restored.
	Unrecoverable bool
	OperationID   string
	Target        pythonruntime.CanonicalTarget
	BaseRevision  DocumentRevision
	IsDir         bool
}

// PublishMoveRequest moves an existing workspace entry to a destination path,
// optionally carrying modified bytes if the entry was edited in the overlay.
type PublishMoveRequest struct {
	// Unrecoverable accepts that what is replaced or removed cannot be restored.
	Unrecoverable       bool
	OperationID         string
	Source              pythonruntime.CanonicalTarget
	SourceBaseRevision  DocumentRevision
	Target              pythonruntime.CanonicalTarget
	TargetBaseRevision  DocumentRevision
	HasModifiedBytes    bool
	Bytes               []byte
	Mode                fs.FileMode
	OriginExternal      bool
	OriginURLs          []string
	HasOriginURLs       bool
	PreservedOriginPath string
}

// PublishMkdirRequest creates a directory through the host write door.
type PublishMkdirRequest struct {
	OperationID  string
	Target       pythonruntime.CanonicalTarget
	BaseRevision DocumentRevision
	Mode         fs.FileMode
}

// PublishSetTimesRequest applies surviving explicit access/modification times
// through the reviewed metadata door against the target's pinned revision.
type PublishSetTimesRequest struct {
	OperationID  string
	Target       pythonruntime.CanonicalTarget
	BaseRevision DocumentRevision
	Access       *time.Time
	Modify       *time.Time
	IsDir        bool
}

// PublishResult reports the authoritative outcome of a host publication call.
type PublishResult struct {
	CommittedRevision DocumentRevision
	BytesWritten      int64
	Conflict          *pythonruntime.RevisionConflict
}

// DocumentStore is the host port bridging pythondocuments to Painted Wolf's
// editor/saved document capture, multi-root/worker views, and write-door
// publication.
type DocumentStore interface {
	// SetOperationLedger sets where each publication is recorded, so that a
	// repeated one has one effect.
	SetOperationLedger(ledger OperationLedger)
	ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno)
	StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno)
	ListDir(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno)
	// UnreadRevision returns the state that a change to an entry is based on when
	// it drops text the program never read: found, or an earlier one if anybody
	// else wrote in the open document since the program started.
	UnreadRevision(ctx context.Context, found DocumentRevision) (DocumentRevision, error)
	PublishWrite(ctx context.Context, req PublishWriteRequest) (PublishResult, error)
	PublishDelete(ctx context.Context, req PublishDeleteRequest) (PublishResult, error)
	PublishMove(ctx context.Context, req PublishMoveRequest) (PublishResult, error)
	PublishMkdir(ctx context.Context, req PublishMkdirRequest) (PublishResult, error)
	PublishSetTimes(ctx context.Context, req PublishSetTimesRequest) (PublishResult, error)
}

// SHA256Hex returns the lowercase hex SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// MemoryPublishCall records a host publication attempt on MemoryDocumentStore.
type MemoryPublishCall struct {
	Operation string
	Target    pythonruntime.CanonicalTarget
	Source    *pythonruntime.CanonicalTarget
	Bytes     []byte
	Conflict  bool
}

type memoryEntry struct {
	docID      string
	revSeq     int64
	savedBytes []byte
	hasDraft   bool
	draftBytes []byte
	mode       fs.FileMode
	modTime    time.Time
	isDir      bool
	isSymlink  bool
	linkTarget string
	inode      uint64
}

// MemoryDocumentStore is a thread-safe in-memory DocumentStore modeling saved
// disk bytes, unsaved editor drafts, monotonic document revisions, symlinks,
// multi-root views, and deterministic revision-conflict checking.
type MemoryDocumentStore struct {
	mu            sync.Mutex
	entries       map[CanonicalKey]*memoryEntry
	tombstoneRev  map[CanonicalKey]int64
	ops           OperationLedger
	nextRev       int64
	nextDocID     uint64
	nextInode     uint64
	now           func() time.Time
	publishLog    []MemoryPublishCall
	BeforePublish func(op string, target pythonruntime.CanonicalTarget)
}

// SetOperationLedger attaches the ledger that records each publication.
func (s *MemoryDocumentStore) SetOperationLedger(ledger OperationLedger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = ledger
}

func (s *MemoryDocumentStore) run(ctx context.Context, want OperationRecord, apply func() (PublishResult, error)) (PublishResult, error) {
	s.mu.Lock()
	ops := s.ops
	s.mu.Unlock()
	return RunOperation(ctx, ops, want, nil, func(func()) (PublishResult, error) { return apply() })
}

// NewMemoryDocumentStore creates an empty MemoryDocumentStore.
func NewMemoryDocumentStore() *MemoryDocumentStore {
	return &MemoryDocumentStore{
		entries:      make(map[CanonicalKey]*memoryEntry),
		tombstoneRev: make(map[CanonicalKey]int64),
		nextInode:    1000,
		now:          time.Now,
	}
}

func (s *MemoryDocumentStore) allocRev() int64 {
	s.nextRev++
	return s.nextRev
}

func (s *MemoryDocumentStore) allocDocID() string {
	s.nextDocID++
	return fmt.Sprintf("doc-%d", s.nextDocID)
}

func (s *MemoryDocumentStore) allocInode() uint64 {
	s.nextInode++
	return s.nextInode
}

func (s *MemoryDocumentStore) ensureParentDirsLocked(rootID, branch, rel string) {
	dir := path.Dir(cleanRelPath(rel))
	if dir == "." || dir == "" {
		return
	}
	parts := strings.Split(dir, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		k := CanonicalKey{
			Namespace: pythonruntime.NamespaceWorkspace,
			RootID:    rootID,
			Branch:    branch,
			RelPath:   cur,
		}
		if _, exists := s.entries[k]; !exists {
			s.entries[k] = &memoryEntry{
				docID:   s.allocDocID(),
				revSeq:  s.allocRev(),
				mode:    fs.ModeDir | 0o755,
				modTime: s.now().UTC(),
				isDir:   true,
				inode:   s.allocInode(),
			}
		}
	}
}

// SetSaved writes or updates a saved file on disk (preserving exact bytes,
// including BOM, CRLF, or binary data) and returns its authoritative revision.
func (s *MemoryDocumentStore) SetSaved(rootID, branch, rel string, data []byte, mode fs.FileMode) DocumentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel = cleanRelPath(rel)
	s.ensureParentDirsLocked(rootID, branch, rel)
	if mode == 0 {
		mode = 0o644
	}
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: rel}
	e, exists := s.entries[k]
	if !exists || e.isDir || e.isSymlink {
		e = &memoryEntry{
			docID: s.allocDocID(),
			inode: s.allocInode(),
		}
		s.entries[k] = e
	}
	delete(s.tombstoneRev, k)
	e.savedBytes = append([]byte(nil), data...)
	e.hasDraft = false
	e.draftBytes = nil
	e.mode = mode
	e.modTime = s.now().UTC()
	e.revSeq = s.allocRev()
	return s.revisionLocked(k, e)
}

// SetUnsavedDraft sets an unsaved editor draft over an existing (or new)
// document without modifying the underlying saved disk bytes.
func (s *MemoryDocumentStore) SetUnsavedDraft(rootID, branch, rel string, draft []byte) DocumentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel = cleanRelPath(rel)
	s.ensureParentDirsLocked(rootID, branch, rel)
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: rel}
	e, exists := s.entries[k]
	if !exists || e.isDir || e.isSymlink {
		e = &memoryEntry{
			docID: s.allocDocID(),
			mode:  0o644,
			inode: s.allocInode(),
		}
		s.entries[k] = e
	}
	delete(s.tombstoneRev, k)
	e.hasDraft = true
	e.draftBytes = append([]byte(nil), draft...)
	e.modTime = s.now().UTC()
	e.revSeq = s.allocRev()
	return s.revisionLocked(k, e)
}

// SimulateHumanEdit updates the live editor draft and advances the document
// revision, modeling a concurrent human edit during program execution.
func (s *MemoryDocumentStore) SimulateHumanEdit(rootID, branch, rel string, newBytes []byte) DocumentRevision {
	return s.SetUnsavedDraft(rootID, branch, rel, newBytes)
}

// ReplaceWithNewObject deletes and recreates a path with a fresh DocumentID
// and Inode, modeling replacement of a name by a new object.
func (s *MemoryDocumentStore) ReplaceWithNewObject(rootID, branch, rel string, data []byte) DocumentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel = cleanRelPath(rel)
	s.ensureParentDirsLocked(rootID, branch, rel)
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: rel}
	e := &memoryEntry{
		docID:      s.allocDocID(),
		revSeq:     s.allocRev(),
		savedBytes: append([]byte(nil), data...),
		mode:       0o644,
		modTime:    s.now().UTC(),
		inode:      s.allocInode(),
	}
	s.entries[k] = e
	delete(s.tombstoneRev, k)
	return s.revisionLocked(k, e)
}

// SetDir creates a directory entry in the store.
func (s *MemoryDocumentStore) SetDir(rootID, branch, rel string, mode fs.FileMode) DocumentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel = cleanRelPath(rel)
	s.ensureParentDirsLocked(rootID, branch, rel)
	if mode == 0 {
		mode = fs.ModeDir | 0o755
	}
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: rel}
	e := &memoryEntry{
		docID:   s.allocDocID(),
		revSeq:  s.allocRev(),
		mode:    mode | fs.ModeDir,
		modTime: s.now().UTC(),
		isDir:   true,
		inode:   s.allocInode(),
	}
	s.entries[k] = e
	delete(s.tombstoneRev, k)
	return s.revisionLocked(k, e)
}

// SetSymlink creates a symlink entry in the store.
func (s *MemoryDocumentStore) SetSymlink(rootID, branch, rel, linkTarget string) DocumentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel = cleanRelPath(rel)
	s.ensureParentDirsLocked(rootID, branch, rel)
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: rel}
	e := &memoryEntry{
		docID:      s.allocDocID(),
		revSeq:     s.allocRev(),
		mode:       fs.ModeSymlink | 0o777,
		modTime:    s.now().UTC(),
		isSymlink:  true,
		linkTarget: linkTarget,
		inode:      s.allocInode(),
	}
	s.entries[k] = e
	delete(s.tombstoneRev, k)
	return s.revisionLocked(k, e)
}

// SavedBytes returns the saved disk bytes for a path.
func (s *MemoryDocumentStore) SavedBytes(rootID, branch, rel string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: cleanRelPath(rel)}
	e, ok := s.entries[k]
	if !ok || e.isDir || e.isSymlink {
		return nil, false
	}
	return append([]byte(nil), e.savedBytes...), true
}

// EffectiveBytes returns the editor draft if present, else saved disk bytes.
func (s *MemoryDocumentStore) EffectiveBytes(rootID, branch, rel string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: cleanRelPath(rel)}
	e, ok := s.entries[k]
	if !ok || e.isDir || e.isSymlink {
		return nil, false
	}
	if e.hasDraft {
		return append([]byte(nil), e.draftBytes...), true
	}
	return append([]byte(nil), e.savedBytes...), true
}

// CurrentRevision returns the current DocumentRevision (or absent revision) for a path.
func (s *MemoryDocumentStore) CurrentRevision(rootID, branch, rel string) DocumentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := CanonicalKey{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: cleanRelPath(rel)}
	return s.currentRevisionLocked(k)
}

// PublishLog returns a copy of all host publication calls recorded by this store.
func (s *MemoryDocumentStore) PublishLog() []MemoryPublishCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MemoryPublishCall, len(s.publishLog))
	copy(out, s.publishLog)
	return out
}

func (s *MemoryDocumentStore) currentRevisionLocked(k CanonicalKey) DocumentRevision {
	e, ok := s.entries[k]
	if !ok {
		return DocumentRevision{
			RootID:  k.RootID,
			Branch:  k.Branch,
			Version: s.tombstoneRev[k],
			Absent:  true,
		}
	}
	return s.revisionLocked(k, e)
}

func (s *MemoryDocumentStore) revisionLocked(k CanonicalKey, e *memoryEntry) DocumentRevision {
	var data []byte
	if e.hasDraft {
		data = e.draftBytes
	} else {
		data = e.savedBytes
	}
	sha := ""
	if !e.isDir {
		if e.isSymlink {
			sha = SHA256Hex([]byte(e.linkTarget))
		} else {
			sha = SHA256Hex(data)
		}
	}
	return DocumentRevision{
		RootID:       k.RootID,
		Branch:       k.Branch,
		DocumentID:   e.docID,
		Version:      e.revSeq,
		DiskSHA256:   sha,
		UnsavedDraft: e.hasDraft,
	}
}

// UnreadRevision returns found: a memory store keeps no history.
func (s *MemoryDocumentStore) UnreadRevision(_ context.Context, found DocumentRevision) (DocumentRevision, error) {
	return found, nil
}

func (s *MemoryDocumentStore) ReadDocument(_ context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if cleanRelPath(target.RelPath) == "" {
		return DocumentSnapshot{
			Target:  target,
			Mode:    fs.ModeDir | 0o755,
			ModTime: s.now().UTC(),
			IsDir:   true,
			Inode:   1,
			Revision: DocumentRevision{
				RootID:     target.RootID,
				Branch:     target.Branch,
				DocumentID: target.DocumentID,
			},
		}, pythonruntime.ErrnoSuccess
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := CanonicalKeyOf(target)
	e, ok := s.entries[k]
	if !ok {
		return DocumentSnapshot{
			Target:   target,
			Revision: s.currentRevisionLocked(k),
		}, pythonruntime.ErrnoENOENT
	}
	rev := s.revisionLocked(k, e)
	resolvedTarget := target
	resolvedTarget.DocumentID = e.docID
	var payload []byte
	if !e.isDir && !e.isSymlink {
		if e.hasDraft {
			payload = append([]byte(nil), e.draftBytes...)
		} else {
			payload = append([]byte(nil), e.savedBytes...)
		}
	}
	return DocumentSnapshot{
		Target:     resolvedTarget,
		Revision:   rev,
		Size:       int64(len(payload)),
		Text:       memoryText(payload),
		Mode:       e.mode,
		ModTime:    e.modTime,
		IsDir:      e.isDir,
		IsSymlink:  e.isSymlink,
		LinkTarget: e.linkTarget,
		Inode:      e.inode,
	}, pythonruntime.ErrnoSuccess
}

func (s *MemoryDocumentStore) StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if cleanRelPath(target.RelPath) == "" {
		return DocumentSnapshot{
			Target:  target,
			Mode:    fs.ModeDir | 0o755,
			ModTime: s.now().UTC(),
			IsDir:   true,
			Inode:   1,
		}, pythonruntime.ErrnoSuccess
	}
	return s.ReadDocument(ctx, target)
}

func (s *MemoryDocumentStore) ListDir(_ context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dirRel := cleanRelPath(target.RelPath)
	if dirRel != "" {
		k := CanonicalKeyOf(target)
		e, ok := s.entries[k]
		if !ok {
			return nil, pythonruntime.ErrnoENOENT
		}
		if !e.isDir {
			return nil, pythonruntime.ErrnoENOTDIR
		}
	}
	seen := make(map[string]pythonruntime.DirEntry)
	for k, e := range s.entries {
		if k.Namespace != target.Namespace || k.RootID != target.RootID || k.Branch != target.Branch {
			continue
		}
		if k.RelPath == "" || k.RelPath == dirRel {
			continue
		}
		parent := path.Dir(k.RelPath)
		if parent == "." {
			parent = ""
		}
		if parent != dirRel {
			continue
		}
		name := path.Base(k.RelPath)
		seen[name] = pythonruntime.DirEntry{
			Name:      name,
			IsDir:     e.isDir,
			IsSymlink: e.isSymlink,
			Mode:      e.mode,
		}
	}
	out := make([]pythonruntime.DirEntry, 0, len(seen))
	for _, entry := range seen {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, pythonruntime.ErrnoSuccess
}

func (s *MemoryDocumentStore) invokeBeforePublish(op string, target pythonruntime.CanonicalTarget) {
	s.mu.Lock()
	hook := s.BeforePublish
	s.mu.Unlock()
	if hook != nil {
		hook(op, target)
	}
}

func (s *MemoryDocumentStore) PublishWrite(ctx context.Context, req PublishWriteRequest) (PublishResult, error) {
	return s.run(ctx, req.Operation(), func() (PublishResult, error) { return s.write(req) })
}

func (s *MemoryDocumentStore) write(req PublishWriteRequest) (PublishResult, error) {
	op := pythonruntime.WorkspaceWrite
	if req.Create {
		op = pythonruntime.WorkspaceCreate
	}
	s.invokeBeforePublish(op, req.Target)

	s.mu.Lock()
	defer s.mu.Unlock()

	k := CanonicalKeyOf(req.Target)
	cur := s.currentRevisionLocked(k)
	if !req.BaseRevision.Matches(cur) {
		conflict := &pythonruntime.RevisionConflict{
			Target:           req.Target,
			ExpectedRevision: req.BaseRevision.Identity(),
			ActualRevision:   cur.Identity(),
		}
		s.publishLog = append(s.publishLog, MemoryPublishCall{
			Operation: op,
			Target:    req.Target,
			Bytes:     append([]byte(nil), req.Bytes...),
			Conflict:  true,
		})
		return PublishResult{Conflict: conflict}, &RevisionConflictError{Conflict: *conflict}
	}

	s.ensureParentDirsLocked(k.RootID, k.Branch, k.RelPath)
	e, exists := s.entries[k]
	if !exists || e.isDir || e.isSymlink {
		mode := req.Mode
		if mode == 0 {
			mode = 0o644
		}
		e = &memoryEntry{
			docID: s.allocDocID(),
			mode:  mode,
			inode: s.allocInode(),
		}
		s.entries[k] = e
	}
	delete(s.tombstoneRev, k)
	e.savedBytes = append([]byte(nil), req.Bytes...)
	e.hasDraft = false
	e.draftBytes = nil
	if req.Mode != 0 {
		e.mode = req.Mode
	}
	e.modTime = s.now().UTC()
	e.revSeq = s.allocRev()
	committed := s.revisionLocked(k, e)
	s.publishLog = append(s.publishLog, MemoryPublishCall{
		Operation: op,
		Target:    req.Target,
		Bytes:     append([]byte(nil), req.Bytes...),
	})
	res := PublishResult{
		CommittedRevision: committed,
		BytesWritten:      int64(len(req.Bytes)),
	}
	return res, nil
}

func (s *MemoryDocumentStore) PublishDelete(ctx context.Context, req PublishDeleteRequest) (PublishResult, error) {
	return s.run(ctx, req.Operation(), func() (PublishResult, error) { return s.delete(req) })
}

func (s *MemoryDocumentStore) delete(req PublishDeleteRequest) (PublishResult, error) {
	s.invokeBeforePublish(pythonruntime.WorkspaceDelete, req.Target)

	s.mu.Lock()
	defer s.mu.Unlock()

	k := CanonicalKeyOf(req.Target)
	cur := s.currentRevisionLocked(k)
	if !req.BaseRevision.Matches(cur) {
		conflict := &pythonruntime.RevisionConflict{
			Target:           req.Target,
			ExpectedRevision: req.BaseRevision.Identity(),
			ActualRevision:   cur.Identity(),
		}
		s.publishLog = append(s.publishLog, MemoryPublishCall{
			Operation: pythonruntime.WorkspaceDelete,
			Target:    req.Target,
			Conflict:  true,
		})
		return PublishResult{Conflict: conflict}, &RevisionConflictError{Conflict: *conflict}
	}

	delete(s.entries, k)
	revToken := s.allocRev()
	s.tombstoneRev[k] = revToken
	s.publishLog = append(s.publishLog, MemoryPublishCall{
		Operation: pythonruntime.WorkspaceDelete,
		Target:    req.Target,
	})
	res := PublishResult{
		CommittedRevision: DocumentRevision{
			RootID:  k.RootID,
			Branch:  k.Branch,
			Version: revToken,
			Absent:  true,
		},
	}
	return res, nil
}

func (s *MemoryDocumentStore) PublishMove(ctx context.Context, req PublishMoveRequest) (PublishResult, error) {
	return s.run(ctx, req.Operation(), func() (PublishResult, error) { return s.move(req) })
}

func (s *MemoryDocumentStore) move(req PublishMoveRequest) (PublishResult, error) {
	s.invokeBeforePublish(pythonruntime.WorkspaceMove, req.Target)

	s.mu.Lock()
	defer s.mu.Unlock()

	srcKey := CanonicalKeyOf(req.Source)
	dstKey := CanonicalKeyOf(req.Target)

	curSrc := s.currentRevisionLocked(srcKey)
	if !req.SourceBaseRevision.Matches(curSrc) {
		conflict := &pythonruntime.RevisionConflict{
			Target:           req.Source,
			ExpectedRevision: req.SourceBaseRevision.Identity(),
			ActualRevision:   curSrc.Identity(),
		}
		srcCopy := req.Source
		s.publishLog = append(s.publishLog, MemoryPublishCall{
			Operation: pythonruntime.WorkspaceMove,
			Target:    req.Target,
			Source:    &srcCopy,
			Conflict:  true,
		})
		return PublishResult{Conflict: conflict}, &RevisionConflictError{Conflict: *conflict}
	}

	curDst := s.currentRevisionLocked(dstKey)
	if !req.TargetBaseRevision.Matches(curDst) {
		conflict := &pythonruntime.RevisionConflict{
			Target:           req.Target,
			ExpectedRevision: req.TargetBaseRevision.Identity(),
			ActualRevision:   curDst.Identity(),
		}
		srcCopy := req.Source
		s.publishLog = append(s.publishLog, MemoryPublishCall{
			Operation: pythonruntime.WorkspaceMove,
			Target:    req.Target,
			Source:    &srcCopy,
			Conflict:  true,
		})
		return PublishResult{Conflict: conflict}, &RevisionConflictError{Conflict: *conflict}
	}

	srcEntry, ok := s.entries[srcKey]
	if !ok {
		return PublishResult{}, fmt.Errorf("move source %s does not exist", req.Source.RelPath)
	}
	delete(s.entries, srcKey)
	s.tombstoneRev[srcKey] = s.allocRev()

	s.ensureParentDirsLocked(dstKey.RootID, dstKey.Branch, dstKey.RelPath)
	moved := *srcEntry
	if req.HasModifiedBytes {
		moved.savedBytes = append([]byte(nil), req.Bytes...)
		moved.hasDraft = false
		moved.draftBytes = nil
	} else if moved.hasDraft {
		moved.savedBytes = append([]byte(nil), moved.draftBytes...)
		moved.hasDraft = false
		moved.draftBytes = nil
	}
	if req.Mode != 0 {
		moved.mode = req.Mode
	}
	moved.modTime = s.now().UTC()
	moved.revSeq = s.allocRev()
	s.entries[dstKey] = &moved
	delete(s.tombstoneRev, dstKey)

	committed := s.revisionLocked(dstKey, &moved)
	srcCopy := req.Source
	s.publishLog = append(s.publishLog, MemoryPublishCall{
		Operation: pythonruntime.WorkspaceMove,
		Target:    req.Target,
		Source:    &srcCopy,
		Bytes:     append([]byte(nil), moved.savedBytes...),
	})
	res := PublishResult{
		CommittedRevision: committed,
		BytesWritten:      int64(len(moved.savedBytes)),
	}
	return res, nil
}

func (s *MemoryDocumentStore) PublishMkdir(ctx context.Context, req PublishMkdirRequest) (PublishResult, error) {
	return s.run(ctx, req.Operation(), func() (PublishResult, error) { return s.mkdir(req) })
}

func (s *MemoryDocumentStore) mkdir(req PublishMkdirRequest) (PublishResult, error) {
	s.invokeBeforePublish(pythonruntime.WorkspaceMkdir, req.Target)

	s.mu.Lock()
	defer s.mu.Unlock()

	k := CanonicalKeyOf(req.Target)
	cur := s.currentRevisionLocked(k)
	if !req.BaseRevision.Matches(cur) {
		conflict := &pythonruntime.RevisionConflict{
			Target:           req.Target,
			ExpectedRevision: req.BaseRevision.Identity(),
			ActualRevision:   cur.Identity(),
		}
		s.publishLog = append(s.publishLog, MemoryPublishCall{
			Operation: pythonruntime.WorkspaceMkdir,
			Target:    req.Target,
			Conflict:  true,
		})
		return PublishResult{Conflict: conflict}, &RevisionConflictError{Conflict: *conflict}
	}

	s.ensureParentDirsLocked(k.RootID, k.Branch, k.RelPath)
	mode := req.Mode
	if mode == 0 {
		mode = 0o755
	}
	e := &memoryEntry{
		docID:   s.allocDocID(),
		revSeq:  s.allocRev(),
		mode:    mode | fs.ModeDir,
		modTime: s.now().UTC(),
		isDir:   true,
		inode:   s.allocInode(),
	}
	s.entries[k] = e
	delete(s.tombstoneRev, k)
	s.publishLog = append(s.publishLog, MemoryPublishCall{
		Operation: pythonruntime.WorkspaceMkdir,
		Target:    req.Target,
	})
	res := PublishResult{
		CommittedRevision: s.revisionLocked(k, e),
	}
	return res, nil
}

func (s *MemoryDocumentStore) PublishSetTimes(ctx context.Context, req PublishSetTimesRequest) (PublishResult, error) {
	return s.run(ctx, req.Operation(), func() (PublishResult, error) { return s.setTimes(req) })
}

func (s *MemoryDocumentStore) setTimes(req PublishSetTimesRequest) (PublishResult, error) {
	s.invokeBeforePublish("set_times", req.Target)

	s.mu.Lock()
	defer s.mu.Unlock()

	k := CanonicalKeyOf(req.Target)
	cur := s.currentRevisionLocked(k)
	if !req.BaseRevision.Matches(cur) {
		conflict := &pythonruntime.RevisionConflict{
			Target:           req.Target,
			ExpectedRevision: req.BaseRevision.Identity(),
			ActualRevision:   cur.Identity(),
		}
		s.publishLog = append(s.publishLog, MemoryPublishCall{
			Operation: "set_times",
			Target:    req.Target,
			Conflict:  true,
		})
		return PublishResult{Conflict: conflict}, &RevisionConflictError{Conflict: *conflict}
	}
	e, ok := s.entries[k]
	if !ok {
		return PublishResult{}, pythonruntime.ErrnoENOENT
	}
	if req.Modify != nil {
		e.modTime = req.Modify.UTC()
	}
	e.revSeq = s.allocRev()
	s.publishLog = append(s.publishLog, MemoryPublishCall{
		Operation: "set_times",
		Target:    req.Target,
	})
	return PublishResult{
		CommittedRevision: s.revisionLocked(k, e),
		BytesWritten:      0,
	}, nil
}
