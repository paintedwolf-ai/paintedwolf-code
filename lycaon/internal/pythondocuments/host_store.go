package pythondocuments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// ErrMutationDoorUnavailable is returned when HostDocumentStore is asked to
// publish a workspace mutation without an injected apply-and-record
// MutationDoor.
var ErrMutationDoorUnavailable = errors.New("host mutation door not configured")

// EditorDraft represents an open editor document's live state captured from
// Painted Wolf's editor subsystem.
type EditorDraft struct {
	DocumentID string
	Revision   int64
	Size       int64
	Bytes      []byte
	BaseSHA256 string
	Unsaved    bool
	Absent     bool
}

func (d EditorDraft) identity() string { return fmt.Sprintf("doc=%s|rev=%d", d.DocumentID, d.Revision) }

// EditorBridge reads and changes open documents. When StatDraft or CaptureDraft
// fails, the state is unknown: the file on disk may be older and is no substitute.
type EditorBridge interface {
	// StatDraft reports an unsaved editor document as CaptureDraft would, without
	// its bytes. It opens no document.
	StatDraft(ctx context.Context, rootID, branch, relPath string) (EditorDraft, bool, error)
	CaptureDraft(ctx context.Context, rootID, branch, relPath string) (EditorDraft, bool, error)
	// PublishDraft calls begin immediately before the edit reaches the document.
	// An error before begin leaves the document unchanged. An UnsavedEditError
	// comes with the revision that the document now has.
	PublishDraft(ctx context.Context, opID, rootID, branch, relPath string, base DocumentVersion, data []byte, begin func()) (DocumentRevision, bool, error)
	// UnreadVersion returns the last revision of a document, found at current,
	// before anybody but this program wrote in it since the program started.
	UnreadVersion(ctx context.Context, documentID string, current int64) (int64, error)
}

// MutationDoor is the only way HostDocumentStore changes files. Its methods run
// under RunOperation, with the records in the attached ledger.
type MutationDoor interface {
	SetOperationLedger(ledger OperationLedger)
	ApplyFile(ctx context.Context, req PublishWriteRequest) (PublishResult, error)
	RemovePath(ctx context.Context, req PublishDeleteRequest) (PublishResult, error)
	RenamePath(ctx context.Context, req PublishMoveRequest) (PublishResult, error)
	MkdirPath(ctx context.Context, req PublishMkdirRequest) (PublishResult, error)
	SetTimesPath(ctx context.Context, req PublishSetTimesRequest) (PublishResult, error)
	// WriteLanded reports whether the file already is what req makes it.
	WriteLanded(req PublishWriteRequest) (PublishResult, bool)
}

// HostRootConfig maps one logical RootID/Branch to a physical directory on the
// host filesystem.
type HostRootConfig struct {
	ID       string
	Branch   string
	Dir      string
	ReadOnly bool
	// AdmitPath checks live source authority before reading or publishing data.
	AdmitPath func(ctx context.Context, rel string, use PathUse, directory bool) error
	// AdmitListLink checks the link's own name before directory enumeration.
	AdmitListLink func(rel string) error
	// AdmitText checks a file before the program gets its text. A write that
	// reads nothing, and the host's own comparison of revisions, do not ask it.
	AdmitText func(rel string) error
}

// HostDocumentStore reads the workspace roots and the text of open documents. It
// writes through the editor for an open document and through door for a file.
type HostDocumentStore struct {
	mu     sync.RWMutex
	roots  map[hostRootKey]HostRootConfig
	editor EditorBridge
	door   MutationDoor
	ops    OperationLedger
}

// SetOperationLedger attaches the ledger that records each publication step.
func (s *HostDocumentStore) SetOperationLedger(ledger OperationLedger) {
	s.mu.Lock()
	s.ops = ledger
	s.mu.Unlock()
	if s.door != nil {
		s.door.SetOperationLedger(ledger)
	}
}

func (s *HostDocumentStore) operationLedger() OperationLedger {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ops
}

