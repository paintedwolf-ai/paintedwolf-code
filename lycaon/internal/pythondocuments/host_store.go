package pythondocuments

import (
	"context"
	"errors"
	"io"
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
	Revision   string
	Bytes      []byte
	BaseSHA256 string
	Dirty      bool
	Absent     bool
}

// EditorBridge connects HostDocumentStore to Painted Wolf's live editor
// document service (e.g. tools.EditorDocuments) for unsaved draft capture and
// revision-checked publication. Any error returned by CaptureDraft MUST
// propagate rather than falling back to saved disk bytes.
type EditorBridge interface {
	CaptureDraft(ctx context.Context, rootID, branch, relPath string) (EditorDraft, bool, error)
	PublishDraft(ctx context.Context, rootID, branch, relPath string, baseRev DocumentRevision, data []byte) (DocumentRevision, bool, error)
}

// CoupledMoveReviewer is optionally implemented by EditorBridge to ask once for
// both halves of a move onto an open editor document before either half commits.
type CoupledMoveReviewer interface {
	ReviewOpenMove(ctx context.Context, srcRootID, srcRel string, dstRootID, dstBranch, dstRel string, dstBaseRev DocumentRevision, payload []byte) (context.Context, error)
}

// MutationDoor adapts HostDocumentStore publication onto Painted Wolf's single
// apply-and-record source mutation door (tools/native/source_write.go:
// applyAgentFile, removeAgentPath, renameAgentEntry, mkdirAgentPath).
// HostDocumentStore never mutates workspace files directly outside this door.
type MutationDoor interface {
	ApplyFile(ctx context.Context, req PublishWriteRequest) (PublishResult, error)
	RemovePath(ctx context.Context, req PublishDeleteRequest) (PublishResult, error)
	RenamePath(ctx context.Context, req PublishMoveRequest) (PublishResult, error)
	MkdirPath(ctx context.Context, req PublishMkdirRequest) (PublishResult, error)
	SetTimesPath(ctx context.Context, req PublishSetTimesRequest) (PublishResult, error)
}

// HostRootConfig maps one logical RootID/Branch to a physical directory on the
// host filesystem.
type HostRootConfig struct {
	ID       string
	Branch   string
	Dir      string
	ReadOnly bool
	// AdmitPath checks live source authority before reading or publishing data.
	AdmitPath func(ctx context.Context, rel string, write, directory bool) error
	// AdmitListLink checks the link's own name before directory enumeration.
	AdmitListLink func(rel string) error
}

// HostDocumentStore is the production DocumentStore backed by real workspace
// root directories for reads, an optional EditorBridge for unsaved editor
// drafts, and an injected MutationDoor for all workspace publications.
type HostDocumentStore struct {
	mu     sync.RWMutex
	roots  map[hostRootKey]HostRootConfig
	editor EditorBridge
	door   MutationDoor
}

type hostRootKey struct {
	rootID string
	branch string
}

var _ DocumentStore = (*HostDocumentStore)(nil)

