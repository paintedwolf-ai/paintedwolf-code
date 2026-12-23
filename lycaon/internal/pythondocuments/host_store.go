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
	// PublishDraft calls begin immediately before the edit reaches the document.
	// An error before begin leaves the document unchanged.
	PublishDraft(ctx context.Context, opID, rootID, branch, relPath string, baseRev DocumentRevision, data []byte, begin func()) (DocumentRevision, bool, error)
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
	mu                    sync.RWMutex
	roots                 map[hostRootKey]HostRootConfig
	editor                EditorBridge
	door                  MutationDoor
	ops                   OperationLedger
	AfterEffectBeforeSave func(opID string) error
}

// SetOperationLedger attaches a durable per-operation ledger so retries after
// an interruption between document publication and receipt persistence recover
// the exact committed revision without re-mutating the document.
func (s *HostDocumentStore) SetOperationLedger(ledger OperationLedger) {
	s.mu.Lock()
	s.ops = ledger
	door := s.door
	s.mu.Unlock()
	if aware, ok := door.(OperationAwareDoor); ok {
		aware.SetOperationLedger(ledger)
	}
}

func (s *HostDocumentStore) runOp(
	ctx context.Context,
	want OperationRecord,
	fn func(markEffectStarted func()) (PublishResult, error),
) (PublishResult, error) {
	s.mu.RLock()
	ops := s.ops
	door := s.door
	afterHook := s.AfterEffectBeforeSave
	s.mu.RUnlock()
	if want.OperationID == "" || ops == nil {
		return fn(func() {})
	}
	rec, ok, err := ops.LoadOperation(want.OperationID)
	if err != nil {
		return PublishResult{}, err
	}
	if ok {
		if err := rec.VerifyMatch(want); err != nil {
			return PublishResult{}, err
		}
		switch rec.Status {
		case OperationCommitted:
			return rec.Result, nil
		case OperationRejected:
			if rec.Result.Conflict != nil {
				return rec.Result, &RevisionConflictError{Conflict: *rec.Result.Conflict}
			}
			return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
		case OperationNotApplied:
			// Proven pre-effect non-delivery; safe to retry below.
		case OperationPending:
			if rec.Owner == OperationOwnerEditor {
				if want.Owner != OperationOwnerEditor || (rec.DocumentID != "" && rec.DocumentID != want.DocumentID) {
					return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
				}
				// Pinned editor owner with matching document ID: editor receipt replays idempotently.
			} else {
				resolver, hasResolver := door.(OperationResolver)
				if !hasResolver {
					return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
				}
				resolution, resErr := resolver.ResolveOperation(ctx, want.OperationID)
				if resErr != nil {
					return PublishResult{}, resErr
				}
				switch resolution.Outcome {
				case OperationOutcomeCommitted:
					committed := want
					committed.Owner = rec.Owner
					committed.DocumentID = rec.DocumentID
					committed.Status = OperationCommitted
					committed.Result = resolution.Result
					if saveErr := ops.SaveOperation(committed); saveErr != nil {
						return resolution.Result, saveErr
					}
					return resolution.Result, nil
				case OperationOutcomeNotApplied:
					// Safe to execute below.
				default:
					return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
				}
			}
		default:
			return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: want.OperationID}
		}
	}
	if !ok || rec.Status == OperationNotApplied {
		pending := want
		pending.Status = OperationPending
		if saveErr := ops.SaveOperation(pending); saveErr != nil {
			return PublishResult{}, saveErr
		}
	}
	effectStarted := false
	res, err := fn(func() { effectStarted = true })
	if err != nil {
		var conflictErr *RevisionConflictError
		if errors.As(err, &conflictErr) {
			rejected := want
			rejected.Status = OperationRejected
			c := conflictErr.Conflict
			rejected.Result = PublishResult{Conflict: &c}
			_ = ops.SaveOperation(rejected)
			return res, err
		}
		if !effectStarted {
			notApplied := want
			notApplied.Status = OperationNotApplied
			_ = ops.SaveOperation(notApplied)
		}
		return res, err
	}
	if afterHook != nil {
		if hookErr := afterHook(want.OperationID); hookErr != nil {
			return res, hookErr
		}
	}
	committed := want
	committed.Status = OperationCommitted
	committed.Result = res
	if saveErr := ops.SaveOperation(committed); saveErr != nil {
		return res, saveErr
	}
	return res, nil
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
			return snapshotFromEditorDraft(target, draft, linfo, lstatErr), pythonruntime.ErrnoSuccess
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