type hostRootKey struct {
	rootID string
	branch string
}

var _ DocumentStore = (*HostDocumentStore)(nil)

// NewHostDocumentStore returns a store over roots. editor and door may be nil: no
// document is open, or nothing can be written.
func NewHostDocumentStore(roots []HostRootConfig, editor EditorBridge, door MutationDoor) *HostDocumentStore {
	m := make(map[hostRootKey]HostRootConfig, len(roots))
	for _, r := range roots {
		r.Dir = filepath.Clean(r.Dir)
		m[hostRootKey{rootID: r.ID, branch: r.Branch}] = r
	}
	return &HostDocumentStore{
		roots:  m,
		editor: editor,
		door:   door,
	}
}

func (s *HostDocumentStore) rootFor(target pythonruntime.CanonicalTarget) (HostRootConfig, pythonruntime.Errno) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.roots[hostRootKey{rootID: target.RootID, branch: target.Branch}]
	if !ok {
		return HostRootConfig{}, pythonruntime.ErrnoENOENT
	}
	return r, pythonruntime.ErrnoSuccess
}

func (s *HostDocumentStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	return s.lookAt(ctx, target, true)
}

// AdmitText reports whether the program may have the text of target.
func (s *HostDocumentStore) AdmitText(target pythonruntime.CanonicalTarget) pythonruntime.Errno {
	root, errno := s.rootFor(target)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	if root.AdmitText != nil && root.AdmitText(cleanRelPath(target.RelPath)) != nil {
		return pythonruntime.ErrnoEACCES
	}
	return pythonruntime.ErrnoSuccess
}

