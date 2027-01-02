package editordoc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
)

func isCheckoutGone(err error) bool {
	return errors.Is(err, worktrees.ErrCheckoutNotFound) ||
		errors.Is(err, worktrees.ErrCheckoutRetired) ||
		errors.Is(err, worktrees.ErrCheckoutUnavailable)
}

func unavailableBranchWorkspaceID(projectID string, branch sourcebranch.ID) string {
	sum := sha256.Sum256([]byte("unavailable-branch\x00" + projectID + "\x00" + branch.String()))
	return "ws_" + hex.EncodeToString(sum[:16])
}

func (o documentOpener) projectBranch(ctx context.Context, projectID string, branch sourcebranch.ID) (*project.Project, error) {
	s := o.s
	if s.roots == nil {
		return nil, ErrNotFound
	}
	p, err := s.roots.Get(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return project.ResolveBranch(ctx, s.store.db, p, branch)
}

func checkWorkspace(p *project.Project, d *Document) error {
	if p == nil || p.ID != d.ProjectID || p.BranchForRoot(d.RootID) != d.BranchID {
		return ErrNotFound
	}
	return nil
}

// LiveWorkspace resolves an addressed document's live checkout for disk reads and saves.
func (l *LifecycleService) LiveWorkspace(ctx context.Context, p *project.Project, id string) (*project.Project, error) {
	d, err := l.s.checked(ctx, id, p.ID)
	if err != nil {
		return nil, err
	}
	if p.BranchForRoot(d.RootID) == d.BranchID {
		return p, nil
	}
	resolved, err := l.s.projectBranch(ctx, p.ID, d.BranchID)
	if isCheckoutGone(err) {
		return nil, worktrees.ErrCheckoutUnavailable
	}
	return resolved, err
}

// Workspace resolves an addressed document independently of the focused chat,
// keeping durable draft operations available even after a checkout is removed.
func (l *LifecycleService) Workspace(ctx context.Context, p *project.Project, id string) (*project.Project, error) {
	d, err := l.s.checked(ctx, id, p.ID)
	if err != nil {
		return nil, err
	}
	if p.BranchForRoot(d.RootID) == d.BranchID {
		return p, nil
	}
	resolved, err := l.s.projectBranch(ctx, p.ID, d.BranchID)
	if err != nil {
		if _, isWT := d.BranchID.WorktreeID(); isWT && isCheckoutGone(err) {
			return p, nil
		}
		return nil, err
	}
	return resolved, nil
}

// ObserveByID reconciles an addressed document against its live checkout, or marks it unavailable.
func (l *LifecycleService) ObserveByID(ctx context.Context, projectID, documentID, clientID string) (*Document, error) {
	s := l.s
	d, err := s.checked(ctx, documentID, projectID)
	if err != nil {
		return nil, err
	}
	liveP, branchErr := s.projectBranch(ctx, projectID, d.BranchID)
	if branchErr == nil {
		return l.ObserveDisk(ctx, liveP, documentID, clientID)
	}
	if _, isWT := d.BranchID.WorktreeID(); !isWT || !isCheckoutGone(branchErr) {
		return nil, branchErr
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(documentID))
	defer unlock()
	current, err := s.checked(ctx, documentID, projectID)
	if err != nil {
		return nil, err
	}
	if err := s.markAbsent(ctx, current); err != nil {
		return nil, err
	}
	if err := s.replicaProjection(ctx, current, nil); err != nil {
		return nil, err
	}
	current.CheckoutUnavailable = true
	current.WorkspaceID = unavailableBranchWorkspaceID(current.ProjectID, current.BranchID)
	return s.withParticipants(ctx, current), nil
}

func (o documentOpener) projectWorkspacePresentation(ctx context.Context, d *Document) {
	if p, err := o.s.projectBranch(ctx, d.ProjectID, d.BranchID); err == nil {
		d.WorkspaceID = p.WorkspaceID()
		d.CheckoutUnavailable = false
		return
	} else if _, isWT := d.BranchID.WorktreeID(); isWT && isCheckoutGone(err) {
		d.Absent = true
		d.CheckoutUnavailable = true
		d.WorkspaceID = unavailableBranchWorkspaceID(d.ProjectID, d.BranchID)
	}
}

// OpenByID reopens a known document by identity across restarts, preserving unsent drafts when its checkout is gone.
func (o documentOpener) OpenByID(ctx context.Context, projectID, documentID, decodeAs, clientID string, retained *Retained) (*Document, error) {
	s := o.s
	d, err := s.checked(ctx, documentID, projectID)
	if err != nil {
		return nil, err
	}
	liveP, branchErr := s.projectBranch(ctx, projectID, d.BranchID)
	if branchErr == nil {
		return s.Open(ctx, liveP, d.Path, d.RootID, decodeAs, clientID, retained)
	}
	if _, isWT := d.BranchID.WorktreeID(); !isWT || !isCheckoutGone(branchErr) {
		return nil, branchErr
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlockDoc := s.docLocks.lock(documentLockKey(d.ID))
	defer unlockDoc()
	current, err := s.checked(ctx, documentID, projectID)
	if err != nil {
		return nil, err
	}
	if !current.HoldsDraft() {
		return nil, worktrees.ErrCheckoutUnavailable
	}
	if err := s.markAbsent(ctx, current); err != nil {
		return nil, err
	}
	current.CheckoutUnavailable = true
	current.WorkspaceID = unavailableBranchWorkspaceID(current.ProjectID, current.BranchID)
	admitted, err := s.admitDocument(ctx, current, clientID, documentOpenOptions{join: true, retained: retained})
	if err != nil {
		return nil, err
	}
	admitted.CheckoutUnavailable = true
	admitted.WorkspaceID = unavailableBranchWorkspaceID(admitted.ProjectID, admitted.BranchID)
	return admitted, nil
}

func (o documentOpener) openAbsentDocument(ctx context.Context, p *project.Project, path, rootID, clientID string, options documentOpenOptions) (*Document, error) {
	s := o.s
	rel, err := projectsource.ResolveAbsentSourcePath(p, rootID, path)
	if err != nil {
		return nil, err
	}
	branch := p.BranchForRoot(rootID)
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlockIdentity := s.docLocks.lock(identityLockKey(p.ID+"\x00"+branch.String(), rootID, rel))
	defer unlockIdentity()
	d, err := s.store.GetByIdentity(ctx, p.ID, branch, rootID, rel)
	if errors.Is(err, ErrNotFound) {
		return nil, projectsource.ErrSourceNotFound
	}
	if err != nil {
		return nil, err
	}
	unlockDoc := s.docLocks.lock(documentLockKey(d.ID))
	defer unlockDoc()
	current, err := s.store.Get(ctx, d.ID)
	if errors.Is(err, ErrNotFound) {
		return nil, projectsource.ErrSourceNotFound
	}
	if err != nil {
		return nil, err
	}
	if current.ProjectID != p.ID || current.BranchID != branch || current.RootID != rootID || current.Path != rel {
		return nil, projectsource.ErrSourceNotFound
	}
	// A save may have recreated the file while this waited for its lock.
	if _, err := projectsource.ResolveAbsentSourcePath(p, rootID, path); err != nil {
		return nil, err
	}
	d = current
	if err := s.markAbsent(ctx, d); err != nil {
		return nil, err
	}
	return s.admitDocument(ctx, d, clientID, options)
}

func (o documentOpener) openObservedDocument(ctx context.Context, p *project.Project, observation *projectsource.SourceReadObservation, read *projectsource.SourceReadResult, decodeAs, clientID string, options documentOpenOptions) (*Document, error) {
	s := o.s
	branch := p.BranchForRoot(read.RootID)
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlockIdentity := s.docLocks.lock(identityLockKey(p.ID+"\x00"+branch.String(), read.RootID, read.Path))
	defer unlockIdentity()
	for {
		// The record of a move can bring a document here after the lookup, so
		// a refused insert means that there is one to open. The document opened
		// here gives way to the one that the move brings.
		d, err := o.openDocumentAtPlace(ctx, p, observation, read, decodeAs, clientID, options)
		if !errors.Is(err, errPlaceTaken) && !errors.Is(err, errDocumentRemoved) {
			return d, err
		}
	}
}

// openDocumentAtPlace opens the document that the observed path has, or makes
// one. The caller holds the path's identity lock.
func (o documentOpener) openDocumentAtPlace(ctx context.Context, p *project.Project, observation *projectsource.SourceReadObservation, read *projectsource.SourceReadResult, decodeAs, clientID string, options documentOpenOptions) (*Document, error) {
	s := o.s
	branch := p.BranchForRoot(read.RootID)
	d, err := s.store.GetByIdentity(ctx, p.ID, branch, read.RootID, read.Path)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if d != nil {
		unlockDoc := s.docLocks.lock(documentLockKey(d.ID))
		current, getErr := s.store.Get(ctx, d.ID)
		switch {
		case errors.Is(getErr, ErrNotFound):
			unlockDoc()
			d = nil
		case getErr != nil:
			unlockDoc()
			return nil, getErr
		case current.ProjectID != p.ID || current.BranchID != branch || current.RootID != read.RootID || current.Path != read.Path:
			unlockDoc()
			d = nil
		default:
			defer unlockDoc()
			d = current
		}
	}
	if d != nil {
		observation, err = projectsource.ObserveProjectSource(p, projectsource.SourceReadRequest{Path: read.Path, RootID: read.RootID, DecodeAs: decodeAs})
		if errors.Is(err, projectsource.ErrSourceNotFound) {
			if err := s.markAbsent(ctx, d); err != nil {
				return nil, err
			}
			return s.admitDocument(ctx, d, clientID, options)
		}
		if err != nil {
			return nil, err
		}
		latest, err := observation.Project()
		if err != nil {
			return nil, err
		}
		*read = *latest
		if err := s.bindObservedParent(ctx, d, observation.OutsideParentIdentity); err != nil {
			return nil, err
		}
		if !options.requireWritable {
			if err := validateDocumentAdmission(read); err != nil {
				return nil, err
			}
		}
	}
	tracked, err := s.ledger.TrackFile(ctx, trackInput(p, observation))
	if err != nil {
		return nil, err
	}
	read.FileID, read.VersionID = tracked.FileID, tracked.VersionID
	if options.requireWritable && (!read.Writable || read.Binary || read.OverLimit || read.Encoding == "") {
		return nil, nil
	}
	if d == nil {
		content, eol, mixed := normalizeEOL(read.Content)
		now := time.Now().UTC()
		d = &Document{
			ID: uuid.NewString(), ProjectID: p.ID, WorkspaceID: p.WorkspaceID(), BranchID: branch, FileID: tracked.FileID,
			RootID: read.RootID, Path: read.Path,
			Draft: content, Revision: 1,
			DocumentBase: DocumentBase{
				OutsideParentBinding: outsideParentBinding(read.Path, observation.OutsideParentIdentity),
				BaseContent:          content, BaseSHA256: read.SHA256, Encoding: read.Encoding,
				SizeBytes: read.SizeBytes,
				EOL:       eol, BaseEOL: eol, MixedEOL: mixed, BaseMixedEOL: mixed,
				CreatedAt:     now,
				DocumentState: DocumentState{UpdatedAt: now},
			},
		}
		if err := s.store.Insert(ctx, d); err != nil {
			return nil, err
		}
	} else if err := s.reconcileObservedDocument(ctx, d, read, false, tracked.FileID); err != nil {
		return nil, err
	} else if err := s.store.MarkOpened(ctx, d.ID, time.Now()); err != nil {
		return nil, err
	}
	s.noteEntry(ctx, p, d)
	return s.admitDocument(ctx, d, clientID, options)
}

func trackInput(p *project.Project, observation *projectsource.SourceReadObservation) sourceledger.TrackInput {
	return sourceledger.TrackInput{
		ProjectID: p.ID, BranchID: p.BranchForRoot(observation.RootID),
		RootID: observation.RootID, Path: observation.Path, EntryKind: sourceledger.EntryKindFile,
		SHA256: observation.Revision.SHA256, Content: observation.Revision.Bytes, Size: observation.SizeBytes,
	}
}

func (o documentOpener) admitDocument(ctx context.Context, d *Document, clientID string, options documentOpenOptions) (*Document, error) {
	s := o.s
	if err := s.projectReplica(ctx, d, options.projectionVector(d)); err != nil {
		return nil, err
	}
	viewer, err := s.personActor(ctx, actorUser, clientID)
	if err != nil {
		return nil, err
	}
	if err := s.bindClientPerson(viewer.clientID, viewer.personID); err != nil {
		return nil, err
	}
	if viewer.clientID != "" {
		if err := s.store.Tx(ctx, func(tx *sql.Tx) error {
			if err := requireDocument(ctx, tx, d.ID, ErrNotFound); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO editor_document_retention(document_id,client_id,person_id) VALUES(?,?,?)`, d.ID, viewer.clientID, viewer.personID)
			return err
		}); err != nil {
			return nil, err
		}
	}
	if options.join {
		s.joinParticipant(ctx, d.ID, clientID, "")
	}
	return s.withParticipants(ctx, d), nil
}

func readDocumentSource(p *project.Project, d *Document) (*projectsource.SourceReadResult, error) {
	_, read, err := observeDocumentSource(p, d)
	return read, err
}

func observeDocumentSource(p *project.Project, d *Document) (*projectsource.SourceReadObservation, *projectsource.SourceReadResult, error) {
	if err := checkWorkspace(p, d); err != nil {
		return nil, nil, err
	}
	p = documentProject(p, d.RootID)
	req := projectsource.SourceReadRequest{Path: d.Path, RootID: d.RootID}
	observation, err := projectsource.ObserveProjectSource(p, req)
	if err != nil {
		return nil, nil, err
	}
	if err := d.checkObservedParent(observation.OutsideParentIdentity); err != nil {
		return nil, nil, err
	}
	read, err := observation.Project()
	decodeAs := documentDecodeAs(d)
	if decodeAs == "" {
		return observation, read, err
	}
	var unsupported *projectsource.SourceUnsupportedEncodingError
	if err != nil && !errors.As(err, &unsupported) {
		return observation, nil, err
	}
	if err == nil && (!read.Binary || read.OverLimit || strings.HasPrefix(read.MIME, "image/")) {
		return observation, read, nil
	}
	req.DecodeAs = decodeAs
	observation, err = projectsource.ObserveProjectSource(p, req)
	if err != nil {
		return nil, nil, err
	}
	if err := d.checkObservedParent(observation.OutsideParentIdentity); err != nil {
		return nil, nil, err
	}
	read, err = observation.Project()
	return observation, read, err
}

func documentDecodeAs(d *Document) string {
	switch d.Encoding {
	case textfile.UTF16LE, textfile.UTF16BE:
		return d.Encoding
	default:
		return ""
	}
}

func validateDocumentAdmission(read *projectsource.SourceReadResult) error {
	if err := validateEditableSource(read); err != nil {
		return err
	}
	if !read.Writable {
		return ErrReadOnly
	}
	return nil
}

func validateEditableSource(read *projectsource.SourceReadResult) error {
	if read.OverLimit {
		return projectsource.ErrSourceWriteTooLarge
	}
	if read.Binary || read.Encoding == "" {
		return projectsource.ErrSourceBinary
	}
	return nil
}