func snapshotFromEditorDraft(target pythonruntime.CanonicalTarget, draft EditorDraft, linfo os.FileInfo, lstatErr error) DocumentSnapshot {
	diskSHA := draft.BaseSHA256
	if diskSHA == "" {
		diskSHA = SHA256Hex(draft.Bytes)
	}
	resolved := target
	resolved.DocumentID = draft.DocumentID
	rev := DocumentRevision{
		RootID:           target.RootID,
		Branch:           target.Branch,
		DocumentID:       draft.DocumentID,
		DocumentRevision: draft.Revision,
		DiskSHA256:       diskSHA,
		UnsavedDraft:     draft.Dirty,
		Absent:           draft.Absent,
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
	want := OperationRecord{
		OperationID: req.OperationID,
		Operation:   "write",
		Target:      CanonicalTargetKey(req.Target),
		InputDigest: WriteInputDigest(req),
	}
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
			return s.dispatchEditorWrite(ctx, want, req, rel, draft.DocumentID, false)
		}
	}
	return s.dispatchDiskWrite(ctx, want, req)
}

func (s *HostDocumentStore) resumePriorWrite(
	ctx context.Context,
	req PublishWriteRequest,
	want OperationRecord,
	rel string,
) (PublishResult, bool, error) {
	s.mu.RLock()
	ops := s.ops
	s.mu.RUnlock()
	if req.OperationID == "" || ops == nil {
		return PublishResult{}, false, nil
	}
	prior, ok, err := ops.LoadOperation(req.OperationID)
	if err != nil {
		return PublishResult{}, true, err
	}
	if !ok {
		return PublishResult{}, false, nil
	}
	if err := prior.VerifyMatch(want); err != nil {
		return PublishResult{}, true, err
	}
	switch prior.Status {
	case OperationCommitted:
		return prior.Result, true, nil
	case OperationRejected:
		if prior.Result.Conflict != nil {
			return prior.Result, true, &RevisionConflictError{Conflict: *prior.Result.Conflict}
		}
		return PublishResult{}, true, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
	case OperationNotApplied:
		return PublishResult{}, false, nil
	case OperationPending:
		if prior.Owner == OperationOwnerDisk {
			res, err := s.dispatchDiskWrite(ctx, want, req)
			return res, true, err
		}
		if prior.Owner == OperationOwnerEditor {
			pinnedDocID := prior.DocumentID
			if req.BaseRevision.DocumentID != "" && pinnedDocID != "" && req.BaseRevision.DocumentID != pinnedDocID {
				return PublishResult{}, true, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
			}
			if s.editor == nil {
				return PublishResult{}, true, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
			}
			draft, open, capErr := s.editor.CaptureDraft(ctx, req.Target.RootID, req.Target.Branch, rel)
			if capErr != nil {
				return PublishResult{}, true, capErr
			}
			if !open || (pinnedDocID != "" && draft.DocumentID != pinnedDocID) {
				return PublishResult{}, true, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
			}
			if pinnedDocID == "" {
				pinnedDocID = draft.DocumentID
			}
			res, err := s.dispatchEditorWrite(ctx, want, req, rel, pinnedDocID, true)
			return res, true, err
		}
		return PublishResult{}, true, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
	default:
		return PublishResult{}, true, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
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
		actual := draft.DocumentID + ":" + draft.Revision
		return s.rejectEditorUnavailable(ctx, want, req, actual)
	}
	return s.dispatchEditorWrite(ctx, want, req, rel, stagedDocID, false)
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
	return s.runOp(ctx, want, func(func()) (PublishResult, error) {
		return PublishResult{Conflict: &c}, &RevisionConflictError{Conflict: c}
	})
}