// lookAt describes a document. Only with read does it open a file on disk, to
// return its text and identify it by content.
func (s *HostDocumentStore) lookAt(ctx context.Context, target pythonruntime.CanonicalTarget, read bool) (DocumentSnapshot, pythonruntime.Errno) {
	root, errno := s.rootFor(target)
	if errno != pythonruntime.ErrnoSuccess {
		return DocumentSnapshot{Target: target}, errno
	}
	rel := cleanRelPath(target.RelPath)
	abs := filepath.Join(root.Dir, filepath.FromSlash(rel))
	linfo, lstatErr := os.Lstat(abs)
	dir := lstatErr == nil && linfo.IsDir()
	if lstatErr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		// A link to a folder is one on the way to a file, like the folder.
		at, err := os.Stat(abs)
		dir = err == nil && at.IsDir()
	}
	if root.AdmitPath != nil && root.AdmitPath(ctx, rel, pathUseOf(ctx), dir) != nil {
		return DocumentSnapshot{Target: target}, pythonruntime.ErrnoEACCES
	}
	if lstatErr == nil {
		dev, ino, backingID, atime := statBackingMeta(linfo)
		if linfo.IsDir() {
			return DocumentSnapshot{
				Target:     target,
				Mode:       linfo.Mode(),
				AccessTime: atime,
				ModTime:    linfo.ModTime().UTC(),
				IsDir:      true,
				Dev:        dev,
				Inode:      ino,
				Revision: DocumentRevision{
					RootID:          target.RootID,
					Branch:          target.Branch,
					DocumentID:      target.DocumentID,
					BackingIdentity: backingID,
					ModTimeUnixNano: linfo.ModTime().UnixNano(),
					HasModTime:      true,
				},
			}, pythonruntime.ErrnoSuccess
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			linkTarget, lerr := os.Readlink(abs)
			if lerr != nil {
				return DocumentSnapshot{Target: target}, mapOSErrno(lerr)
			}
			return DocumentSnapshot{
				Target:     target,
				Mode:       linfo.Mode(),
				AccessTime: atime,
				ModTime:    linfo.ModTime().UTC(),
				IsSymlink:  true,
				LinkTarget: linkTarget,
				Dev:        dev,
				Inode:      ino,
				Revision: DocumentRevision{
					RootID:          target.RootID,
					Branch:          target.Branch,
					DocumentID:      target.DocumentID,
					DiskSHA256:      SHA256Hex([]byte(linkTarget)),
					BackingIdentity: backingID,
					ModTimeUnixNano: linfo.ModTime().UnixNano(),
					HasModTime:      true,
				},
			}, pythonruntime.ErrnoSuccess
		}
	}

	if s.editor != nil && rel != "" {
		var (
			draft EditorDraft
			ok    bool
			err   error
		)
		if !read {
			draft, ok, err = s.editor.StatDraft(ctx, target.RootID, target.Branch, rel)
		} else {
			draft, ok, err = s.editor.CaptureDraft(ctx, target.RootID, target.Branch, rel)
		}
		if err != nil {
			// Never silently fall back to saved disk bytes when editor capture
			// fails; doing so could select a stale or wrong revision.
			return DocumentSnapshot{Target: target}, mapOSErrno(err)
		}
		if ok {
			snap := snapshotFromEditorDraft(target, draft, linfo, lstatErr, read)
			snap.HostPath = abs
			return snap, pythonruntime.ErrnoSuccess
		}
	}

	if lstatErr != nil {
		if os.IsNotExist(lstatErr) {
			return DocumentSnapshot{
				Target:   target,
				Revision: absentDocumentRevision(target),
			}, pythonruntime.ErrnoENOENT
		}
		return DocumentSnapshot{Target: target}, mapOSErrno(lstatErr)
	}

	if !read {
		dev, ino, backingID, atime := statBackingMeta(linfo)
		return DocumentSnapshot{
			Target:     target,
			Size:       linfo.Size(),
			Mode:       linfo.Mode(),
			AccessTime: atime,
			ModTime:    linfo.ModTime().UTC(),
			Dev:        dev,
			Inode:      ino,
			Revision: DocumentRevision{
				RootID:          target.RootID,
				Branch:          target.Branch,
				DocumentID:      target.DocumentID,
				BackingIdentity: backingID,
				ModTimeUnixNano: linfo.ModTime().UnixNano(),
				HasModTime:      true,
			},
		}, pythonruntime.ErrnoSuccess
	}
	loc := fseffect.Location{Root: root.Dir, Rel: filepath.FromSlash(rel)}
	reopen := func() (*os.File, error) { return fseffect.OpenRead(loc) }
	f, err := reopen()
	if err != nil {
		return DocumentSnapshot{Target: target}, mapOSErrno(err)
	}
	txt, sha, finfo, err := readFileTextWithInfo(ctx, f, reopen)
	if err != nil {
		return DocumentSnapshot{Target: target}, mapOSErrno(err)
	}
	dev, ino, backingID, atime := statBackingMeta(finfo)
	return DocumentSnapshot{
		Target:     target,
		HostPath:   abs,
		Text:       txt,
		Size:       txt.Size(),
		Mode:       finfo.Mode(),
		AccessTime: atime,
		ModTime:    finfo.ModTime().UTC(),
		Dev:        dev,
		Inode:      ino,
		Revision: DocumentRevision{
			RootID:          target.RootID,
			Branch:          target.Branch,
			DocumentID:      target.DocumentID,
			DiskSHA256:      sha,
			BackingIdentity: backingID,
			ModTimeUnixNano: finfo.ModTime().UnixNano(),
			HasModTime:      true,
		},
	}, pythonruntime.ErrnoSuccess
}

func statBackingMeta(info os.FileInfo) (dev, ino uint64, backingID string, atime time.Time) {
	if d, i, hasID := fspath.StatDevIno(info); hasID {
		dev, ino = d, i
		backingID = strconv.FormatUint(d, 10) + ":" + strconv.FormatUint(i, 10)
	}
	if at, ok := fseffect.AccessTime(info); ok {
		atime = at.UTC()
	} else {
		atime = info.ModTime().UTC()
	}
	return dev, ino, backingID, atime
}