// NewHostDocumentStore constructs a production HostDocumentStore over the
// supplied physical roots, optional EditorBridge, and apply-and-record
// MutationDoor.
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
	root, errno := s.rootFor(target)
	if errno != pythonruntime.ErrnoSuccess {
		return DocumentSnapshot{Target: target}, errno
	}
	rel := cleanRelPath(target.RelPath)
	abs := filepath.Join(root.Dir, filepath.FromSlash(rel))
	linfo, lstatErr := os.Lstat(abs)
	dir := lstatErr == nil && linfo.IsDir()
	if root.AdmitPath != nil && root.AdmitPath(ctx, rel, false, dir) != nil {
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
		draft, ok, err := s.editor.CaptureDraft(ctx, target.RootID, target.Branch, rel)
		if err != nil {
			// Never silently fall back to saved disk bytes when editor capture
			// fails; doing so could select a stale or wrong revision.
			return DocumentSnapshot{Target: target}, mapOSErrno(err)
		}
		if ok {
			snap := snapshotFromEditorDraft(target, draft, linfo, lstatErr)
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

	f, err := fseffect.OpenRead(fseffect.Location{Root: root.Dir, Rel: filepath.FromSlash(rel)})
	if err != nil {
		return DocumentSnapshot{Target: target}, mapOSErrno(err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return DocumentSnapshot{Target: target}, mapOSErrno(err)
	}
	sha := SHA256Hex(data)
	dev, ino, backingID, atime := statBackingMeta(linfo)
	return DocumentSnapshot{
		Target:     target,
		HostPath:   abs,
		Bytes:      data,
		Mode:       linfo.Mode(),
		AccessTime: atime,
		ModTime:    linfo.ModTime().UTC(),
		Dev:        dev,
		Inode:      ino,
		Revision: DocumentRevision{
			RootID:           target.RootID,
			Branch:           target.Branch,
			DocumentID:       target.DocumentID,
			DocumentRevision: "disk:" + sha,
			DiskSHA256:       sha,
			BackingIdentity:  backingID,
			ModTimeUnixNano:  linfo.ModTime().UnixNano(),
			HasModTime:       true,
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

// RevisionFromEditorDraft builds the canonical DocumentRevision for an editor
// draft from the document's own backing state (BaseSHA256, Dirty, Absent),
// never from bytes supplied by a caller. Both capture and publish receipts use
// this builder so a fresh capture matches the preceding write receipt.
func RevisionFromEditorDraft(rootID, branch string, draft EditorDraft) DocumentRevision {
	diskSHA := draft.BaseSHA256
	if draft.Absent {
		diskSHA = ""
	} else if diskSHA == "" {
		diskSHA = SHA256Hex(draft.Bytes)
	}
	return DocumentRevision{
		RootID:           rootID,
		Branch:           branch,
		DocumentID:       draft.DocumentID,
		DocumentRevision: draft.Revision,
		DiskSHA256:       diskSHA,
		UnsavedDraft:     draft.Dirty,
		Absent:           draft.Absent,
	}
}

func snapshotFromEditorDraft(target pythonruntime.CanonicalTarget, draft EditorDraft, linfo os.FileInfo, lstatErr error) DocumentSnapshot {
	resolved := target
	resolved.DocumentID = draft.DocumentID
	rev := RevisionFromEditorDraft(target.RootID, target.Branch, draft)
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
	return DocumentSnapshot{
		Target:     resolved,
		Revision:   rev,
		Bytes:      append([]byte(nil), draft.Bytes...),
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
		if root.AdmitPath != nil && root.AdmitPath(ctx, rel, false, true) != nil {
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
	return s.ReadDocument(ctx, target)
}

func (s *HostDocumentStore) ListDir(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	root, errno := s.rootFor(target)
	if errno != pythonruntime.ErrnoSuccess {
		return nil, errno
	}
	rel := cleanRelPath(target.RelPath)
	if root.AdmitPath != nil && root.AdmitPath(ctx, rel, false, true) != nil {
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
		if root.AdmitPath != nil && root.AdmitPath(ctx, child, false, e.IsDir()) != nil {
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

func (s *HostDocumentStore) PublishWrite(ctx context.Context, req PublishWriteRequest) (PublishResult, error) {
	root, errno := s.rootFor(req.Target)
	if errno != pythonruntime.ErrnoSuccess {
		return PublishResult{}, errno
	}
	if root.ReadOnly {
		return PublishResult{}, pythonruntime.ErrnoEROFS
	}
	if root.AdmitPath != nil {
		if err := root.AdmitPath(ctx, req.Target.RelPath, true, false); err != nil {
			return PublishResult{}, err
		}
	}
	rel := cleanRelPath(req.Target.RelPath)
	if s.editor != nil {
		change := req.FileChange(filepath.Join(root.Dir, filepath.FromSlash(rel)))
		recordOrigin, err := evidence.BeginFileChanges(ctx, change)
		if err != nil {
			return PublishResult{}, err
		}
		rev, handled, err := s.editor.PublishDraft(ctx, req.Target.RootID, req.Target.Branch, rel, req.BaseRevision, req.Bytes)
		if err != nil {
			var conflictErr *RevisionConflictError
			if errors.As(err, &conflictErr) {
				c := conflictErr.Conflict
				return PublishResult{Conflict: &c}, err
			}
			if handled && rev.HasIdentity() {
				return PublishResult{
					CommittedRevision: rev,
					BytesWritten:      int64(len(req.Bytes)),
				}, err
			}
			return PublishResult{}, err
		}
		if handled {
			if rev.UnsavedDraft { // The file on disk is still the old one.
				change.Kind = evidence.FileJoined
			}
			recordOrigin(change)
			return PublishResult{
				CommittedRevision: rev,
				BytesWritten:      int64(len(req.Bytes)),
			}, nil
		}
	}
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
		if err := root.AdmitPath(ctx, req.Target.RelPath, true, false); err != nil {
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
		if err := source.AdmitPath(ctx, req.Source.RelPath, true, false); err != nil {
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
		if err := root.AdmitPath(ctx, req.Target.RelPath, true, false); err != nil {
			return PublishResult{}, err
		}
	}
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	plan, conflict, err := CheckMovePreconditions(ctx, source.Dir, root.Dir, req, s.editor)
	if err != nil {
		return PublishResult{Conflict: conflict}, err
	}
	if plan.UseEditor {
		rel := cleanRelPath(req.Target.RelPath)
		reviewCtx := ctx
		if reviewer, ok := s.editor.(CoupledMoveReviewer); ok {
			var reviewErr error
			reviewCtx, reviewErr = reviewer.ReviewOpenMove(ctx, req.Source.RootID, cleanRelPath(req.Source.RelPath), req.Target.RootID, req.Target.Branch, rel, req.TargetBaseRevision, plan.Payload)
			if reviewErr != nil {
				return PublishResult{}, reviewErr
			}
		}
		if c, srcErr := CheckMoveSourceRevision(source.Dir, req.Source, req.SourceBaseRevision); srcErr != nil {
			return PublishResult{Conflict: c}, srcErr
		}
		rev, handled, err := s.editor.PublishDraft(reviewCtx, req.Target.RootID, req.Target.Branch, rel, req.TargetBaseRevision, plan.Payload)
		if err != nil {
			var conflictErr *RevisionConflictError
			if errors.As(err, &conflictErr) {
				c := conflictErr.Conflict
				return PublishResult{Conflict: &c}, err
			}
			if handled && rev.HasIdentity() {
				return PublishResult{
					CommittedRevision: rev,
					BytesWritten:      int64(len(plan.Payload)),
				}, err
			}
			return PublishResult{}, err
		}
		if handled {
			rmRes, rmErr := s.door.RemovePath(reviewCtx, PublishDeleteRequest{
				Target:       req.Source,
				BaseRevision: req.SourceBaseRevision,
			})
			if rmErr != nil {
				return PublishResult{
					CommittedRevision: rev,
					BytesWritten:      int64(len(plan.Payload)),
					Conflict:          rmRes.Conflict,
				}, rmErr
			}
			return PublishResult{
				CommittedRevision: rev,
				BytesWritten:      int64(len(plan.Payload)),
			}, nil
		}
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
		if err := root.AdmitPath(ctx, req.Target.RelPath, true, false); err != nil {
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
		if err := root.AdmitPath(ctx, req.Target.RelPath, true, req.IsDir); err != nil {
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