func (s *HostDocumentStore) dispatchEditorWrite(
	ctx context.Context,
	want OperationRecord,
	req PublishWriteRequest,
	rel, pinnedDocID string,
	pendingReplay bool,
) (PublishResult, error) {
	want.Owner = OperationOwnerEditor
	want.DocumentID = pinnedDocID
	pinnedBase := req.BaseRevision
	pinnedBase.DocumentID = pinnedDocID
	return s.runOp(ctx, want, func(markEffectStarted func()) (PublishResult, error) {
		if pendingReplay {
			// An earlier attempt may have reached the document, so no failure
			// here shows that it did not.
			markEffectStarted()
		}
		rev, handled, err := s.editor.PublishDraft(ctx, req.OperationID, req.Target.RootID, req.Target.Branch, rel, pinnedBase, req.Bytes, markEffectStarted)
		if err != nil {
			var conflictErr *RevisionConflictError
			if errors.As(err, &conflictErr) {
				c := conflictErr.Conflict
				return PublishResult{Conflict: &c}, err
			}
			return PublishResult{}, err
		}
		if !handled {
			if pendingReplay {
				return PublishResult{}, &OperationOutcomeUnresolvedError{OperationID: req.OperationID}
			}
			c := pythonruntime.RevisionConflict{
				Target:           req.Target,
				ExpectedRevision: pinnedBase.Identity(),
				ActualRevision:   "editor_unavailable",
			}
			return PublishResult{Conflict: &c}, &RevisionConflictError{Conflict: c}
		}
		return PublishResult{
			CommittedRevision: rev,
			BytesWritten:      int64(len(req.Bytes)),
		}, nil
	})
}

func (s *HostDocumentStore) dispatchDiskWrite(
	ctx context.Context,
	want OperationRecord,
	req PublishWriteRequest,
) (PublishResult, error) {
	if s.door == nil {
		return PublishResult{}, ErrMutationDoorUnavailable
	}
	want.Owner = OperationOwnerDisk
	if _, aware := s.door.(OperationAwareDoor); aware {
		return s.door.ApplyFile(ctx, req)
	}
	return s.runOp(ctx, want, func(markEffectStarted func()) (PublishResult, error) {
		markEffectStarted()
		return s.door.ApplyFile(ctx, req)
	})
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
	if _, aware := s.door.(OperationAwareDoor); aware {
		return s.door.RemovePath(ctx, req)
	}
	want := OperationRecord{
		OperationID: req.OperationID,
		Owner:       OperationOwnerDisk,
		Operation:   "delete",
		Target:      CanonicalTargetKey(req.Target),
		InputDigest: DeleteInputDigest(req),
	}
	return s.runOp(ctx, want, func(markEffectStarted func()) (PublishResult, error) {
		markEffectStarted()
		return s.door.RemovePath(ctx, req)
	})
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
	if _, aware := s.door.(OperationAwareDoor); aware {
		return s.door.RenamePath(ctx, req)
	}
	want := OperationRecord{
		OperationID: req.OperationID,
		Owner:       OperationOwnerDisk,
		Operation:   "move",
		Target:      CanonicalTargetKey(req.Target),
		InputDigest: MoveInputDigest(req),
	}
	return s.runOp(ctx, want, func(markEffectStarted func()) (PublishResult, error) {
		markEffectStarted()
		return s.door.RenamePath(ctx, req)
	})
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
	if _, aware := s.door.(OperationAwareDoor); aware {
		return s.door.MkdirPath(ctx, req)
	}
	want := OperationRecord{
		OperationID: req.OperationID,
		Owner:       OperationOwnerDisk,
		Operation:   "mkdir",
		Target:      CanonicalTargetKey(req.Target),
		InputDigest: MkdirInputDigest(req),
	}
	return s.runOp(ctx, want, func(markEffectStarted func()) (PublishResult, error) {
		markEffectStarted()
		return s.door.MkdirPath(ctx, req)
	})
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
	if _, aware := s.door.(OperationAwareDoor); aware {
		return s.door.SetTimesPath(ctx, req)
	}
	want := OperationRecord{
		OperationID: req.OperationID,
		Owner:       OperationOwnerDisk,
		Operation:   opSetTimes,
		Target:      CanonicalTargetKey(req.Target),
		InputDigest: SetTimesInputDigest(req),
	}
	return s.runOp(ctx, want, func(markEffectStarted func()) (PublishResult, error) {
		markEffectStarted()
		return s.door.SetTimesPath(ctx, req)
	})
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