// PinnedRevision is the revision a snapshot of the draft carries. A conflict names the live
// document through it too, so both revisions compare part by part.
func (d EditorDraft) PinnedRevision(rootID, branch string) DocumentRevision {
	diskSHA := d.BaseSHA256
	if diskSHA == "" {
		diskSHA = SHA256Hex(d.Bytes)
	}
	return DocumentRevision{
		RootID:       rootID,
		Branch:       branch,
		DocumentID:   d.DocumentID,
		Version:      d.Revision,
		DiskSHA256:   diskSHA,
		UnsavedDraft: d.Unsaved,
		Absent:       d.Absent,
	}
}

func snapshotFromEditorDraft(target pythonruntime.CanonicalTarget, draft EditorDraft, linfo os.FileInfo, lstatErr error, read bool) DocumentSnapshot {
	diskSHA := draft.BaseSHA256
	if read && diskSHA == "" {
		diskSHA = SHA256Hex(draft.Bytes)
	}
	size := draft.Size
	if size == 0 {
		size = int64(len(draft.Bytes))
	}
	resolved := target
	resolved.DocumentID = draft.DocumentID
	rev := DocumentRevision{
		RootID:       target.RootID,
		Branch:       target.Branch,
		DocumentID:   draft.DocumentID,
		Version:      draft.Revision,
		DiskSHA256:   diskSHA,
		UnsavedDraft: draft.Unsaved,
		Absent:       draft.Absent,
	}
	var mode fs.FileMode = 0o644
	var dev, ino uint64
	var atime, mtime time.Time
	if lstatErr == nil {
		mode = linfo.Mode()
		mtime = linfo.ModTime().UTC()
		var backingID string
		dev, ino, backingID, atime = statBackingMeta(linfo)
		rev.BackingIdentity = backingID
		rev.ModTimeUnixNano = linfo.ModTime().UnixNano()
		rev.HasModTime = true
	}
	var text *Text
	if read {
		text = memoryText(bytes.Clone(draft.Bytes))
	}
	return DocumentSnapshot{
		Target:     resolved,
		Revision:   rev,
		Size:       size,
		Text:       text,
		Mode:       mode,
		AccessTime: atime,
		ModTime:    mtime,
		Dev:        dev,
		Inode:      ino,
	}
}

func (s *HostDocumentStore) StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	root, errno := s.rootFor(target)
	if errno != pythonruntime.ErrnoSuccess {
		return DocumentSnapshot{Target: target}, errno
	}
	rel := cleanRelPath(target.RelPath)
	if rel == "" {
		if root.AdmitPath != nil && root.AdmitPath(ctx, rel, pathUseOf(ctx), true) != nil {
			return DocumentSnapshot{Target: target}, pythonruntime.ErrnoEACCES
		}
		info, err := os.Stat(root.Dir)
		if err != nil {
			return DocumentSnapshot{Target: target}, mapOSErrno(err)
		}
		dev, ino, _ := fspath.StatDevIno(info)
		atime, okAt := fseffect.AccessTime(info)
		if !okAt {
			atime = info.ModTime().UTC()
		}
		return DocumentSnapshot{
			Target:     target,
			Mode:       info.Mode(),
			AccessTime: atime.UTC(),
			ModTime:    info.ModTime().UTC(),
			IsDir:      true,
			Dev:        dev,
			Inode:      ino,
		}, pythonruntime.ErrnoSuccess
	}
	return s.lookAt(ctx, target, false)
}

func (s *HostDocumentStore) ListDir(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	root, errno := s.rootFor(target)
	if errno != pythonruntime.ErrnoSuccess {
		return nil, errno
	}
	rel := cleanRelPath(target.RelPath)
	if root.AdmitPath != nil && root.AdmitPath(ctx, rel, pathUseOf(ctx), true) != nil {
		return nil, pythonruntime.ErrnoEACCES
	}
	readRoot, err := fseffect.OpenReadRoot(root.Dir)
	if err != nil {
		return nil, mapOSErrno(err)
	}
	defer func() { _ = readRoot.Close() }()
	dir, err := readRoot.Open(filepath.FromSlash(path.Join(".", rel)))
	if err != nil {
		return nil, mapOSErrno(err)
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, mapOSErrno(err)
	}
	out := make([]pythonruntime.DirEntry, 0, len(entries))
	for _, e := range entries {
		child := path.Join(rel, e.Name())
		if e.Type()&os.ModeSymlink != 0 && root.AdmitListLink != nil {
			if root.AdmitListLink(child) != nil {
				continue
			}
			if _, statErr := readRoot.Stat(filepath.FromSlash(child), true, nil); statErr != nil {
				if errors.Is(statErr, fs.ErrNotExist) ||
					errors.Is(statErr, fseffect.ErrSymlink) ||
					errors.Is(statErr, fs.ErrPermission) {
					continue
				}
				return nil, mapOSErrno(statErr)
			}
		}
		if root.AdmitPath != nil && root.AdmitPath(ctx, child, pathUseOf(ctx), e.IsDir()) != nil {
			continue
		}
		info, ierr := e.Info()
		var mode fs.FileMode
		if ierr == nil {
			mode = info.Mode()
		}
		out = append(out, pythonruntime.DirEntry{
			Name:      e.Name(),
			IsDir:     e.IsDir(),
			IsSymlink: mode&os.ModeSymlink != 0,
			Mode:      mode,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, pythonruntime.ErrnoSuccess
}

// UnreadRevision implements DocumentStore.
func (s *HostDocumentStore) UnreadRevision(ctx context.Context, found DocumentRevision) (DocumentRevision, error) {
	document, ok := found.Document()
	if !ok || s.editor == nil {
		return found, nil
	}
	version, err := s.editor.UnreadVersion(ctx, document.ID(), document.Revision())
	if err != nil {
		return DocumentRevision{}, err
	}
	found.Version = version
	return found, nil
}

func (s *HostDocumentStore) PublishWrite(ctx context.Context, req PublishWriteRequest) (PublishResult, error) {
	root, errno := s.rootFor(req.Target)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if root.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if root.AdmitPath != nil {
		if err := root.AdmitPath(ctx, req.Target.RelPath, PathWrite, false); err != nil {
			return PublishResult{}, err
		}
	}
	rel := cleanRelPath(req.Target.RelPath)
	want := req.Operation()
	if res, handled, err := s.resumePriorWrite(ctx, req, want, rel); handled {
		return res, err
	}
	if stagedDocID := req.BaseRevision.DocumentID; stagedDocID != "" {
		return s.publishPinnedEditorWrite(ctx, want, req, rel, stagedDocID)
	}
	if s.editor != nil {
		draft, open, capErr := s.editor.CaptureDraft(ctx, req.Target.RootID, req.Target.Branch, rel)
		if capErr != nil {
			return PublishResult{}, capErr
		}
		if open {
			// The program found a file or nothing here, so it has not seen this text.
			return s.rejectEditorUnavailable(ctx, want, req, draft.identity())
		}
	}
	return s.dispatchDiskWrite(ctx, req)
}

func (s *HostDocumentStore) resumePriorWrite(
	ctx context.Context,
	req PublishWriteRequest,
	want OperationRecord,
	rel string,
) (PublishResult, bool, error) {
	prior, answered, err := priorOperation(ctx, s.operationLedger(), want)
	if answered {
		return prior.Result, true, err
	}
	if prior.Status != OperationPending {
		return PublishResult{}, false, nil
	}
	unresolved := &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
	switch prior.Owner {
	case OperationOwnerDisk:
		if s.door != nil {
			if res, ok := s.door.WriteLanded(req); ok {
				prior.Status, prior.Result = OperationCommitted, res
				return res, true, s.operationLedger().SaveOperation(ctx, prior)
			}
		}
		return PublishResult{}, false, nil
	case OperationOwnerEditor:
		pinnedDocID := prior.DocumentID
		if s.editor == nil || req.BaseRevision.DocumentID != "" && pinnedDocID != "" && req.BaseRevision.DocumentID != pinnedDocID {
			return PublishResult{}, true, unresolved
		}
		draft, open, err := s.editor.CaptureDraft(ctx, req.Target.RootID, req.Target.Branch, rel)
		if err != nil {
			return PublishResult{}, true, err
		}
		if !open || (pinnedDocID != "" && draft.DocumentID != pinnedDocID) {
			return PublishResult{}, true, unresolved
		}
		if req.BaseRevision.DocumentID != draft.DocumentID {
			return PublishResult{}, true, unresolved
		}
		res, err := s.dispatchEditorWrite(ctx, want, req, rel, true)
		return res, true, err
	default:
		return PublishResult{}, true, unresolved
	}
}

func (s *HostDocumentStore) publishPinnedEditorWrite(
	ctx context.Context,
	want OperationRecord,
	req PublishWriteRequest,
	rel, stagedDocID string,
) (PublishResult, error) {
	want.Owner = OperationOwnerEditor
	want.DocumentID = stagedDocID
	if s.editor == nil {
		return s.rejectEditorUnavailable(ctx, want, req, "absent")
	}
	draft, open, capErr := s.editor.CaptureDraft(ctx, req.Target.RootID, req.Target.Branch, rel)
	if capErr != nil {
		return PublishResult{}, capErr
	}
	if !open {
		return s.rejectEditorUnavailable(ctx, want, req, "absent")
	}
	if draft.DocumentID != stagedDocID {
		return s.rejectEditorUnavailable(ctx, want, req, draft.identity())
	}
	return s.dispatchEditorWrite(ctx, want, req, rel, false)
}

func (s *HostDocumentStore) rejectEditorUnavailable(
	ctx context.Context,
	want OperationRecord,
	req PublishWriteRequest,
	actualRev string,
) (PublishResult, error) {
	c := pythonruntime.RevisionConflict{
		Target:           req.Target,
		ExpectedRevision: req.BaseRevision.Identity(),
		ActualRevision:   actualRev,
	}
	return RunOperation(ctx, s.operationLedger(), want, nil, func(func()) (PublishResult, error) {
		return PublishResult{Conflict: &c}, &RevisionConflictError{Conflict: c}
	})
}

func (s *HostDocumentStore) dispatchEditorWrite(
	ctx context.Context,
	want OperationRecord,
	req PublishWriteRequest,
	rel string,
	pendingReplay bool,
) (PublishResult, error) {
	base, ok := req.BaseRevision.Document()
	if !ok {
		return s.rejectEditorUnavailable(ctx, want, req, "open")
	}
	want.Owner = OperationOwnerEditor
	want.DocumentID = base.ID()
	return RunOperation(ctx, s.operationLedger(), want, nil, func(markEffectStarted func()) (PublishResult, error) {
		root, _ := s.rootFor(req.Target)
		change := req.FileChange(filepath.Join(root.Dir, filepath.FromSlash(rel)))
		recordOrigin, err := evidence.BeginFileChanges(ctx, change)
		if err != nil {
			return PublishResult{}, err
		}
		rev, handled, err := s.editor.PublishDraft(ctx, req.OperationID, req.Target.RootID, req.Target.Branch, rel, base, req.Bytes, markEffectStarted)
		if err != nil {
			var conflictErr *RevisionConflictError
			if errors.As(err, &conflictErr) {
				c := conflictErr.Conflict
				return PublishResult{Conflict: &c}, err
			}
			var unsaved *UnsavedEditError
			if errors.As(err, &unsaved) {
				change.Kind = evidence.FileJoined
				recordOrigin(change)
				return PublishResult{CommittedRevision: rev, BytesWritten: int64(len(req.Bytes))}, err
			}
			return PublishResult{}, err
		}
		if !handled {
			if pendingReplay {
				return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
			}
			c := pythonruntime.RevisionConflict{
				Target:           req.Target,
				ExpectedRevision: req.BaseRevision.Identity(),
				ActualRevision:   "editor_unavailable",
			}
			return PublishResult{Conflict: &c}, &RevisionConflictError{Conflict: c}
		}
		if rev.UnsavedDraft { // The file on disk is still the old one.
			change.Kind = evidence.FileJoined
		}
		recordOrigin(change)
		return PublishResult{
			CommittedRevision: rev,
			BytesWritten:      int64(len(req.Bytes)),
		}, nil
	})
}

func (s *HostDocumentStore) dispatchDiskWrite(ctx context.Context, req PublishWriteRequest) (PublishResult, error) {
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	return s.door.ApplyFile(ctx, req)
}

func (s *HostDocumentStore) PublishDelete(ctx context.Context, req PublishDeleteRequest) (PublishResult, error) {
	root, errno := s.rootFor(req.Target)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if root.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if root.AdmitPath != nil {
		if err := root.AdmitPath(ctx, req.Target.RelPath, PathRemove, false); err != nil {
			return PublishResult{}, err
		}
	}
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	return s.door.RemovePath(ctx, req)
}

func (s *HostDocumentStore) PublishMove(ctx context.Context, req PublishMoveRequest) (PublishResult, error) {
	source, errno := s.rootFor(req.Source)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if source.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if source.AdmitPath != nil {
		if err := source.AdmitPath(ctx, req.Source.RelPath, PathWrite, false); err != nil {
			return PublishResult{}, err
		}
	}
	root, errno := s.rootFor(req.Target)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if root.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if root.AdmitPath != nil {
		if err := root.AdmitPath(ctx, req.Target.RelPath, PathWrite, false); err != nil {
			return PublishResult{}, err
		}
	}
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	return s.door.RenamePath(ctx, req)
}

func (s *HostDocumentStore) PublishMkdir(ctx context.Context, req PublishMkdirRequest) (PublishResult, error) {
	root, errno := s.rootFor(req.Target)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if root.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if root.AdmitPath != nil {
		if err := root.AdmitPath(ctx, req.Target.RelPath, PathWrite, false); err != nil {
			return PublishResult{}, err
		}
	}
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	return s.door.MkdirPath(ctx, req)
}

func (s *HostDocumentStore) PublishSetTimes(ctx context.Context, req PublishSetTimesRequest) (PublishResult, error) {
	root, errno := s.rootFor(req.Target)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if root.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if root.AdmitPath != nil {
		if err := root.AdmitPath(ctx, req.Target.RelPath, PathWrite, req.IsDir); err != nil {
			return PublishResult{}, err
		}
	}
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	return s.door.SetTimesPath(ctx, req)
}

func mapOSErrno(err error) pythonruntime.Errno {
	switch {
	case err == nil:
		return pythonruntime.ErrnoSuccess
	case os.IsNotExist(err):
		return pythonruntime.ErrnoENOENT
	case os.IsExist(err):
		return pythonruntime.ErrnoEEXIST
	case os.IsPermission(err), errors.Is(err, fseffect.ErrSymlink), errors.Is(err, fseffect.ErrInvalidPath):
		return pythonruntime.ErrnoEACCES
	case errors.Is(err, syscall.ENOTDIR):
		return pythonruntime.ErrnoENOTDIR
	case errors.Is(err, syscall.EISDIR):
		return pythonruntime.ErrnoEISDIR
	default:
		return pythonruntime.ErrnoEIO
	}
}

// FileChange carries the origin captured by Python to the editor or disk write.
func (req PublishWriteRequest) FileChange(path string) evidence.FileChange {
	change := evidence.FileChange{Kind: evidence.FileWritten, Path: path, Program: !req.HasOriginURLs, External: req.OriginExternal, URLs: req.OriginURLs, HasURLs: req.HasOriginURLs}
	if req.PreservedOriginPath != "" {
		change.From = []string{req.PreservedOriginPath}
	}
	return change
}
